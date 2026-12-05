package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/model"
)

func (h *SetupHandler) RestartService(c *gin.Context) {
	if session := h.userSession(c); session != nil {
		h.restartService(c, session)
	}
}

func (h *SetupHandler) AdminRestartService(c *gin.Context) {
	if session := h.adminSession(c); session != nil {
		h.restartService(c, session)
	}
}

func (h *SetupHandler) restartService(c *gin.Context, session *model.SetupSession) {
	release, err := h.acquireSessionMaintenance(session.ID)
	if err != nil {
		if errors.Is(err, errAclJobBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not acquire session maintenance"})
		}
		return
	}
	defer release()
	if err := h.db.First(session, session.ID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not reload session"})
		return
	}
	if session.Status != "running" {
		c.JSON(http.StatusConflict, gin.H{"error": "only a running session can restart services"})
		return
	}
	component := c.Param("component")
	target, ok := sessionWorkloadTarget(session, component)
	if !ok || (component == k8s.ComponentTrustRegistry && session.TrustRegistryState != "active") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "service is unavailable for this session"})
		return
	}

	var active int64
	if err := h.db.Model(&model.UpgradeTask{}).Where("session_id = ? AND status IN ?", session.ID,
		[]string{model.UpgradeTaskPending, model.UpgradeTaskRunning, model.UpgradeTaskRollingBack}).Count(&active).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not check upgrade status"})
		return
	}
	if active > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "an upgrade or rollback is in progress"})
		return
	}
	if h.k8s == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Kubernetes is unavailable"})
		return
	}
	ns := h.k8s.UserNamespace(strconv.FormatUint(uint64(session.UserID), 10))
	// Keep the maintenance lease through readiness even if the browser disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 3*time.Minute)
	defer cancel()
	if err := h.k8s.RestartDeployment(ctx, ns, target.Deployment, target.Selector); err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, context.DeadlineExceeded) {
			code = http.StatusGatewayTimeout
		}
		c.JSON(code, gin.H{"error": err.Error()})
		return
	}
	c.Status(http.StatusNoContent)
}
