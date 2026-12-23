package handler

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/privatevta"
)

func (h *SetupHandler) publicRESTEligible(s *model.SetupSession) bool {
	return privatevta.Eligible(*s, h.appEnv, h.clusterDomain)
}

func publicRESTDetails(s *model.SetupSession) gin.H {
	state := s.PublicRESTState
	if state == "" {
		state = "disabled"
		if s.PublicURL() != "" {
			state = "enabled"
		}
	}
	result := gin.H{"state": state}
	if s.PublicRESTEnableAfter != nil && time.Now().Before(*s.PublicRESTEnableAfter) {
		result["enable_after"] = s.PublicRESTEnableAfter
	}
	return result
}

func (h *SetupHandler) SetPublicREST(c *gin.Context) {
	s := h.userSession(c)
	if s == nil {
		return
	}
	var req struct {
		Enabled *bool `json:"enabled" binding:"required"`
	}
	if c.ShouldBindJSON(&req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Specify enabled as true or false."})
		return
	}
	var user model.User
	if err := h.db.Select("id", "fullstack_access").First(&user, s.UserID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not check Full Stack Access."})
		return
	}
	if *req.Enabled && !user.FullstackAccess {
		c.JSON(http.StatusForbidden, gin.H{"reason": "fullstack_access_required", "error": "Enabling public REST access requires Full Stack Access."})
		return
	}
	if !h.publicRESTEligible(s) {
		c.JSON(http.StatusConflict, gin.H{"error": "Only running, Farm-hosted VTA-only agents support public REST changes."})
		return
	}
	if h.publicRESTChange == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Public REST access is unavailable on this farm."})
		return
	}
	release, err := h.acquireSessionMaintenance(s.ID)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "Another maintenance operation is in progress."})
		return
	}
	defer release()
	// Keep the maintenance lease until the durable state replaces it. The
	// session row serializes deletion and placement with this admission.
	queued := false
	conflict := "The agent is busy. Refresh and try again."
	err = h.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var grant model.User
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("fullstack_access").First(&grant, s.UserID).Error; err != nil {
			return err
		}
		if *req.Enabled && !grant.FullstackAccess {
			return errFullstackAccessRequired
		}
		var current model.SetupSession
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", s.UserID).First(&current, s.ID).Error; err != nil {
			return err
		}
		s = &current
		if !h.publicRESTEligible(s) || s.PublicRESTBusy() {
			return errAclJobBusy
		}
		if s.PublicRESTState == "" && *req.Enabled == (s.PublicURL() != "") {
			return nil
		}
		if *req.Enabled && s.PublicRESTState == "disable_failed" {
			conflict = "Retry disabling public REST access before enabling it again."
			return errAclJobBusy
		}
		if *req.Enabled && s.PublicRESTEnableAfter != nil && time.Now().Before(*s.PublicRESTEnableAfter) {
			conflict = "Wait ten minutes after disabling before enabling public REST access again."
			return errAclJobBusy
		}
		var upgrades int64
		if err := tx.Model(&model.UpgradeTask{}).Where("session_id = ? AND status IN ?", s.ID, []string{model.UpgradeTaskPending, model.UpgradeTaskRunning, model.UpgradeTaskRollingBack}).Count(&upgrades).Error; err != nil {
			return err
		}
		if upgrades > 0 {
			return errAclJobBusy
		}
		s.PublicRESTState = "disabling"
		if *req.Enabled {
			s.PublicRESTState = "enabling"
		}
		queued = true
		return tx.Model(s).Update("public_rest_state", s.PublicRESTState).Error
	})
	switch {
	case errors.Is(err, errFullstackAccessRequired):
		c.JSON(http.StatusForbidden, gin.H{"reason": "fullstack_access_required", "error": "Enabling public REST access requires Full Stack Access."})
	case errors.Is(err, errAclJobBusy):
		c.JSON(http.StatusConflict, gin.H{"error": conflict})
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the public REST change."})
	case !queued:
		c.JSON(http.StatusOK, publicRESTDetails(s))
	default:
		go h.runPublicREST(h.publicRESTContext, s.ID)
		c.JSON(http.StatusAccepted, publicRESTDetails(s))
	}
}

func (h *SetupHandler) StartPublicRESTWorker(ctx context.Context, resume bool) {
	if h.cf == nil || h.k8s == nil || h.didHosting == nil || h.clusterDomain == "" || net.ParseIP(h.ingressIP).To4() == nil {
		return
	}
	h.publicRESTContext = ctx
	h.publicRESTChange = func(ctx context.Context, s model.SetupSession, enable bool) (map[string]any, error) {
		return privatevta.Change(ctx, s, enable, h.appEnv, h.clusterDomain, h.ingressIP, h.k8s, h.cf, h.didHosting)
	}
	if !resume {
		return
	}
	go func() {
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			var ids []uint
			if err := h.db.WithContext(ctx).Model(&model.SetupSession{}).Where("public_rest_state IN ('enabling','disabling')").Pluck("id", &ids).Error; err == nil {
				for _, id := range ids {
					go h.runPublicREST(ctx, id)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

func (h *SetupHandler) runPublicREST(parent context.Context, id uint) {
	// The advisory lock is released on process death. No row lock is held
	// during network calls, so readers can poll and competing jobs fail fast.
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var locked bool
		if err := tx.Raw("SELECT pg_try_advisory_xact_lock(?, ?)", 565442, int64(id)).Scan(&locked).Error; err != nil || !locked {
			return err
		}
		var s model.SetupSession
		if err := tx.First(&s, id).Error; err != nil {
			return err
		}
		if !s.PublicRESTBusy() {
			return nil
		}
		enable := s.PublicRESTState == "enabling"
		ctx, cancel := context.WithTimeout(parent, 20*time.Minute)
		defer cancel()
		fields, changeErr := h.publicRESTChange(ctx, s, enable)
		if parent.Err() != nil {
			return nil
		}
		if fields == nil {
			fields = map[string]any{}
		}
		state := ""
		if changeErr != nil {
			log.Printf("[public-rest] session %d: %v", id, changeErr)
			state = "disable_failed"
			if enable {
				state = "enable_failed"
			}
		} else if !enable {
			fields["public_rest_enable_after"] = time.Now().Add(10 * time.Minute)
		} else {
			fields["public_rest_enable_after"] = nil
		}
		fields["public_rest_state"] = state
		return tx.Model(&s).Where("public_rest_state = ?", s.PublicRESTState).Updates(fields).Error
	})
	if err != nil {
		log.Printf("[public-rest] worker %d: %v", id, err)
	}
}
