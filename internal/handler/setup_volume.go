package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func (h *SetupHandler) AdminComponentVolume(c *gin.Context) {
	if h.k8s == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "k8s not configured"})
		return
	}
	session, ok := h.adminResourceSession(c, c.Param("id"))
	if !ok {
		return
	}
	component := c.Param("component")
	if component == "" {
		component = k8s.ComponentVTA // Legacy /vta-volume endpoint.
	}
	target, exists := sessionWorkloadTarget(session, component)
	if !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "component is not part of this session"})
		return
	}
	var input struct {
		SizeMi *int64 `json:"size_mi" binding:"required"`
	}
	if c.Request.Method == http.MethodPatch {
		if err := c.ShouldBindJSON(&input); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "size_mi is required"})
			return
		}
		release, err := h.acquireSessionMaintenance(session.ID)
		if err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "session maintenance in progress"})
			return
		}
		defer release()
	}
	name := k8s.VtaPVCName(session.ID)
	if session.IsFullStack() {
		name = target.Deployment
	}
	ns := h.k8s.UserNamespace(strconv.FormatUint(uint64(session.UserID), 10))
	ctx := c.Request.Context()
	if input.SizeMi != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
	}
	volume, err := h.k8s.VTAVolume(ctx, ns, name, input.SizeMi)
	if err == nil && input.SizeMi != nil {
		volume, err = h.k8s.FinishVolumeExpansion(ctx, ns, name, target.Deployment, target.Selector, *input.SizeMi)
	}
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, context.DeadlineExceeded) {
			code = http.StatusGatewayTimeout
		}
		if status, ok := err.(apierrors.APIStatus); ok {
			code = int(status.Status().Code)
		}
		c.JSON(code, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, volume)
}
