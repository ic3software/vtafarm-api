package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ic3software/vtafarm-api/internal/config"
	"github.com/ic3software/vtafarm-api/internal/middleware"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/testutil"
)

func TestAdminRestartServiceAccess(t *testing.T) {
	db := testutil.Postgres(t)
	session := testutil.SetupSession(t, db, model.ModeFullStack)
	cfg := &config.Config{JWTSecret: t.Name(), WebAuthn: config.WebAuthnConfig{
		RPID: "localhost", RPDisplayName: "Test", RPOrigins: []string{"http://localhost"},
	}}
	router := Setup(t.Context(), db, nil, nil, nil, nil, nil, nil, nil, nil, nil, cfg)
	path := "/api/v1/admin/setup-sessions/" + session.VtaName + "/components/mediator/restart"
	for _, tc := range []struct {
		name, cookie, role string
		want               int
	}{
		{"anonymous", "", "", http.StatusUnauthorized},
		{"user cookie", middleware.CookieUser, model.RoleUser, http.StatusUnauthorized},
		{"user role", middleware.CookieAdmin, model.RoleUser, http.StatusForbidden},
		{"admin reaches session readiness guard", middleware.CookieAdmin, model.RoleAdmin, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, path, nil)
			if tc.cookie != "" {
				token, err := middleware.GenerateToken(session.UserID+1, tc.role, cfg.JWTSecret)
				if err != nil {
					t.Fatal(err)
				}
				req.AddCookie(&http.Cookie{Name: tc.cookie, Value: token})
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("got %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
		})
	}
}
