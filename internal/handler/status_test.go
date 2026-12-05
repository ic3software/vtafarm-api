package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type fakePublicStatusChecks struct {
	farmComponents     farmComponentStatus
	farmErr            error
	platformComponents platformComponentStatus
	platformErr        error
}

func (f *fakePublicStatusChecks) Farm(context.Context) (farmComponentStatus, error) {
	return f.farmComponents, f.farmErr
}
func (f *fakePublicStatusChecks) Platform(context.Context) (platformComponentStatus, error) {
	return f.platformComponents, f.platformErr
}

func TestStatusHandlerResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fixed := time.Date(2026, 10, 24, 23, 0, 0, 0, time.FixedZone("test", -7*60*60))

	tests := []struct {
		name           string
		path           string
		configure      func(*fakePublicStatusChecks)
		wantCode       int
		wantStatus     string
		wantComponents map[string]string
	}{
		{
			name: "farm operational", path: "/farm", wantCode: http.StatusOK, wantStatus: "operational",
			configure: func(f *fakePublicStatusChecks) {
				f.farmComponents = farmComponentStatus{Database: "operational", Kubernetes: "operational", Vault: "operational"}
			},
			wantComponents: map[string]string{"database": "operational", "kubernetes": "operational", "vault": "operational"},
		},
		{
			name: "farm exposes sanitized component failures", path: "/farm", wantCode: http.StatusServiceUnavailable, wantStatus: "unavailable",
			configure: func(f *fakePublicStatusChecks) {
				f.farmComponents = farmComponentStatus{Database: "unavailable", Kubernetes: "operational", Vault: "unavailable"}
				f.farmErr = errors.New("private failure detail")
			},
			wantComponents: map[string]string{"database": "unavailable", "kubernetes": "operational", "vault": "unavailable"},
		},
		{
			name: "platform operational", path: "/platform", wantCode: http.StatusOK, wantStatus: "operational",
			configure: func(f *fakePublicStatusChecks) {
				f.platformComponents = platformComponentStatus{VTA: "operational", Mediator: "operational", DIDs: "operational", VTC: "operational"}
			},
			wantComponents: map[string]string{"vta": "operational", "mediator": "operational", "dids": "operational", "vtc": "operational"},
		},
		{
			name: "platform exposes sanitized component failures", path: "/platform", wantCode: http.StatusServiceUnavailable, wantStatus: "unavailable",
			configure: func(f *fakePublicStatusChecks) {
				f.platformComponents = platformComponentStatus{VTA: "unavailable", Mediator: "unavailable", DIDs: "operational", VTC: "operational"}
				f.platformErr = errors.New("private failure detail")
			},
			wantComponents: map[string]string{"vta": "unavailable", "mediator": "unavailable", "dids": "operational", "vtc": "operational"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checks := &fakePublicStatusChecks{}
			tt.configure(checks)
			h := &StatusHandler{checks: checks, timeout: time.Second, now: func() time.Time { return fixed }}
			router := gin.New()
			router.GET("/farm", h.Farm)
			router.GET("/platform", h.Platform)

			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, tt.path, nil))
			if resp.Code != tt.wantCode {
				t.Fatalf("status code = %d, want %d; body = %s", resp.Code, tt.wantCode, resp.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body["status"] != tt.wantStatus || body["checked_at"] != "2026-10-25T06:00:00Z" {
				t.Fatalf("body = %#v", body)
			}
			wantFields := 2
			if tt.wantComponents != nil {
				wantFields = 3
				components, ok := body["components"].(map[string]any)
				if !ok {
					t.Fatalf("components = %#v", body["components"])
				}
				for component, want := range tt.wantComponents {
					if components[component] != want {
						t.Errorf("components[%q] = %#v, want %q", component, components[component], want)
					}
				}
			}
			if len(body) != wantFields {
				t.Fatalf("public response leaked extra fields: %#v", body)
			}
			if resp.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q", resp.Header().Get("Cache-Control"))
			}
			if strings.Contains(resp.Body.String(), "private failure detail") {
				t.Fatal("public response leaked the internal error")
			}
		})
	}
}

func TestRunStatusChecksCollectsConcurrentFailures(t *testing.T) {
	var arrived atomic.Int32
	ready := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if arrived.Add(1) == 4 {
			close(ready)
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		if r.URL.Path == "/vta" || r.URL.Path == "/mediator" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	checks := &livePublicStatusChecks{http: server.Client()}
	components, err := runStatusChecks(t.Context(), []statusComponentCheck{
		{component: "vta", check: func(ctx context.Context) error { return checks.probe(ctx, server.URL+"/vta") }},
		{component: "mediator", check: func(ctx context.Context) error { return checks.probe(ctx, server.URL+"/mediator") }},
		{component: "dids", check: func(ctx context.Context) error { return checks.probe(ctx, server.URL+"/dids") }},
		{component: "vtc", check: func(ctx context.Context) error { return checks.probe(ctx, server.URL+"/vtc") }},
	})
	if err == nil || !strings.Contains(err.Error(), "vta:") || !strings.Contains(err.Error(), "mediator:") {
		t.Fatalf("error = %v, want both VTA and mediator failures", err)
	}
	want := map[string]string{"vta": "unavailable", "mediator": "unavailable", "dids": "operational", "vtc": "operational"}
	for component, wantStatus := range want {
		if components[component] != wantStatus {
			t.Errorf("components[%q] = %q, want %q", component, components[component], wantStatus)
		}
	}
}

func TestStatusProbe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()

	checks := &livePublicStatusChecks{http: &http.Client{
		Timeout: time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
	if err := checks.probe(t.Context(), server.URL+"/ok"); err != nil {
		t.Fatalf("healthy probe failed: %v", err)
	}
	if err := checks.probe(t.Context(), server.URL+"/down"); err == nil {
		t.Fatal("503 probe succeeded")
	}
	if err := checks.probe(t.Context(), server.URL+"/redirect"); err == nil {
		t.Fatal("redirect probe succeeded")
	}
}

func TestValidateStatusProbeURL(t *testing.T) {
	tests := []struct {
		name   string
		url    string
		domain string
		valid  bool
	}{
		{name: "subdomain", url: "https://vta.firstperson.dev/health", domain: "firstperson.dev", valid: true},
		{name: "explicit HTTPS port", url: "https://vta.firstperson.dev:443/health", domain: "firstperson.dev", valid: true},
		{name: "wrong scheme", url: "http://vta.firstperson.dev/health", domain: "firstperson.dev"},
		{name: "lookalike domain", url: "https://vta.firstperson.dev.example.com/health", domain: "firstperson.dev"},
		{name: "credentials", url: "https://user@example.com/health", domain: "example.com"},
		{name: "query", url: "https://vta.firstperson.dev/health?target=other", domain: "firstperson.dev"},
		{name: "nonstandard port", url: "https://vta.firstperson.dev:8443/health", domain: "firstperson.dev"},
		{name: "missing cluster domain", url: "https://vta.firstperson.dev/health", domain: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateStatusProbeURL(tt.url, tt.domain)
			if (err == nil) != tt.valid {
				t.Fatalf("error = %v, valid = %v", err, tt.valid)
			}
		})
	}
}

// captureLog redirects the standard logger for the duration of a test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

func retryTestChecks(client *http.Client) *livePublicStatusChecks {
	return &livePublicStatusChecks{
		http:              client,
		internalHTTP:      client,
		attemptTimeout:    100 * time.Millisecond,
		retryDelay:        time.Millisecond,
		diagnosticTimeout: 500 * time.Millisecond,
	}
}

func TestProbeWithRetryRecoversFromSlowFirstAttempt(t *testing.T) {
	logs := captureLog(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-r.Context().Done() // the first attempt hangs past its timeout
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	checks := retryTestChecks(server.Client())
	if err := checks.probeWithRetry(t.Context(), "mediator", server.URL+"/public", ""); err != nil {
		t.Fatalf("probe failed after a successful retry: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
	if !strings.Contains(logs.String(), "public status platform mediator: recovered on attempt 2") {
		t.Fatalf("log = %q, want the recovery noted", logs.String())
	}
}

func TestProbeWithRetryLogsInClusterDiagnostic(t *testing.T) {
	logs := captureLog(t)
	var publicCalls, internalCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal" {
			internalCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		publicCalls.Add(1)
		<-r.Context().Done()
	}))
	defer server.Close()

	checks := retryTestChecks(server.Client())
	err := checks.probeWithRetry(t.Context(), "mediator", server.URL+"/public", server.URL+"/internal")
	if err == nil {
		t.Fatal("probe succeeded although every public attempt timed out")
	}
	if got := publicCalls.Load(); got != statusProbeAttempts {
		t.Fatalf("public calls = %d, want %d", got, statusProbeAttempts)
	}
	if got := internalCalls.Load(); got != 1 {
		t.Fatalf("in-cluster calls = %d, want 1", got)
	}
	out := logs.String()
	if !strings.Contains(out, "public status platform mediator: public probe failed after 2 attempt(s)") ||
		!strings.Contains(out, "in-cluster ok in ") {
		t.Fatalf("log = %q, want the failure and the in-cluster result", out)
	}
}

func TestProbeWithRetryDoesNotRetryHTTPStatus(t *testing.T) {
	logs := captureLog(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		calls.Add(1)
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	checks := retryTestChecks(server.Client())
	err := checks.probeWithRetry(t.Context(), "vtc", server.URL+"/public", server.URL+"/internal")
	var statusErr *statusHTTPError
	if !errors.As(err, &statusErr) || statusErr.code != http.StatusServiceUnavailable || err.Error() != "HTTP 503" {
		t.Fatalf("error = %v, want HTTP 503", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1 (an HTTP status is not retried)", got)
	}
	if !strings.Contains(logs.String(), "after 1 attempt(s): HTTP 503; in-cluster failed: HTTP 503") {
		t.Fatalf("log = %q", logs.String())
	}
}

func TestProbeWithRetryWithoutInternalTarget(t *testing.T) {
	logs := captureLog(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer server.Close()

	checks := retryTestChecks(server.Client())
	if err := checks.probeWithRetry(t.Context(), "dids", server.URL, ""); err == nil {
		t.Fatal("502 probe succeeded")
	}
	if !strings.Contains(logs.String(), "in-cluster not checked") {
		t.Fatalf("log = %q", logs.String())
	}
}

func TestPlatformDiagnosticStopsOnRequestCancellation(t *testing.T) {
	logs := captureLog(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal" {
			cancel()
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	checks := retryTestChecks(server.Client())
	err := checks.probeWithRetry(ctx, "vtc", server.URL, server.URL+"/internal")
	var statusErr *statusHTTPError
	if !errors.As(err, &statusErr) || statusErr.code != http.StatusServiceUnavailable {
		t.Fatalf("public probe error = %v, want HTTP 503", err)
	}
	if !strings.Contains(logs.String(), context.Canceled.Error()) {
		t.Fatalf("log = %q, want canceled diagnostic", logs.String())
	}
}

func TestPlatformCheckFitsOverallBudget(t *testing.T) {
	worst := statusPlatformCheckTimeout
	if worst >= statusOverallTimeout {
		t.Fatalf("worst-case platform check %v does not fit the %v overall budget", worst, statusOverallTimeout)
	}
}

func TestPlatformInternalTargets(t *testing.T) {
	got := platformInternalTargets("vtafarm-user-1", 67)
	want := map[string]string{
		"vta":      "http://fs-67-vta.vtafarm-user-1.svc:8100/health",
		"mediator": "http://fs-67-mediator.vtafarm-user-1.svc:7037/mediator/v1/readyz",
		"dids":     "http://fs-67-dids.vtafarm-user-1.svc:8534/health",
		"vtc":      "http://fs-67-vtc.vtafarm-user-1.svc:8200/health",
	}
	if len(got) != len(want) {
		t.Fatalf("targets = %v, want %v", got, want)
	}
	for component, wantURL := range want {
		if got[component] != wantURL {
			t.Errorf("targets[%q] = %q, want %q", component, got[component], wantURL)
		}
	}
	// Every public component needs a diagnostic target.
	components := unknownPlatformComponentStatus()
	for component := range got {
		components.set(component, "seen")
	}
	if components.VTA != "seen" || components.Mediator != "seen" || components.DIDs != "seen" || components.VTC != "seen" {
		t.Fatalf("diagnostic targets do not cover every platform component: %+v", components)
	}
}
