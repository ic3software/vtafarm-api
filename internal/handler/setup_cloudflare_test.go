package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/ic3software/vtafarm-api/internal/cloudflare"
	"github.com/ic3software/vtafarm-api/internal/middleware"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/testutil"
)

func TestCloudflareSetupError(t *testing.T) {
	status, err := cloudflareSetupError(cloudflare.ErrAccessDenied, "failed to create DNS record")
	if status != http.StatusFailedDependency || !strings.Contains(err.Error(), "contact your administrator") {
		t.Fatalf("denied access: got %d %v", status, err)
	}

	conflict := errors.New("record already exists")
	status, err = cloudflareSetupError(conflict, "failed to create DNS record")
	if status != http.StatusBadGateway || !errors.Is(err, conflict) {
		t.Fatalf("DNS record conflict: got %d %v", status, err)
	}
}

func TestVtaOnlySetupWithoutCloudflare(t *testing.T) {
	db := testutil.Postgres(t)
	user := model.User{UniqueId: "dns-test", FullstackAccess: true}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	stack := runningProvider()
	domain := model.Domain{UserID: user.ID, Domain: stack.Domain, Kind: model.DomainKindPlatform}
	if err := db.Create(&domain).Error; err != nil {
		t.Fatal(err)
	}
	stack.UserID, stack.DomainID, stack.DomainType, stack.VtaName = user.ID, &domain.ID, model.DomainPlatform, "platform"
	if err := db.Create(stack).Error; err != nil {
		t.Fatal(err)
	}

	h := &SetupHandler{db: db}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(middleware.ContextUserID, user.ID) })
	r.POST("/setup", h.Create)
	r.POST("/setup/validate", h.Validate)
	post := func(path, body string, want int) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: got %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		var result map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	post("/setup/validate?mode=vta_only", "", http.StatusOK)
	post("/setup/validate", "", http.StatusServiceUnavailable)
	body := `{"mode":"vta_only","vta_name":"alice","vta_image":"vta:test"}`
	response := post("/setup", body, http.StatusCreated)
	if response["url"] != nil || response["status"] != model.StatusSetupPending {
		t.Fatalf("unexpected create response: %v", response)
	}
	var session model.SetupSession
	if err := db.Where("vta_name = ?", "alice").First(&session).Error; err != nil {
		t.Fatal(err)
	}
	if session.Subdomain != "" || session.CFRecordID != "" || session.PublicURL() != "" || session.MediatorDid != stack.MediatorDid || session.VtaDidUrl != stack.DidsURL()+"/alice-vta" {
		t.Fatal("VTA-only session should have a hosted DID path and mediator without its own hostname")
	}
	post("/setup", body, http.StatusConflict)
	post("/setup", `{"mode":"full_stack","vta_name":"full","vta_image":"vta:test"}`, http.StatusServiceUnavailable)
}
