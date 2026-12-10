package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/ic3software/vtafarm-api/internal/middleware"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/testutil"
	"github.com/ic3software/vtafarm-api/internal/upgrade"
)

func TestGetSessionUpgradeWithoutHistoryReturnsNoContent(t *testing.T) {
	db := testutil.Postgres(t)
	session := testutil.SetupSession(t, db, model.ModeVtaOnly)
	h := &UpgradeHandler{db: db}

	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(middleware.ContextUserID, session.UserID) })
	r.GET("/setup/:id/upgrade", h.GetForSession)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/setup/"+session.VtaName+"/upgrade", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status=%d want %d; body=%s", w.Code, http.StatusNoContent, w.Body.String())
	}
}

func TestSessionUpgradeControls(t *testing.T) {
	db := testutil.Postgres(t)
	owner := testutil.SetupSession(t, db, model.ModeFullStack)
	other := testutil.SetupSession(t, db, model.ModeFullStack)
	h := &UpgradeHandler{db: db, runner: upgrade.NewRunner(db, nil)}
	userID := owner.UserID
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(middleware.ContextUserID, userID) })
	r.POST("/setup/:id/upgrade/:batchID/cancel", h.CancelForSession)
	r.POST("/setup/:id/upgrade/:batchID/resume", h.ResumeForSession)

	act := func(session model.SetupSession, batchID uint, action string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		path := fmt.Sprintf("/setup/%s/upgrade/%d/%s", session.VtaName, batchID, action)
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code != want {
			t.Fatalf("%s: status=%d want %d; body=%s", path, w.Code, want, w.Body.String())
		}
	}
	createBatch := func(batch model.UpgradeBatch, session model.SetupSession, statuses ...string) model.UpgradeBatch {
		t.Helper()
		if err := db.Create(&batch).Error; err != nil {
			t.Fatal(err)
		}
		for i, status := range statuses {
			task := model.UpgradeTask{BatchID: batch.ID, SessionID: session.ID,
				Component: model.UpgradeComponents[i], Status: status, ToImage: "new"}
			if err := db.Create(&task).Error; err != nil {
				t.Fatal(err)
			}
		}
		return batch
	}

	paused := model.UpgradeBatch{Status: model.UpgradeBatchPaused, UserID: &owner.UserID}
	batch := createBatch(paused, owner, model.UpgradeTaskRolledBack, model.UpgradeTaskPending)
	admin := model.Admin{UniqueId: "control-test"}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	adminBatch := createBatch(model.UpgradeBatch{Status: model.UpgradeBatchPaused, AdminID: &admin.ID}, owner, model.UpgradeTaskPending)
	for _, action := range []string{"resume", "cancel"} {
		act(owner, adminBatch.ID, action, http.StatusNotFound)
		userID = other.UserID
		act(owner, batch.ID, action, http.StatusNotFound)
		userID = owner.UserID
	}
	// A different session of the same owner also can't address this batch.
	if err := db.Model(&other).Update("user_id", owner.UserID).Error; err != nil {
		t.Fatal(err)
	}
	act(other, batch.ID, "resume", http.StatusNotFound)
	act(other, batch.ID, "cancel", http.StatusNotFound)

	act(owner, batch.ID, "cancel", http.StatusOK)
	act(owner, batch.ID, "resume", http.StatusConflict)
	act(owner, batch.ID, "cancel", http.StatusConflict)
	var statuses []string
	if err := db.Model(&model.UpgradeTask{}).Where("batch_id = ?", batch.ID).Order("id").Pluck("status", &statuses).Error; err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || statuses[0] != model.UpgradeTaskRolledBack || statuses[1] != model.UpgradeTaskSkipped {
		t.Fatalf("task statuses after cancellation = %v", statuses)
	}

	resumable := createBatch(paused, owner, model.UpgradeTaskRollingBack, model.UpgradeTaskPending)
	act(owner, resumable.ID, "resume", http.StatusConflict)
	if err := db.Model(&model.UpgradeTask{}).Where("batch_id = ? AND status = ?", resumable.ID, model.UpgradeTaskRollingBack).Update("status", model.UpgradeTaskRolledBack).Error; err != nil {
		t.Fatal(err)
	}
	// Force the pending task to fail its preflight locally so we can observe
	// exactly which task the resumed runner dispatched without a cluster.
	if err := db.Model(&owner).Update("trust_registry_state", "enabling").Error; err != nil {
		t.Fatal(err)
	}
	act(owner, resumable.ID, "resume", http.StatusOK)
	deadline := time.Now().Add(3 * time.Second)
	for {
		var b model.UpgradeBatch
		if err := db.First(&b, resumable.ID).Error; err != nil {
			t.Fatal(err)
		}
		if b.Status == model.UpgradeBatchPaused {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resumed batch stayed %s", b.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := db.Model(&model.UpgradeTask{}).Where("batch_id = ?", resumable.ID).Order("id").Pluck("status", &statuses).Error; err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || statuses[0] != model.UpgradeTaskRolledBack || statuses[1] != model.UpgradeTaskFailed {
		t.Fatalf("task statuses after resume = %v", statuses)
	}
}
