package handler

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/ic3software/vtafarm-api/internal/connection"
	"github.com/ic3software/vtafarm-api/internal/middleware"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/testutil"
)

func TestPublicRESTAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testutil.Postgres(t)
	s := testutil.SetupSession(t, db, model.ModeVtaOnly)
	s.Status = "running"
	s.VtaName = "alice"
	s.VtaImage = "vta:test"
	s.Domain, s.Subdomain = "", ""
	s.MediatorDid = "did:web:relay.example.org"
	s.VtaDid = "did:webvh:scid:dids.example.org:alice-vta"
	s.DIDHostingDid = "did:webvh:host:dids.example.org"
	s.DidHostingServerURL = "https://dids.example.org"
	s.DidHostingControlURL = s.DidHostingServerURL
	s.VtaDidUrl = s.DidHostingServerURL + "/alice-vta"
	if err := db.Save(&s).Error; err != nil {
		t.Fatal(err)
	}
	h := &SetupHandler{db: db, clusterDomain: "example.org", publicRESTContext: t.Context()}
	var calls atomic.Int32
	started := make(chan struct{})
	finish := make(chan struct{})
	h.publicRESTChange = func(ctx context.Context, current model.SetupSession, enable bool) (map[string]any, error) {
		switch calls.Add(1) {
		case 1:
			close(started)
			select {
			case <-finish:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, errors.New("simulated stale DID")
		case 5:
			return nil, errors.New("simulated DNS failure")
		}
		if enable {
			return map[string]any{"domain": "example.org", "subdomain": "vta-alice", "cf_record_id": "record"}, nil
		}
		return map[string]any{"domain": "", "subdomain": "", "cf_record_id": ""}, nil
	}
	router := gin.New()
	uid := s.UserID
	router.Use(func(c *gin.Context) { c.Set(middleware.ContextUserID, uid) })
	router.PUT("/setup/:id/public-rest", h.SetPublicREST)
	request := func(body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("PUT", "/setup/alice/public-rest", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("want %d got %d %s", want, w.Code, w.Body)
		}
	}
	await := func(want string) model.SetupSession {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			var current model.SetupSession
			if err := db.First(&current, s.ID).Error; err != nil {
				t.Fatal(err)
			}
			if publicRESTDetails(&current)["state"] == want {
				return current
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("missing state %s", want)
		return model.SetupSession{}
	}
	const on = `{"enabled":true}`
	const off = `{"enabled":false}`
	request(on, 403)
	request(off, 200)
	uid++
	request(on, 404)
	request(off, 404)
	uid = s.UserID
	if err := db.Model(&model.User{}).Where("id = ?", uid).Update("fullstack_access", true).Error; err != nil {
		t.Fatal(err)
	}
	request("{}", 400)
	request(off, 200)
	request(on, 202)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start")
	}
	await("enabling")
	request(on, 409)
	request(off, 409)
	h.runPublicREST(t.Context(), s.ID)
	if calls.Load() != 1 {
		t.Fatal("duplicate worker")
	}
	if err := connection.Stop(t.Context(), db, s.ID); !errors.Is(err, connection.ErrPublicRESTBusy) {
		t.Fatalf("delete guard: %v", err)
	}
	if release, err := h.acquireSessionMaintenance(s.ID); err == nil {
		release()
		t.Fatal("maintenance admitted")
	}
	close(finish)
	await("enable_failed")
	request(on, 202)
	current := await("enabled")
	if h.sessionDetail(&current)["url"] != "https://vta-alice.example.org" {
		t.Fatal("missing public URL")
	}
	request(on, 200)
	request(off, 202)
	current = await("disabled")
	if current.CFRecordID != "" || current.PublicRESTEnableAfter == nil || h.sessionDetail(&current)["url"] != nil {
		t.Fatal("unexpected private state")
	}
	request(on, 409)
	if calls.Load() != 3 {
		t.Fatal("unexpected side effects")
	}
	// A restarted replica should recover a persisted operation without a PUT.
	if err := db.Model(&s).Updates(map[string]any{"public_rest_enable_after": nil, "public_rest_state": "enabling"}).Error; err != nil {
		t.Fatal(err)
	}
	h.runPublicREST(t.Context(), s.ID)
	await("enabled")
	if err := db.Model(&model.User{}).Where("id = ?", uid).Update("fullstack_access", false).Error; err != nil {
		t.Fatal(err)
	}
	// An owner who lost Full Stack Access can still close an existing route.
	request(on, 403)
	uid++
	request(off, 404)
	uid = s.UserID
	request(off, 202)
	await("disable_failed")
	request(on, 403)
	request(off, 202)
	current = await("disabled")
	if current.PublicURL() != "" || current.CFRecordID != "" || calls.Load() != 6 {
		t.Fatal("owner could not disable public REST after losing Full Stack Access")
	}
	request(on, 403)
	request(off, 200)
	if err := db.Model(&s).Update("connection_source", model.ConnectionExternal).Error; err != nil {
		t.Fatal(err)
	}
	request(off, 409)
	if err := db.Model(&model.User{}).Where("id = ?", uid).Update("fullstack_access", true).Error; err != nil {
		t.Fatal(err)
	}
	request(on, 409)
}
