package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/ic3software/vtafarm-api/internal/config"
	"github.com/ic3software/vtafarm-api/internal/connection"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/setup"
	"github.com/ic3software/vtafarm-api/internal/testutil"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPoolActivationGateKeepsReleasedClaimAfterAdditionalConnection(t *testing.T) {
	db := testutil.Postgres(t)
	session := testutil.SetupSession(t, db, model.ModeVtaOnly)
	admin := model.Admin{UniqueId: "gate-test"}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	batch := model.PoolBatch{CreatedBy: admin.ID, Label: "gate-test", RequestedCount: 1, VtaImage: "example/vta:test"}
	if err := db.Create(&batch).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.PoolSession{SessionID: session.ID, BatchID: batch.ID}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	claim := model.MobileConnection{
		ID: uuid.NewString(), SessionID: session.ID, VtaDid: session.VtaDid, AdminDid: "did:key:original",
		Operation: connection.OperationProvisionVTA, Status: "released", CreatedAt: now.Add(-time.Hour),
		ConfirmedAt: &now, ReleasedAt: &now, ExpiresAt: now,
	}
	if err := db.Create(&claim).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&session).Updates(map[string]any{"admin_did": claim.AdminDid, "status": "running"}).Error; err != nil {
		t.Fatal(err)
	}
	activationID := setup.PoolActivationID(session.ID, claim.ID)
	var authorized atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != fmt.Sprintf("/apis/apps/v1/namespaces/test-%d/deployments/vta-%d", session.UserID, session.ID) {
			http.NotFound(w, r)
			return
		}
		deployment := appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}}
		if authorized.Load() {
			deployment.Annotations = map[string]string{k8s.PoolActivationAnnotation: activationID}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(deployment)
	}))
	defer server.Close()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	cfg := &config.Config{}
	cfg.K8s.NamespacePrefix = "test"
	cfg.K8s.Kubeconfig = filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(cfg.K8s.Kubeconfig, []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: %q}}]
contexts: [{name: test, context: {cluster: test}}]
current-context: test
`, server.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := k8s.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	handler := &PoolHandler{db: db, setup: &SetupHandler{k8s: client}}
	router := gin.New()
	router.GET("/:session_id/:activation_id", handler.PoolActivationGate)
	checkGate := func(id string, want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/%d/%s", session.ID, id), nil))
		if rec.Code != want {
			t.Fatalf("gate returned %d, want %d", rec.Code, want)
		}
	}
	checkGate(activationID, http.StatusAccepted)
	authorized.Store(true)
	checkGate(activationID, http.StatusOK)

	additional := model.MobileConnection{
		ID: uuid.NewString(), SessionID: session.ID, VtaDid: session.VtaDid,
		Operation: connection.OperationGrantACL, Status: "open", CreatedAt: now, ExpiresAt: now.Add(time.Minute),
	}
	if err := db.Create(&additional).Error; err != nil {
		t.Fatal(err)
	}
	checkGate(activationID, http.StatusOK)
	checkGate(setup.PoolActivationID(session.ID, additional.ID), http.StatusGone)
}
