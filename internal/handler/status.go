package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"

	"github.com/ic3software/vtafarm-api/internal/dnscheck"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/vault"
	"github.com/ic3software/vtafarm-api/internal/webvh"
)

const (
	statusProbeTimeout   = 3 * time.Second
	statusOverallTimeout = 10 * time.Second

	// A platform probe goes out through Cloudflare, so one slow edge response
	// must not report an outage by itself. A transport failure (timeout,
	// reset, refused) is retried once after a short pause; an HTTP status is a
	// definite answer and is not. Two attempts plus the pause plus the
	// operator diagnostic below fit inside statusOverallTimeout.
	statusProbeAttempts        = 2
	statusProbeRetryDelay      = 200 * time.Millisecond
	statusPlatformCheckTimeout = statusProbeAttempts*statusProbeTimeout + statusProbeRetryDelay + statusDiagnosticTimeout
	statusDiagnosticTimeout    = time.Second
)

// In-cluster Service port and health path of each full_stack component, as
// provisioned in internal/setup (orchestrator_fullstack.go and
// orchestrator_vtc.go). Used only for the operator diagnostic logged when a
// public probe fails; never part of a public response.
var platformInternalHealth = map[string]struct {
	name func(uint) string
	port int
	path string
}{
	"vta":      {k8s.FSVtaName, 8100, "/health"},
	"mediator": {k8s.FSMediatorName, 7037, "/mediator/v1/readyz"},
	"dids":     {k8s.FSDidsName, 8534, "/health"},
	"vtc":      {k8s.FSVtcName, 8200, "/health"},
}

type StatusConfig struct {
	ClusterDomain   string
	VaultAddr       string
	VaultSkipVerify bool
}

type publicStatusChecks interface {
	Farm(context.Context) (farmComponentStatus, error)
	Platform(context.Context) (platformComponentStatus, error)
}

type farmComponentStatus struct {
	Database   string `json:"database"`
	Kubernetes string `json:"kubernetes"`
	Vault      string `json:"vault"`
}

func unknownFarmComponentStatus() farmComponentStatus {
	return farmComponentStatus{
		Database:   "unknown",
		Kubernetes: "unknown",
		Vault:      "unknown",
	}
}

func (s *farmComponentStatus) set(component, status string) {
	switch component {
	case "database":
		s.Database = status
	case "kubernetes":
		s.Kubernetes = status
	case "vault":
		s.Vault = status
	}
}

type platformComponentStatus struct {
	VTA      string `json:"vta"`
	Mediator string `json:"mediator"`
	DIDs     string `json:"dids"`
	VTC      string `json:"vtc"`
}

func unknownPlatformComponentStatus() platformComponentStatus {
	return platformComponentStatus{
		VTA:      "unknown",
		Mediator: "unknown",
		DIDs:     "unknown",
		VTC:      "unknown",
	}
}

func (s *platformComponentStatus) set(component, status string) {
	switch component {
	case "vta":
		s.VTA = status
	case "mediator":
		s.Mediator = status
	case "dids":
		s.DIDs = status
	case "vtc":
		s.VTC = status
	}
}

// StatusHandler exposes customer-safe aggregate health. Detailed failures are
// logged for operators and never returned to the caller.
type StatusHandler struct {
	checks  publicStatusChecks
	timeout time.Duration
	now     func() time.Time
}

func NewStatusHandler(db *gorm.DB, k8sClient *k8s.Client, cfg StatusConfig) *StatusHandler {
	client := &http.Client{
		Timeout: statusProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	publicClient := webvh.NewPublicHTTPClient(statusProbeTimeout, dnscheck.New().LookupIPAddr)
	return &StatusHandler{
		checks: &livePublicStatusChecks{
			db: db, k8s: k8sClient, cfg: cfg, http: publicClient, internalHTTP: client,
		},
		timeout: statusOverallTimeout,
		now:     time.Now,
	}
}

func (h *StatusHandler) Farm(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), h.timeout)
	defer cancel()

	components, err := h.checks.Farm(ctx)
	h.respond(c, "infra", components, err)
}

func (h *StatusHandler) Platform(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), h.timeout)
	defer cancel()

	components, err := h.checks.Platform(ctx)
	h.respond(c, "platform", components, err)
}

func (h *StatusHandler) respond(c *gin.Context, component string, components any, err error) {
	status := "operational"
	code := http.StatusOK
	if err != nil {
		log.Printf("public status %s unavailable: %v", component, err)
		status, code = "unavailable", http.StatusServiceUnavailable
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(code, gin.H{
		"status":     status,
		"checked_at": h.now().UTC().Format(time.RFC3339),
		"components": components,
	})
}

type livePublicStatusChecks struct {
	db           *gorm.DB
	k8s          *k8s.Client
	cfg          StatusConfig
	http         *http.Client
	internalHTTP *http.Client

	// Zero means the package constants; tests shorten them.
	attemptTimeout    time.Duration
	retryDelay        time.Duration
	diagnosticTimeout time.Duration
}

func durationOr(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

func (h *livePublicStatusChecks) Farm(ctx context.Context) (farmComponentStatus, error) {
	checks := []statusComponentCheck{
		{component: "database", check: func(componentCtx context.Context) error {
			if h.db == nil {
				return errors.New("database unavailable")
			}
			sqlDB, err := h.db.DB()
			if err != nil {
				return fmt.Errorf("database handle: %w", err)
			}
			if err := sqlDB.PingContext(componentCtx); err != nil {
				return fmt.Errorf("database ping: %w", err)
			}
			return nil
		}},
		{component: "kubernetes", check: func(componentCtx context.Context) error {
			if h.k8s == nil {
				return errors.New("kubernetes client unavailable")
			}
			if err := h.k8s.Ping(componentCtx); err != nil {
				return fmt.Errorf("kubernetes ping: %w", err)
			}
			return nil
		}},
		{component: "vault", check: func(componentCtx context.Context) error {
			if h.cfg.VaultAddr == "" {
				return errors.New("vault not configured")
			}
			status, err := vault.Health(componentCtx, h.cfg.VaultAddr, h.cfg.VaultSkipVerify)
			if err != nil {
				return fmt.Errorf("vault health: %w", err)
			}
			if status != "ok" {
				return fmt.Errorf("vault state: %s", status)
			}
			return nil
		}},
	}

	components := unknownFarmComponentStatus()
	results, err := runStatusChecks(ctx, checks)
	for component, status := range results {
		components.set(component, status)
	}
	return components, err
}

func (h *livePublicStatusChecks) Platform(ctx context.Context) (platformComponentStatus, error) {
	components := unknownPlatformComponentStatus()
	stack, err := h.platformStack(ctx)
	if err != nil {
		return components, err
	}

	targets := []statusProbeTarget{
		{component: "vta", target: strings.TrimRight(stack.PublicURL(), "/") + "/health"},
		{component: "mediator", target: "https://" + stack.MediatorFQDN() + "/mediator/v1/readyz"},
		{component: "dids", target: strings.TrimRight(stack.DidsURL(), "/") + "/health"},
		{component: "vtc", target: "https://" + stack.VtcFQDN() + "/health"},
	}

	var internal map[string]string
	if h.k8s != nil {
		ns := h.k8s.UserNamespace(strconv.FormatUint(uint64(stack.UserID), 10))
		internal = platformInternalTargets(ns, stack.ID)
	}

	validChecks := make([]statusComponentCheck, 0, len(targets))
	failures := make([]error, 0, len(targets))
	for _, probe := range targets {
		if err := validateStatusProbeURL(probe.target, h.cfg.ClusterDomain); err != nil {
			components.set(probe.component, "unavailable")
			failures = append(failures, fmt.Errorf("%s target: %w", probe.component, err))
			continue
		}
		component, target := probe.component, probe.target
		validChecks = append(validChecks, statusComponentCheck{
			component: component,
			timeout:   statusPlatformCheckTimeout,
			check: func(componentCtx context.Context) error {
				return h.probeWithRetry(componentCtx, component, target, internal[component])
			},
		})
	}

	results, probeErr := runStatusChecks(ctx, validChecks)
	for component, status := range results {
		components.set(component, status)
	}
	if probeErr != nil {
		failures = append(failures, probeErr)
	}
	return components, errors.Join(failures...)
}

type statusProbeTarget struct {
	component string
	target    string
}

type statusComponentCheck struct {
	component string
	check     func(context.Context) error
	// timeout bounds the whole check; zero means statusProbeTimeout.
	timeout time.Duration
}

type statusComponentResult struct {
	component string
	err       error
}

func runStatusChecks(ctx context.Context, checks []statusComponentCheck) (map[string]string, error) {
	results := make(chan statusComponentResult, len(checks))

	var group errgroup.Group
	for _, check := range checks {
		check := check
		group.Go(func() error {
			componentCtx, cancel := context.WithTimeout(ctx, durationOr(check.timeout, statusProbeTimeout))
			defer cancel()
			results <- statusComponentResult{component: check.component, err: check.check(componentCtx)}
			return nil
		})
	}
	_ = group.Wait()
	close(results)

	statuses := make(map[string]string, len(checks))
	failures := make([]error, 0, len(checks))
	for result := range results {
		status := "operational"
		if result.err != nil {
			status = "unavailable"
			failures = append(failures, fmt.Errorf("%s: %w", result.component, result.err))
		}
		statuses[result.component] = status
	}
	return statuses, errors.Join(failures...)
}

func (h *livePublicStatusChecks) platformStack(ctx context.Context) (*model.SetupSession, error) {
	if h.db == nil {
		return nil, errors.New("database unavailable")
	}

	var sessions []model.SetupSession
	if err := h.db.WithContext(ctx).
		Where("domain_type = ? AND mode = ?", model.DomainPlatform, model.ModeFullStack).
		Limit(2).Find(&sessions).Error; err != nil {
		return nil, fmt.Errorf("load platform stack: %w", err)
	}
	if len(sessions) != 1 {
		return nil, fmt.Errorf("platform stack count: %d", len(sessions))
	}
	stack := &sessions[0]
	if stack.Status != "running" {
		return nil, fmt.Errorf("platform stack state: %s", stack.Status)
	}
	return stack, nil
}

// platformInternalTargets maps each component to the in-cluster health URL of
// the platform stack's Service in the given namespace. Every part is fixed or
// derived from our own row IDs, so no caller-supplied text reaches the URL.
func platformInternalTargets(namespace string, sessionID uint) map[string]string {
	targets := make(map[string]string, len(platformInternalHealth))
	for component, svc := range platformInternalHealth {
		targets[component] = fmt.Sprintf("http://%s.%s.svc:%d%s", svc.name(sessionID), namespace, svc.port, svc.path)
	}
	return targets
}

// probeWithRetry probes a public target, retrying one transport failure.
// When the probe still fails it also probes the component's in-cluster
// Service and logs both results, so operators can tell an edge or ingress
// problem from a service that is down. The public result is unaffected.
func (h *livePublicStatusChecks) probeWithRetry(ctx context.Context, component, target, internalTarget string) error {
	var err error
	attempts := 0
	for attempts < statusProbeAttempts {
		if attempts > 0 {
			timer := time.NewTimer(durationOr(h.retryDelay, statusProbeRetryDelay))
			select {
			case <-ctx.Done():
				timer.Stop()
				return h.probeFailed(ctx, component, attempts, err, internalTarget)
			case <-timer.C:
			}
		}
		attempts++
		attemptCtx, cancel := context.WithTimeout(ctx, durationOr(h.attemptTimeout, statusProbeTimeout))
		err = h.probe(attemptCtx, target)
		cancel()
		if err == nil {
			if attempts > 1 {
				log.Printf("public status platform %s: recovered on attempt %d", component, attempts)
			}
			return nil
		}
		var statusErr *statusHTTPError
		if errors.As(err, &statusErr) {
			break
		}
	}
	return h.probeFailed(ctx, component, attempts, err, internalTarget)
}

func (h *livePublicStatusChecks) probeFailed(ctx context.Context, component string, attempts int, err error, internalTarget string) error {
	internal := "not checked"
	if internalTarget != "" && ctx.Err() == nil {
		diagCtx, cancel := context.WithTimeout(ctx, durationOr(h.diagnosticTimeout, statusDiagnosticTimeout))
		start := time.Now()
		if internalErr := probeHTTP(diagCtx, h.internalHTTP, internalTarget); internalErr != nil {
			internal = "failed: " + internalErr.Error()
		} else {
			internal = fmt.Sprintf("ok in %dms", time.Since(start).Milliseconds())
		}
		cancel()
	}
	log.Printf("public status platform %s: public probe failed after %d attempt(s): %v; in-cluster %s", component, attempts, err, internal)
	return err
}

// statusHTTPError is a probe that got an HTTP response with a non-2xx status.
type statusHTTPError struct{ code int }

func (e *statusHTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.code) }

func (h *livePublicStatusChecks) probe(ctx context.Context, target string) error {
	return probeHTTP(ctx, h.http, target)
}

func probeHTTP(ctx context.Context, client *http.Client, target string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "vtafarm-api-status/1")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &statusHTTPError{code: resp.StatusCode}
	}
	return nil
}

func validateStatusProbeURL(rawURL, clusterDomain string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse URL: %w", err)
	}
	domain := strings.ToLower(strings.TrimSuffix(clusterDomain, "."))
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if parsed.Scheme != "https" || parsed.User != nil || host == "" {
		return errors.New("target must be an HTTPS URL without credentials")
	}
	if domain == "" || (host != domain && !strings.HasSuffix(host, "."+domain)) {
		return errors.New("target is outside the configured cluster domain")
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return errors.New("target uses a non-HTTPS port")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("target must not contain a query or fragment")
	}
	return nil
}
