package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/ic3software/vtafarm-api/internal/config"
	"github.com/ic3software/vtafarm-api/internal/k8s"
)

func TestStorageMonitor(t *testing.T) {
	const path = "/api/v1/monitor/storage"
	const token = "test-monitor"
	for _, tc := range []struct {
		name, robustness string
		since            time.Duration
		code             int
	}{
		{"healthy", "healthy", 0, 200},
		{"short degradation", "degraded", time.Minute, 200},
		{"sustained degradation", "degraded", 6 * time.Minute, 503},
		{"faulted", "faulted", 0, 503},
		{"unknown", "unknown", 0, 503},
		{"API error", "error", 0, 503},
		{"empty inventory", "empty", 0, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/volumes" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if tc.robustness == "error" {
					http.Error(w, "private error", http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.robustness == "empty" {
					fmt.Fprint(w, `{"apiVersion":"longhorn.io/v1beta2","kind":"VolumeList","items":[]}`)
					return
				}
				fmt.Fprintf(w, `{"apiVersion":"longhorn.io/v1beta2","kind":"VolumeList","items":[
					{"metadata":{"name":"private-volume"},"status":{"state":"attached","robustness":%q,"lastDegradedAt":%q}},
					{"status":{"state":"detached","robustness":"unknown"}}]}`, tc.robustness, time.Now().Add(-tc.since).UTC().Format(time.RFC3339))
			}))
			defer server.Close()
			t.Setenv("KUBERNETES_SERVICE_HOST", "")
			cfg := &config.Config{}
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
			h := NewMonitorHandler(nil, client, MonitorConfig{Token: token})
			router := gin.New()
			router.GET(path, h.BearerRequired, h.Storage)
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			var body struct {
				Status            string
				Volumes, Detached int
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			status := "ok"
			if tc.code == 503 {
				status = "alarm"
			}
			if rec.Code != tc.code || body.Status != status || strings.Contains(rec.Body.String(), "private") {
				t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body, tc.code, status)
			}
			if tc.robustness != "error" && tc.robustness != "empty" && (body.Volumes != 2 || body.Detached != 1) {
				t.Fatalf("wrong counts: %s", rec.Body)
			}
		})
	}
}

func TestStorageMonitorRequiresBearer(t *testing.T) {
	for _, tc := range []struct {
		token, header string
		code          int
	}{
		{"", "", 404}, {"test", "", 401}, {"test", "Bearer wrong", 401}, {"test", "Bearer test", 503},
	} {
		h := NewMonitorHandler(nil, nil, MonitorConfig{Token: tc.token})
		router := gin.New()
		router.GET("/storage", h.BearerRequired, h.Storage)
		req := httptest.NewRequest(http.MethodGet, "/storage?token=test", nil)
		req.Header.Set("Authorization", tc.header)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Fatalf("got %d, want %d", rec.Code, tc.code)
		}
	}
}
