package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ic3software/vtafarm-api/internal/middleware"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/testutil"
)

func TestCPUThrottledIncidentLifecycle(t *testing.T) {
	db := testutil.Postgres(t)
	session := testutil.SetupSession(t, db, model.ModeFullStack)
	if err := db.Model(&session).Update("status", "running").Error; err != nil {
		t.Fatal(err)
	}
	h := &SetupHandler{db: db}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/webhook", nil)
	alert := alertmanagerAlert{
		Status: "firing", StartsAt: time.Now().UTC().Truncate(time.Second), Fingerprint: "cpu-throttled",
		Labels: map[string]string{
			"alertname": "VTAFarmCPUThrottled", "audience": "tenant", "label_app": "fs-mediator",
			"label_session_id": fmt.Sprint(session.ID), "resource": "cpu", "severity": "warning",
		},
		Annotations: map[string]string{"summary": "CPU throttling (last 24h)", "usage_percent": "1.4"},
	}
	for range 2 {
		if ok, err := h.recordTenantAlert(c, alert); !ok || err != nil {
			t.Fatalf("record firing = %v, %v", ok, err)
		}
	}
	var incidents []model.Incident
	if err := db.Find(&incidents).Error; err != nil {
		t.Fatal(err)
	}
	if len(incidents) != 1 {
		t.Fatalf("got %d incidents, want 1", len(incidents))
	}
	got := incidents[0]
	if got.IncidentType != "cpu_throttled" || got.Component != "mediator" || got.Resource != "cpu" ||
		got.Severity != "warning" || got.Suppressed || got.Status != model.IncidentFiring ||
		got.UsagePercent == nil || *got.UsagePercent != 1.4 {
		t.Fatalf("CPU throttling incident = %+v", got)
	}
	alert.Status = "resolved"
	alert.EndsAt = alert.StartsAt.Add(time.Hour)
	if ok, err := h.recordTenantAlert(c, alert); !ok || err != nil {
		t.Fatalf("record resolution = %v, %v", ok, err)
	}
	if err := db.First(&got, got.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.Status != model.IncidentResolved || got.ResolvedAt == nil || !got.ResolvedAt.Equal(alert.EndsAt) {
		t.Fatalf("resolved CPU throttling incident = %+v", got)
	}
}

func TestStorageIncidentRetainsFirstReadingsOnResolution(t *testing.T) {
	db := testutil.Postgres(t)
	session := testutil.SetupSession(t, db, model.ModeVtaOnly)
	handler := &SetupHandler{db: db}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/webhook", nil)
	alert := alertmanagerAlert{
		Status: "firing", StartsAt: time.Now().UTC().Truncate(time.Second), Fingerprint: "storage-sample",
		Labels: map[string]string{
			"alertname": "VTAFarmStorageUsageCritical", "audience": "tenant", "label_app": "vta",
			"label_session_id": fmt.Sprint(session.ID), "resource": "storage", "severity": "critical",
		},
		Annotations: map[string]string{
			"storage_requested_bytes": "200000", "storage_used_bytes": "150000",
			"storage_available_bytes": "0", "usage_percent": "100.0",
		},
	}
	if ok, err := handler.recordTenantAlert(c, alert); !ok || err != nil {
		t.Fatalf("record firing = %v, %v", ok, err)
	}
	alert.Status = "resolved"
	alert.EndsAt = alert.StartsAt.Add(time.Minute)
	alert.Annotations["storage_available_bytes"] = "150000"
	alert.Annotations["usage_percent"] = "50.0"
	if ok, err := handler.recordTenantAlert(c, alert); !ok || err != nil {
		t.Fatalf("record resolution = %v, %v", ok, err)
	}
	var incident model.Incident
	if err := db.First(&incident).Error; err != nil {
		t.Fatal(err)
	}
	got := toIncidentResponse(incident, session.VtaName)
	if got.Status != "resolved" || got.UsagePercent == nil || *got.UsagePercent != 100 ||
		got.Storage == nil || got.Storage.Requested == nil || *got.Storage.Requested != 200000 ||
		got.Storage.Used != 150000 || got.Storage.Available != 0 {
		t.Fatalf("resolved storage incident = %+v, readings = %+v", got, got.Storage)
	}
}

func TestAlertmanagerWebhookLifecycleAndUserIncidentAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testutil.Postgres(t)
	user := newAdminTestUser(t)
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	session := model.SetupSession{
		UserID: user.ID, VtaName: "alert-session", Mode: model.ModeVtaOnly,
		Status: "running", Domain: "example.com", Subdomain: "alert-session",
	}
	if err := db.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	h := &SetupHandler{db: db}
	h.ConfigureAlertmanagerWebhook("test-token")
	router := gin.New()
	router.POST("/webhook", h.AlertmanagerWebhook)
	router.GET("/setup/:id/incidents", func(c *gin.Context) {
		c.Set(middleware.ContextUserID, user.ID)
		h.SessionIncidents(c)
	})
	router.GET("/user/incidents", func(c *gin.Context) {
		c.Set(middleware.ContextUserID, user.ID)
		h.UserIncidents(c)
	})
	router.PATCH("/setup/:id/incidents/read", func(c *gin.Context) {
		c.Set(middleware.ContextUserID, user.ID)
		h.MarkSessionIncidentsRead(c)
	})
	router.PATCH("/setup/:id/incidents/:incident_id", func(c *gin.Context) {
		c.Set(middleware.ContextUserID, user.ID)
		h.MarkSessionIncidentRead(c)
	})

	started := time.Date(2026, 11, 24, 14, 32, 0, 0, time.UTC)
	payload := func(status string, endsAt time.Time) string {
		body, err := json.Marshal(alertmanagerWebhook{Status: status, Alerts: []alertmanagerAlert{{
			Status: status, StartsAt: started, EndsAt: endsAt, Fingerprint: "fingerprint-1",
			Labels: map[string]string{
				"alertname": "VTAFarmMemoryUsageCritical", "audience": "tenant", "cluster": "dev",
				"label_session_id": fmt.Sprint(session.ID), "label_app": "vta", "resource": "memory", "severity": "critical",
			},
			Annotations: map[string]string{"summary": "Memory usage is above 90%", "description": "Memory pressure", "usage_percent": "93.5"},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	request := func(method, path, body, token string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		router.ServeHTTP(w, req)
		return w
	}
	if w := request(http.MethodPost, "/webhook", payload("firing", time.Time{}), ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized webhook = %d: %s", w.Code, w.Body.String())
	}
	for range 2 {
		if w := request(http.MethodPost, "/webhook", payload("firing", time.Time{}), "test-token"); w.Code != http.StatusAccepted {
			t.Fatalf("firing webhook = %d: %s", w.Code, w.Body.String())
		}
	}
	var incidents []model.Incident
	if err := db.Find(&incidents).Error; err != nil {
		t.Fatal(err)
	}
	if len(incidents) != 1 || incidents[0].Status != model.IncidentFiring || incidents[0].UsagePercent == nil || *incidents[0].UsagePercent != 93.5 {
		t.Fatalf("firing incidents = %+v", incidents)
	}
	resolvedAt := started.Add(3 * time.Minute)
	if w := request(http.MethodPost, "/webhook", payload("resolved", resolvedAt), "test-token"); w.Code != http.StatusAccepted {
		t.Fatalf("resolved webhook = %d: %s", w.Code, w.Body.String())
	}
	w := request(http.MethodGet, "/setup/alert-session/incidents", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list incidents = %d: %s", w.Code, w.Body.String())
	}
	var response struct {
		Incidents []incidentResponse `json:"incidents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Incidents) != 1 || response.Incidents[0].Status != model.IncidentResolved ||
		response.Incidents[0].DowntimeSeconds == nil || *response.Incidents[0].DowntimeSeconds != 180 {
		t.Fatalf("resolved incidents = %+v", response.Incidents)
	}
	w = request(http.MethodGet, "/setup/alert-session/incidents?status=resolved&resource=memory&range=all&page=1&limit=1", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("filtered incidents = %d: %s", w.Code, w.Body.String())
	}
	var filtered incidentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &filtered); err != nil {
		t.Fatal(err)
	}
	if len(filtered.Incidents) != 1 || filtered.Total != 1 || filtered.Page != 1 || filtered.PageSize != 1 || filtered.TotalPages != 1 {
		t.Fatalf("filtered incident page = %+v", filtered)
	}
	for _, path := range []string{
		"/setup/alert-session/incidents?resource=network",
		"/setup/alert-session/incidents?range=2d",
		"/setup/alert-session/incidents?page=0",
	} {
		if w := request(http.MethodGet, path, "", ""); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid filter %q = %d: %s", path, w.Code, w.Body.String())
		}
	}
	if w := request(http.MethodGet, "/user/incidents", "", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"session_id":"alert-session"`) {
		t.Fatalf("user incidents = %d: %s", w.Code, w.Body.String())
	}
	incidentID := response.Incidents[0].PublicID
	if w := request(http.MethodPatch, "/setup/alert-session/incidents/read", `{}`, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("missing bulk selection = %d: %s", w.Code, w.Body.String())
	}
	w = request(http.MethodPatch, "/setup/alert-session/incidents/read", `{"incident_ids":["`+incidentID+`"]}`, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"updated":1`) {
		t.Fatalf("bulk mark selected read = %d: %s", w.Code, w.Body.String())
	}
	if err := db.Model(&model.Incident{}).Where("public_id = ?", incidentID).Update("read_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	w = request(http.MethodPatch, "/setup/alert-session/incidents/read", `{"all":true}`, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"updated":1`) {
		t.Fatalf("bulk mark all read = %d: %s", w.Code, w.Body.String())
	}
	if w := request(http.MethodPatch, "/setup/alert-session/incidents/"+incidentID, `{}`, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("missing read field = %d: %s", w.Code, w.Body.String())
	}
	w = request(http.MethodPatch, "/setup/alert-session/incidents/"+incidentID, `{"read":true}`, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"read_at"`) {
		t.Fatalf("mark read = %d: %s", w.Code, w.Body.String())
	}
}

func TestMarkPlatformStackIncidentsRead(t *testing.T) {
	db := testutil.Postgres(t)
	h := &SetupHandler{db: db}
	userSession := testutil.SetupSession(t, db, model.ModeFullStack)
	router := gin.New()
	router.PATCH("/admin/platform-stack/incidents/read", h.MarkPlatformStackIncidentsRead)
	mark := func(body string, wantStatus, wantUpdated int) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/admin/platform-stack/incidents/read", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != wantStatus || (wantStatus == http.StatusOK && w.Body.String() != fmt.Sprintf(`{"updated":%d}`, wantUpdated)) {
			t.Fatalf("mark %s = %d %s, want %d with %d updates", body, w.Code, w.Body.String(), wantStatus, wantUpdated)
		}
	}
	mark(`{"all":true}`, http.StatusNotFound, 0)

	owner, err := h.systemAccount()
	if err != nil {
		t.Fatal(err)
	}
	stack := runningProvider()
	domain := model.Domain{UserID: owner.ID, Domain: stack.Domain, Kind: model.DomainKindPlatform}
	if err := db.Create(&domain).Error; err != nil {
		t.Fatal(err)
	}
	stack.UserID, stack.DomainID, stack.DomainType, stack.VtaName = owner.ID, &domain.ID, model.DomainPlatform, "platform"
	if err := db.Create(stack).Error; err != nil {
		t.Fatal(err)
	}
	createIncident := func(sessionID uint, suppressed bool) string {
		t.Helper()
		id := uuid.NewString()
		incident := model.Incident{
			PublicID: id, SetupSessionID: sessionID, Fingerprint: id, Suppressed: suppressed,
			Severity: "warning", Status: model.IncidentFiring, StartedAt: time.Now(), LastSeenAt: time.Now(),
			LabelsJSON: "{}", AnnotationsJSON: "{}",
		}
		if err := db.Create(&incident).Error; err != nil {
			t.Fatal(err)
		}
		return id
	}
	userID := createIncident(userSession.ID, false)
	first := createIncident(stack.ID, false)
	second := createIncident(stack.ID, true)
	createIncident(stack.ID, false)

	mark(`{}`, http.StatusBadRequest, 0)
	mark(fmt.Sprintf(`{"incident_ids":[%q]}`, first), http.StatusOK, 1)
	mark(fmt.Sprintf(`{"incident_ids":[%q,%q,%q]}`, first, second, userID), http.StatusOK, 1)
	mark(`{"all":true}`, http.StatusOK, 1)
	mark(`{"all":true}`, http.StatusOK, 0)

	var unread []string
	if err := db.Model(&model.Incident{}).Where("read_at IS NULL").Pluck("public_id", &unread).Error; err != nil {
		t.Fatal(err)
	}
	if len(unread) != 1 || unread[0] != userID {
		t.Fatalf("unread = %v, want only user incident %s", unread, userID)
	}
}
