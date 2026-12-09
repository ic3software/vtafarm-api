package handler

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func (h *SetupHandler) AdminVTAVolume(c *gin.Context) {
	if h.k8s == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "k8s not configured"})
		return
	}
	session, ok := h.adminResourceSession(c, c.Param("id"))
	if !ok {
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
		name = k8s.FSVtaName(session.ID)
	}
	ns := h.k8s.UserNamespace(strconv.FormatUint(uint64(session.UserID), 10))
	volume, err := h.k8s.VTAVolume(c.Request.Context(), ns, name, input.SizeMi)
	if err != nil {
		code := http.StatusBadGateway
		if status, ok := err.(apierrors.APIStatus); ok {
			code = int(status.Status().Code)
		}
		c.JSON(code, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, volume)
}
