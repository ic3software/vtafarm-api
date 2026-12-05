package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/ic3software/vtafarm-api/internal/middleware"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/testutil"
	"gorm.io/gorm"
)

func TestRestartServiceAdmission(t *testing.T) {
	db := testutil.Postgres(t)
	session := testutil.SetupSession(t, db, model.ModeVtaOnly)
	h := &SetupHandler{db: db}
	userID := session.UserID
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(middleware.ContextUserID, userID) })
	router.POST("/setup/:id/components/:component/restart", h.RestartService)
	check := func(component string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("POST", "/setup/"+session.VtaName+"/components/"+component+"/restart", nil))
		if w.Code != want {
			t.Fatalf("%s status %d, want %d: %s", component, w.Code, want, w.Body.String())
		}
	}
	userID++
	check("vta", http.StatusNotFound)
	userID = session.UserID
	check("vta", http.StatusConflict)
	if err := db.Model(&session).Update("status", "running").Error; err != nil {
		t.Fatal(err)
	}
	check("mediator", http.StatusBadRequest)
	check("vta", http.StatusServiceUnavailable) // An eligible request reaches the Kubernetes client.
	if err := db.Model(&session).Update("mode", model.ModeFullStack).Error; err != nil {
		t.Fatal(err)
	}
	for _, component := range []string{"vta", "mediator", "dids", "vtc"} {
		check(component, http.StatusServiceUnavailable)
	}
	check("unknown", http.StatusBadRequest)
	check("trust-registry", http.StatusBadRequest)
	if err := db.Model(&session).Updates(map[string]any{"trust_registry_state": "active", "trust_registry_enabled": true, "trust_registry_did": "did:example:test"}).Error; err != nil {
		t.Fatal(err)
	}
	check("trust-registry", http.StatusServiceUnavailable)

	release, err := h.acquireSessionMaintenance(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	check("mediator", http.StatusConflict)
	batch := model.UpgradeBatch{Status: model.UpgradeBatchRunning, UserID: &userID}
	if err := db.Create(&batch).Error; err != nil {
		t.Fatal(err)
	}
	queueUpgrade := func(tx *gorm.DB) error {
		return createUpgradeTasks(tx, []model.UpgradeTask{{BatchID: batch.ID, SessionID: session.ID, Component: "mediator", FromImage: "old", ToImage: "new", Status: model.UpgradeTaskPending}})
	}
	if err := db.Transaction(queueUpgrade); !errors.Is(err, errAclJobBusy) {
		t.Fatalf("upgrade during maintenance: %v", err)
	}
	release()
	if err := db.Transaction(queueUpgrade); err != nil {
		t.Fatal(err)
	}
	check("mediator", http.StatusConflict)
}
