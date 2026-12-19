package handler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/ic3software/vtafarm-api/internal/capacity"
	"github.com/ic3software/vtafarm-api/internal/cloudflare"
	"github.com/ic3software/vtafarm-api/internal/connection"
	"github.com/ic3software/vtafarm-api/internal/didhosting"
	"github.com/ic3software/vtafarm-api/internal/ghcr"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/logquery"
	"github.com/ic3software/vtafarm-api/internal/middleware"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/privatevta"
	"github.com/ic3software/vtafarm-api/internal/setup"
)

type SetupHandler struct {
	db            *gorm.DB
	cf            *cloudflare.Client
	appEnv        string
	ingressIP     string
	clusterDomain string
	// The default mediator DID and DID-hosting URLs come from the platform
	// stack. Custom VTA-only sessions choose their own DIDs. The factory still
	// authenticates with vtafarm-api's own client keypair.
	didHosting   *didhosting.Factory // nil when no keypair configured
	k8s          *k8s.Client
	logquery     *logquery.Client
	resources    deploymentResourceObserver
	orch         *setup.Orchestrator
	ghcr         *ghcr.Client // nil when not configured
	capacity     *CapacityService
	mobileWorker *additionalMobileWorker

	publicRESTChange  func(context.Context, model.SetupSession, bool) (map[string]any, error)
	publicRESTContext context.Context

	// full_stack mode
	mediatorGhcr      *ghcr.Client // nil when not configured
	didsGhcr          *ghcr.Client // nil when not configured
	vtcGhcr           *ghcr.Client // nil when not configured
	trustRegistryGhcr *ghcr.Client

	alertmanagerWebhookToken string
}

func NewSetupHandler(
	db *gorm.DB,
	cf *cloudflare.Client,
	appEnv, ingressIP, clusterDomain string,
	dhFactory *didhosting.Factory,
	k8sClient *k8s.Client,
	logqueryClient *logquery.Client,
	orch *setup.Orchestrator,
	ghcrClient *ghcr.Client,
	mediatorGhcrClient *ghcr.Client,
	didsGhcrClient *ghcr.Client,
	vtcGhcrClient *ghcr.Client,
) *SetupHandler {
	return &SetupHandler{
		db:            db,
		cf:            cf,
		appEnv:        appEnv,
		ingressIP:     ingressIP,
		clusterDomain: clusterDomain,
		didHosting:    dhFactory,
		k8s:           k8sClient,
		logquery:      logqueryClient,
		resources:     k8sClient,
		orch:          orch,
		ghcr:          ghcrClient,
		capacity:      NewCapacityService(db, k8sClient),
		mobileWorker:  &additionalMobileWorker{work: make(map[string]struct{})},

		mediatorGhcr: mediatorGhcrClient,
		didsGhcr:     didsGhcrClient,
		vtcGhcr:      vtcGhcrClient,
	}
}

func cloudflareSetupError(err error, operation string) (int, error) {
	if errors.Is(err, cloudflare.ErrAccessDenied) {
		return http.StatusFailedDependency, errors.New("Cloudflare denied DNS access. Please contact your administrator to check the API token permissions and allowed IP addresses.")
	}
	return http.StatusBadGateway, fmt.Errorf("%s: %w", operation, err)
}

func (h *SetupHandler) cfRequired(c *gin.Context) bool {
	if h.cf == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Cloudflare DNS is not configured. Please contact your administrator to check the DNS settings."})
		return false
	}
	return true
}

// POST /api/v1/setup/validate
func (h *SetupHandler) Validate(c *gin.Context) {
	switch c.DefaultQuery("mode", model.ModeFullStack) {
	case model.ModeVtaOnly:
		c.JSON(http.StatusOK, gin.H{"cloudflare": "not_required"})
		return
	case model.ModeFullStack:
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "mode must be vta_only or full_stack"})
		return
	}
	if !h.cfRequired(c) {
		return
	}

	if err := h.cf.VerifyZone(c.Request.Context()); err != nil {
		status, err := cloudflareSetupError(err, "cloudflare connectivity failed")
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}

	if h.ingressIP == "" {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "cluster not configured: CLUSTER_INGRESS_IP not set"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"cloudflare": "ok"})
}

// ghcrClientFor returns the registry client for a component, or ok=false for
// an unknown component name. The client is nil when that source is not
// configured.
func (h *SetupHandler) ghcrClientFor(component string) (client *ghcr.Client, ok bool) {
	switch component {
	case "vta":
		return h.ghcr, true
	case "mediator":
		return h.mediatorGhcr, true
	case "dids":
		return h.didsGhcr, true
	case "vtc":
		return h.vtcGhcr, true
	case "trust-registry":
		return h.trustRegistryGhcr, true
	default:
		return nil, false
	}
}

const unknownComponentMessage = " (expected vta, mediator, dids, vtc, or trust-registry)"

// GET /api/v1/setup/images?component=vta|mediator|dids|vtc
// component defaults to "vta" (vta_only's existing behavior, unchanged).
// mediator/dids are full_stack-only and vtc is full_stack-only —
// same GHCR-package-tags pattern as vta. The response rows are ghcr.ImageTag
// as-is: tag, image, the latest/nightly/main flags and the creation time,
// plus the default flag on the configured row (see image_defaults.go).
func (h *SetupHandler) Images(c *gin.Context) {
	component := c.DefaultQuery("component", "vta")
	client, ok := h.ghcrClientFor(component)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown component " + component + unknownComponentMessage})
		return
	}

	if client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "image source not configured for " + component})
		return
	}

	tags, err := client.ListTags(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to fetch images: " + err.Error()})
		return
	}

	// The pin is a convenience for the create form, not a gate: a lookup
	// failure logs and still returns the list without a default flag.
	if h.db != nil {
		pinned, err := loadImageDefault(c.Request.Context(), h.db, component)
		if err != nil {
			log.Printf("[setup] warn: could not load image default for %s: %v", component, err)
		} else {
			markImageDefault(tags, pinned)
		}
	}

	c.JSON(http.StatusOK, tags)
}

type createSetupRequest struct {
	Mode string `json:"mode"      binding:"required,oneof=vta_only full_stack"`
	// Required on a managed session, globally unique, DNS-safe
	// (setup.ValidateName). Used in the DID path and full_stack hostnames. Absent on a
	// custom domain, whose labels are fixed.
	VtaName string `json:"vta_name"`
	// DomainID attaches the session to one of the caller's verified domains.
	// Omitted → managed, today's behaviour.
	DomainID *uint `json:"domain_id"`
	// Label replaces vta_name/vtc_name on a fixed-label domain, where neither
	// reaches a hostname and their only surviving job is the did:webvh path.
	// Duplicates across users are fine there.
	Label    string `json:"label"`
	VtaImage string `json:"vta_image" binding:"required"`
	// Optional — if set, Phase 2 (import-did + Deployment) starts automatically after Phase 1.
	AdminDid string `json:"admin_did"`
	// Advanced — optional, defaults: portable=true, pre_rotation_count=1
	Portable         *bool `json:"portable"`
	PreRotationCount *int  `json:"pre_rotation_count"`
	// full_stack only — all three images are required for that mode. vtc_name
	// is globally unique and DNS-safe like vta_name (becomes the vtc-<name>
	// subdomain) and doubles as the VTA context id.
	MediatorImage        string `json:"mediator_image"`
	DidsImage            string `json:"dids_image"`
	VtcImage             string `json:"vtc_image"`
	VtcName              string `json:"vtc_name"`
	TrustRegistryEnabled bool   `json:"trust_registry_enabled"`
	TrustRegistryImage   string `json:"trust_registry_image"`
	// VTA-only Customize / Connect to. Omit both to use the platform stack.
	DIDHostingDid string `json:"did_hosting_did"`
	MediatorDid   string `json:"mediator_did"`
}

// POST /api/v1/setup
func (h *SetupHandler) Create(c *gin.Context) {
	var req createSetupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Mode == model.ModeFullStack && !h.cfRequired(c) {
		return
	}
	if req.Mode == model.ModeFullStack && (h.ingressIP == "" || h.clusterDomain == "") {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "cluster not configured: CLUSTER_INGRESS_IP and CLUSTER_DOMAIN must be set"})
		return
	}

	if req.Mode != model.ModeFullStack && (req.TrustRegistryEnabled || req.TrustRegistryImage != "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Trust Registry requires a Full Stack"})
		return
	}
	if !req.TrustRegistryEnabled {
		req.TrustRegistryImage = ""
	}
	if req.TrustRegistryEnabled && (!h.orch.RegistryAvailable() || !h.validRegistryImage(c, req.TrustRegistryImage)) {
		if !c.Writer.Written() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Trust Registry is unavailable because Kubernetes or Vault is not configured"})
		}
		return
	}
	userID := c.MustGet(middleware.ContextUserID).(uint)

	var user model.User
	if err := h.db.First(&user, userID).Error; err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user not found"})
		return
	}
	if err := checkSessionAccess(h.db.WithContext(c.Request.Context()), user, req.Mode); err != nil {
		if !writeSessionAccessError(c, err) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check VTA access"})
		}
		return
	}

	// The domain is resolved first because it decides what the names mean: on
	// the managed zone vta_name/vtc_name *are* hostnames and must be globally
	// unique; on a custom domain the four labels are fixed, so the names reach
	// no hostname and collapse into one free-form label.
	domain := h.resolveCreateDomain(c, req, userID)
	if c.IsAborted() {
		return
	}

	if domain == nil {
		if req.Label != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "label applies only to a custom domain — a managed session is named by vta_name"})
			return
		}
		if req.VtaName == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "vta_name is required"})
			return
		}
		if err := setup.ValidateName(req.VtaName); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid vta_name: " + err.Error()})
			return
		}
		var nameTaken int64
		h.db.Model(&model.SetupSession{}).
			Where("vta_name = ? AND domain_type = ?", req.VtaName, model.DomainManaged).
			Count(&nameTaken)
		if nameTaken > 0 {
			c.JSON(http.StatusConflict, gin.H{"error": "vta_name already in use"})
			return
		}
	} else {
		if req.VtaName != "" || req.VtcName != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "vta_name and vtc_name don't apply to a custom domain — its hostnames are fixed; send label instead"})
			return
		}
		if req.Label == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "label is required"})
			return
		}
		// Still DNS-safe: it lands in did:webvh paths and URLs even though no
		// hostname carries it.
		if err := setup.ValidateName(req.Label); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid label: " + err.Error()})
			return
		}
		// One session per domain, checked here for the message; the partial
		// unique index on domain_id is the real gate.
		var inUse int64
		h.db.Model(&model.SetupSession{}).Where("domain_id = ?", domain.ID).Count(&inUse)
		if inUse > 0 {
			c.JSON(http.StatusConflict, gin.H{"error": "this domain is already in use by another session"})
			return
		}
	}

	if req.Mode == model.ModeFullStack {
		if req.DIDHostingDid != "" || req.MediatorDid != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "DID connection fields apply only to VTA-only sessions"})
			return
		}
		if !h.capacityAllows(c, capacity.FullStack) {
			return
		}
		h.createFullStack(c, req, domain)
		return
	}

	// Resolve the target again at creation time: the inspection response can
	// become stale, and the session must snapshot the values actually checked.
	//
	var target connectionTarget
	if req.DIDHostingDid != "" || req.MediatorDid != "" {
		var status int
		var err error
		target, status, err = h.resolveCustomConnection(c.Request.Context(), req.DIDHostingDid, req.MediatorDid)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
	} else {
		infra, _, reason, detail := h.resolvePlatformInfra()
		if reason != "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": detail, "reason": reason})
			return
		}
		target = connectionTarget{infra: infra, source: model.ConnectionPlatform}
	}

	if !h.capacityAllows(c, capacity.VtaOnly) {
		return
	}

	session, status, err := h.createManagedVtaOnlySession(
		c.Request.Context(), userID, req, target, nil,
	)
	if err != nil {
		if !writeSessionAccessError(c, err) {
			c.JSON(status, gin.H{"error": err.Error()})
		}
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"id":        session.VtaName,
		"status":    session.Status,
		"vta_image": req.VtaImage,
	})
}

// createManagedVtaOnlySession is the shared write path for an ordinary
// VTA-only create and an admin load-test member. Validation, provider lookup
// and capacity decisions stay with the caller.
func (h *SetupHandler) createManagedVtaOnlySession(
	ctx context.Context,
	userID uint,
	req createSetupRequest,
	target connectionTarget,
	loadTestRunID *uint,
) (*model.SetupSession, int, error) {
	portable := true
	if req.Portable != nil {
		portable = *req.Portable
	}
	preRotationCount := 1
	if req.PreRotationCount != nil {
		preRotationCount = *req.PreRotationCount
	}

	// One path component, not two: the globally unique VTA name is also the
	// stable path served by the selected DID host.
	vtaDidURL := target.infra.ServerURL + "/" + setup.VtaDidPath(req.VtaName)
	session := &model.SetupSession{
		UserID:               userID,
		Mode:                 model.ModeVtaOnly,
		Status:               model.StatusSetupPending,
		DomainType:           model.DomainManaged,
		VtaName:              req.VtaName,
		MediatorDid:          target.infra.MediatorDid,
		VtaDidUrl:            vtaDidURL,
		DidHostingServerURL:  target.infra.ServerURL,
		DidHostingControlURL: target.infra.ControlURL,
		DIDHostingDid:        target.infra.DaemonDid,
		ConnectionSource:     target.source,
		ProviderSessionID:    target.providerID,
		LoadTestRunID:        loadTestRunID,
		VtaImage:             req.VtaImage,
		AdminDid:             req.AdminDid,
		Portable:             portable,
		PreRotationCount:     preRotationCount,
	}
	var createErr error
	if loadTestRunID != nil {
		// Admin load tests use a non-login system owner, outside user quotas.
		createErr = h.db.WithContext(ctx).Create(session).Error
	} else {
		createErr = h.persistUserSession(ctx, session)
	}
	if createErr != nil {
		if errors.Is(createErr, errVTALimitReached) || errors.Is(createErr, errFullstackAccessRequired) {
			return nil, http.StatusForbidden, createErr
		}
		if isUniqueViolation(createErr, "setup_sessions_vta_name_unique") ||
			isUniqueViolation(createErr, "setup_sessions_did_path_unique") {
			return nil, http.StatusConflict, errors.New("vta_name already in use")
		}
		return nil, http.StatusInternalServerError, errors.New("failed to persist session")
	}

	if h.orch != nil {
		h.orch.Start(session.ID)
	}
	return session, http.StatusCreated, nil
}

// resolveCreateDomain turns POST /setup's optional domain_id into the domain
// row the session will run under, or nil for a managed session. It aborts the
// request with the response itself on any problem — callers check
// c.IsAborted().
//
// vta_only is deliberately excluded: its mediator and DID host can be outside
// the farm, so a custom domain here would cover only part of its footprint.
func (h *SetupHandler) resolveCreateDomain(c *gin.Context, req createSetupRequest, userID uint) *model.Domain {
	if req.DomainID == nil {
		return nil
	}
	if req.Mode != model.ModeFullStack {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "a custom domain requires full_stack"})
		return nil
	}

	var d model.Domain
	// Scoped to the caller AND to kind=custom: the platform domain is reachable
	// only through POST /admin/platform-stack, and no user-facing route may
	// ever produce a session on our own zone.
	err := h.db.Where("id = ? AND user_id = ? AND kind = ?", *req.DomainID, userID, model.DomainKindCustom).First(&d).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "domain not found"})
		return nil
	}
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to read domain"})
		return nil
	}
	if !d.Verified() {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "verify this domain before creating a session"})
		return nil
	}
	return &d
}

// Reasons a mode can't be created right now, beyond cluster capacity. Returned
// by GET /setup/availability so the create screen can say *why* rather than a
// bare "Unavailable", and echoed by POST /setup when it refuses.
const (
	reasonAtCapacity         = "at_capacity"
	reasonPlatformMissing    = "platform_stack_missing"
	reasonPlatformNotReady   = "platform_stack_not_ready"
	reasonSharedUnconfigured = "shared_infra_unconfigured"
	// reasonProviderUnknown means the lookup itself failed — a database error,
	// not a statement about the stack. The two callers must treat it
	// differently, which is why it is a reason rather than a bare error: see
	// resolvePlatformInfra.
	reasonProviderUnknown = "provider_lookup_failed"
)

// sharedInfra is what a vta_only session is wired to. The default comes from
// the platform stack; custom connections resolve their own DIDs.
//
// For the default path, these used to be environment values pasted from the
// platform stack. Reading its row prevents a rebuilt stack from leaving new
// sessions pointed at stale infrastructure.
//
// Farm-managed daemons answer both roles on one host. External hosting leaves
// ControlURL empty because the farm has no authority to manage that host.
type sharedInfra struct {
	MediatorDid string
	ServerURL   string
	ControlURL  string
	// DaemonDid is the DID the daemon at ControlURL reports as its own, taken
	// from the provider's row rather than from the daemon itself. Snapshotted
	// onto the consumer so didhosting.Factory.For can refuse a host answering
	// with somebody else's DID — the token it would receive is signed with the
	// farm's admin key and replayable wherever that DID is enrolled.
	//
	// Not part of the readiness gate below. A provider that never recorded one
	// yields "", which means "no expectation on record" and behaves exactly as
	// this did before the field existed — deliberately, so a platform stack
	// built before the column was populated does not suddenly refuse to serve.
	DaemonDid string
}

// resolvePlatformInfra finds the platform stack a VTA-only session uses.
func (h *SetupHandler) resolvePlatformInfra() (v sharedInfra, provider *model.SetupSession, reason, detail string) {
	const missing = "The default VTA-only connection needs the platform stack. " +
		"An admin has to create it, or you can choose a custom DID connection."
	const unknown = "Couldn't check the platform stack just now. Please try again."

	domain, err := h.platformDomain()
	if err != nil {
		return v, nil, reasonProviderUnknown, unknown
	}
	if domain == nil {
		return v, nil, reasonPlatformMissing, missing
	}

	var session model.SetupSession
	err = h.db.Where("domain_id = ?", domain.ID).First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// The domains row outlives its session: the name is still ours, but
		// nothing is running on it.
		return v, nil, reasonPlatformMissing, missing
	}
	if err != nil {
		return v, nil, reasonProviderUnknown, unknown
	}

	v, reason, detail = providerInfra(&session)
	if reason != "" {
		return sharedInfra{}, nil, reason, detail
	}
	return v, &session, "", ""
}

// providerInfra turns a candidate provider row into what a vta_only session
// wires itself to, or the reason it cannot be used.
//
// Split out from the lookup above so its readiness checks can be tested directly.
func providerInfra(s *model.SetupSession) (v sharedInfra, reason, detail string) {
	if s.Status != "running" {
		return v, reasonPlatformNotReady,
			"The platform stack used by the default VTA-only connection is still being set up. " +
				"Try again once it's running."
	}

	// Running, yet its mediator DID is missing. This used to mean "an admin
	// hasn't copied the values into the environment yet" and was the normal
	// state for a while after provisioning; reading the row instead makes it a
	// narrow, transient one — a stack marked running whose 1b output never
	// landed. Kept rather than dropped because a session created here would
	// still carry an empty mediator DID and never deliver a message.
	//
	// The hostname is tested through its two components rather than through
	// DidsURL(). That builder always prefixes "https://", so its result is never
	// empty and a row with no dids hostname used to pass this check and yield
	// "https://." — a URL that resolves to nothing, is snapshotted onto the
	// session forever, and fails much later.
	//
	// DaemonDid is deliberately not tested — see sharedInfra.
	if s.MediatorDid == "" || s.DidsSubdomain == "" || s.Domain == "" {
		return sharedInfra{}, reasonSharedUnconfigured,
			"The platform stack is running but hasn't published its mediator DID yet. " +
				"Try again shortly; if it persists, an admin should check the stack."
	}

	return sharedInfra{
		MediatorDid: s.MediatorDid,
		// The stack's own daemon. Both roles on one host — see sharedInfra.
		ServerURL:  s.DidsURL(),
		ControlURL: s.DidsURL(),
		DaemonDid:  s.DIDHostingDid,
	}, "", ""
}

// capacityAllows gates a create on remaining cluster capacity for mode. It
// fails open: if capacity can't be measured (no k8s client / stats read failed)
// it returns true rather than blocking. Only a measured "zero fit" writes 503
// and returns false.
func (h *SetupHandler) capacityAllows(c *gin.Context, mode capacity.Mode) bool {
	if h.capacity == nil {
		return true
	}
	fits, determinable := h.capacity.ModeFits(c.Request.Context(), mode)
	if !determinable {
		return true
	}
	if !fits {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "the cluster is at capacity — no resources are available to create a new agent right now. Please try again later or contact an admin."})
		return false
	}
	return true
}

// GET /api/v1/setup/availability — how many more sessions of each creatable
// mode still fit, so the create screen can show "Unavailable" and disable the
// button before the user submits. Fails open: when capacity can't be measured
// it reports every mode available with determinable=false, so a transient
// metrics/Longhorn outage never wrongly blocks the UI.
func (h *SetupHandler) Availability(c *gin.Context) {
	type modeAvail struct {
		Count int `json:"count"`
		// VTA-only availability includes the platform stack prerequisite.
		Available bool `json:"available"`
		// Why it's unavailable, and a sentence to show the user. Absent when
		// the mode is creatable.
		Reason string `json:"reason,omitempty"`
		Detail string `json:"detail,omitempty"`
		// Custom connections only need cluster capacity, not the platform stack.
		CustomTargetAllowed *bool `json:"custom_target_allowed,omitempty"`
	}

	// Fail open on capacity, as before: a transient metrics/Longhorn outage
	// must never wrongly block creation.
	vtaOnly := modeAvail{Available: true}
	fullStack := modeAvail{Available: true}

	est, meta, determinable := h.capacity.Estimates(c.Request.Context())
	if determinable {
		vtaOnly.Count = est[capacity.VtaOnly.Name].Count
		vtaOnly.Available = vtaOnly.Count >= 1
		fullStack.Count = est[capacity.FullStack.Name].Count
		fullStack.Available = fullStack.Count >= 1
	}

	atCapacity := "The cluster is at capacity and can't provision a new agent right now. " +
		"Please try again later or contact an admin."
	if !vtaOnly.Available {
		vtaOnly.Reason, vtaOnly.Detail = reasonAtCapacity, atCapacity
	}
	if !fullStack.Available {
		fullStack.Reason, fullStack.Detail = reasonAtCapacity, atCapacity
	}
	customTargetAllowed := vtaOnly.Available
	vtaOnly.CustomTargetAllowed = &customTargetAllowed

	// The default VTA-only path requires the platform mediator and DID host.
	// Custom connections use the capacity result above instead. Full Stack
	// runs its own and is never gated on the platform stack.
	//
	// reasonProviderUnknown is the exception, and the two callers of
	// resolvePlatformInfra part company here: a database read that failed says
	// nothing about the stack, so reporting it as unavailable would blank the
	// create screen on a blip. It fails open, like capacity above. POST /setup
	// refuses on the same reason, because there it is the difference between
	// waiting and provisioning an agent with no mediator DID at all.
	if _, _, reason, detail := h.resolvePlatformInfra(); reason != "" && reason != reasonProviderUnknown {
		vtaOnly.Available = false
		vtaOnly.Reason, vtaOnly.Detail = reason, detail
	}

	c.JSON(http.StatusOK, gin.H{
		"vta_only":          vtaOnly,
		"full_stack":        fullStack,
		"metrics_available": meta.MetricsAvailable,
		"storage_available": meta.StorageAvailable,
		"determinable":      determinable,
	})
}

// GET /api/v1/setup/domain-info — the environment's hostname facts, so the
// portal can render accurate hints instead of hardcoding the production shape
// (`vta-<name>.firstperson.dev`), which is wrong in development and will be
// wrong again for custom and platform domains.
//
//	managed_domain  the zone managed sessions live under (CLUSTER_DOMAIN)
//	env_prefix      "dev-" locally, "" in production — prefixed onto every label
//	target_ip       the ingress IP a custom domain must ultimately resolve to
//	target_host     the hostname a custom domain CNAMEs at
//
// Also served under /admin/setup/domain-info for the admin panel, which holds
// a different cookie and needs the same facts to name the platform stack's
// hostnames before it exists.
func (h *SetupHandler) DomainInfo(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"managed_domain": h.clusterDomain,
		"env_prefix":     setup.EnvPrefix(h.appEnv),
		"target_ip":      h.ingressIP,
		"target_host":    setup.CNAMETarget(h.appEnv, h.clusterDomain),
	})
}

// GET /api/v1/setup
func (h *SetupHandler) List(c *gin.Context) {
	userID := c.MustGet(middleware.ContextUserID).(uint)

	var sessions []model.SetupSession
	if err := h.db.Where("user_id = ?", userID).Order("created_at DESC").Find(&sessions).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list sessions"})
		return
	}

	type item struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Mode   string `json:"mode"`
		// Where the hostnames come from — managed | custom | platform.
		// Orthogonal to mode; `domain` is the zone they sit under.
		DomainType  string `json:"domain_type"`
		Domain      string `json:"domain"`
		URL         string `json:"url,omitempty"`
		URLs        gin.H  `json:"urls,omitempty"` // full_stack only
		VtaName     string `json:"vta_name"`
		VtaImage    string `json:"vta_image,omitempty"`
		MediatorDid string `json:"mediator_did"`
		VtaDidUrl   string `json:"vta_did_url"`
		VtaDid      string `json:"vta_did,omitempty"`
		ErrorMsg    string `json:"error_msg,omitempty"`
		FailedStage string `json:"failed_stage,omitempty"`
		CreatedAt   any    `json:"created_at"`
		UpdatedAt   any    `json:"updated_at"`
		// vta_only: where its DID host came from, and whether that
		// stack still exists. On the list so an orphaned agent can be marked
		// without opening it — its badge still reads `running`, because it is,
		// so nothing else on the row would give it away.
		ConnectionSource string `json:"connection_source,omitempty"`
		ProviderGone     bool   `json:"provider_gone,omitempty"`
	}

	result := make([]item, len(sessions))
	for i, s := range sessions {
		it := item{
			ID:          s.VtaName,
			Status:      s.Status,
			Mode:        s.Mode,
			DomainType:  s.DomainType,
			Domain:      s.Domain,
			VtaName:     s.VtaName,
			VtaImage:    s.VtaImage,
			MediatorDid: s.MediatorDid,
			VtaDidUrl:   s.VtaDidUrl,
			VtaDid:      s.VtaDid,
			ErrorMsg:    s.ErrorMsg,
			FailedStage: s.FailureStage(),
			CreatedAt:   s.CreatedAt,
			UpdatedAt:   s.UpdatedAt,
		}
		if s.IsFullStack() {
			it.URLs = gin.H{
				"vta":      s.PublicURL(),
				"mediator": "https://" + s.MediatorFQDN(),
				"dids":     "https://" + s.DidsFQDN(),
				"vtc":      "https://" + s.VtcFQDN(),
			}
		} else {
			if s.PublicRESTState == "" {
				it.URL = s.PublicURL()
			}
			it.ConnectionSource = s.ConnectionSource
			it.ProviderGone = s.IsOrphaned()
		}
		result[i] = it
	}
	c.JSON(http.StatusOK, result)
}

// GET /api/v1/setup/:id
func (h *SetupHandler) Get(c *gin.Context) {
	if session := h.userSession(c); session != nil {
		c.JSON(http.StatusOK, h.sessionDetail(session))
	}
}

func (h *SetupHandler) sessionDetail(session *model.SetupSession) gin.H {
	if session.IsFullStack() {
		return h.fullStackDetail(session)
	}

	resp := gin.H{
		"id":              session.VtaName,
		"status":          session.Status,
		"mode":            session.Mode,
		"log_source":      h.logSource(),
		"domain_type":     session.DomainType,
		"domain":          session.Domain,
		"vta_image":       session.VtaImage,
		"vta_did":         session.VtaDid,
		"mediator_did":    session.MediatorDid,
		"did_hosting_did": session.DIDHostingDid,
		"created_at":      session.CreatedAt,
		"updated_at":      session.UpdatedAt,
	}
	if url := session.PublicURL(); url != "" && session.PublicRESTState == "" {
		resp["url"] = url
	}
	if session.ConnectionSource == model.ConnectionExternal {
		resp["did_log_url"] = session.VtaDidUrl + "/did.jsonl"
	}
	if session.ErrorMsg != "" {
		resp["error_msg"] = session.ErrorMsg
	}
	if failedStage := session.FailureStage(); failedStage != "" {
		resp["failed_stage"] = failedStage
	}
	if h.publicRESTEligible(session) {
		resp["public_rest"] = publicRESTDetails(session)
	}
	h.describeConnection(resp, session)
	return resp
}

// describeConnection adds which DID host a vta_only session uses.
//
// The first question when an agent misbehaves is whose infrastructure it is
// on, and until now the answer was a bare mediator DID. `provider` names the
// stack; its absence on an in_farm session is not missing data but the fact
// that the stack was deleted — see model.IsOrphaned.
func (h *SetupHandler) describeConnection(resp gin.H, s *model.SetupSession) {
	if s.IsFullStack() {
		return
	}
	resp["connection_source"] = s.ConnectionSource
	if s.ConnectionSource != model.ConnectionInFarm {
		return
	}
	if s.ProviderSessionID == nil {
		// The agent keeps running — nothing in a provider teardown touches the
		// consumer's namespace — but its DID no longer resolves and its
		// mediator is gone. Reported as a distinct fact rather than as a status,
		// because nothing about this session's own pipeline failed.
		resp["provider_gone"] = true
		return
	}
	var provider model.SetupSession
	if err := h.db.Select("vta_name").First(&provider, *s.ProviderSessionID).Error; err == nil {
		resp["provider"] = provider.VtaName
	}
}

// DELETE /api/v1/setup/:id
func (h *SetupHandler) Delete(c *gin.Context) {
	publicID := c.Param("id")
	userID := c.MustGet(middleware.ContextUserID).(uint)

	var session model.SetupSession
	if err := h.db.Where("vta_name = ? AND user_id = ?", publicID, userID).First(&session).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}

	h.teardownSession(c, &session)
}

// teardownSession destroys everything a session owns — orchestrator goroutine,
// DNS records, hosted DID + ACL, K8s resources, Vault seed, the row itself —
// and, when it was the user's last session, their namespace and Vault access
// too. It writes the response (204, or an error status) itself.
//
// Ownership is the caller's business: Delete scopes the lookup to the calling
// user, AdminDeleteSession accepts any session. Everything after that point is
// identical, so both funnel through here.
func (h *SetupHandler) teardownSession(c *gin.Context, session *model.SetupSession) {
	if h.placementMaintenanceActive(session.ID) {
		c.JSON(http.StatusConflict, gin.H{"error": "Workload placement is still running. Retry deletion after it finishes."})
		return
	}
	var poolMembership int64
	if h.db.Migrator().HasTable(&model.PoolSession{}) {
		if err := h.db.Model(&model.PoolSession{}).Where("session_id = ?", session.ID).Count(&poolMembership).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check pool membership"})
			return
		}
	}
	if poolMembership != 0 && session.AdminDid == "" {
		c.JSON(http.StatusConflict, gin.H{"error": "Use pool inventory cleanup for unclaimed VTAs. Confirmed claims are protected.", "reason": "pooled_session"})
		return
	}
	if err := h.prepareSessionTeardown(c.Request.Context(), session.ID); err != nil {
		if errors.Is(err, connection.ErrPublicRESTBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Unable to stop provisioning before deletion. Please retry."})
		return
	}
	release, err := h.acquireTeardownMaintenance(session.ID)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "A VTA maintenance operation is still running. Retry deletion after it finishes."})
		return
	}
	defer release()

	if session.IsFullStack() {
		h.deleteFullStack(c, session)
		return
	}
	// A REST change could have committed between the initial lookup and Stop.
	if err := h.db.First(session, session.ID).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "Could not reload session for deletion"})
		return
	}
	if status, err := h.teardownVtaOnlySession(c.Request.Context(), session); err != nil {
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.Status(http.StatusNoContent)
}

// prepareSessionTeardown establishes the durable half of the deletion
// protocol before any resource is removed. Orchestrator.Cancel also cancels
// local workers and waits for a Registry worker on another replica. Without an
// orchestrator (tests and deliberately reduced deployments), preserve the same
// state transition directly so teardown never relies on an in-memory owner.
func (h *SetupHandler) prepareSessionTeardown(ctx context.Context, sessionID uint) error {
	if h.orch != nil {
		return h.orch.Cancel(sessionID)
	}
	return connection.Stop(ctx, h.db, sessionID)
}

// teardownVtaOnlySession removes one VTA-only session without writing an HTTP
// response. The user/admin delete handlers and load-test batch cleanup share it
// so all three remove the same DNS, DID-hosting, Kubernetes and Vault state.
func (h *SetupHandler) teardownVtaOnlySession(ctx context.Context, session *model.SetupSession) (int, error) {
	var poolMembership model.PoolSession
	isPoolSession := false
	if h.db.Migrator().HasTable(&model.PoolSession{}) {
		result := h.db.Where("session_id = ?", session.ID).First(&poolMembership)
		if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return http.StatusInternalServerError, errors.New("failed to check pool membership")
		}
		isPoolSession = result.Error == nil
	}

	// DNS may have been created before a failed worker could save the ID.
	if session.PublicRESTState != "" && session.CFRecordID == "" {
		if h.cf == nil || h.clusterDomain == "" || h.ingressIP == "" {
			return http.StatusServiceUnavailable, errors.New("DNS is required to check for a partially created public endpoint")
		}
		label, _, _, _ := setup.FullStackHosts(h.appEnv, session.VtaName, "")
		id, err := privatevta.SessionDNS(h.cf, *session).FindARecord(ctx, label+"."+h.clusterDomain, h.ingressIP)
		if err != nil && !errors.Is(err, cloudflare.ErrRecordOwner) {
			return http.StatusBadGateway, errors.New("could not verify public DNS ownership")
		}
		session.CFRecordID = id
	}
	if session.CFRecordID != "" {
		if h.cf == nil {
			return http.StatusServiceUnavailable, errors.New("Cloudflare is required to remove this session's existing DNS record")
		}
		if err := h.cf.DeleteRecord(ctx, session.CFRecordID); err != nil {
			return http.StatusBadGateway, fmt.Errorf("failed to delete DNS record: %w", err)
		}
	}

	// Through the control URL this session was provisioned against, not the
	// current one: a platform stack rebuilt since then is a different daemon,
	// and deleting from it would leave this session's DID log behind on the old
	// one while removing somebody else's.
	if session.ConnectionSource != model.ConnectionExternal && h.didHosting != nil && (session.VtaDidUrl != "" || session.VtaDid != "") {
		dh, err := h.didHosting.For(session.DidHostingControlURL, session.DIDHostingDid)
		if err != nil {
			log.Printf("[setup] warn: no DID hosting client for session %d (%q): %v",
				session.ID, session.DidHostingControlURL, err)
		} else {
			if session.VtaDidUrl != "" {
				path := session.VtaDidUrl
				if u, err := url.Parse(path); err == nil {
					path = strings.TrimPrefix(u.Path, "/")
				}
				if err := dh.DeleteDid(ctx, path); err != nil {
					log.Printf("[setup] warn: failed to delete DID from hosting for session %d: %v", session.ID, err)
				}
			}
			if session.VtaDid != "" {
				if err := dh.DeleteAcl(ctx, session.VtaDid); err != nil {
					log.Printf("[setup] warn: failed to delete ACL entry for session %d: %v", session.ID, err)
				}
			}
		}
	}

	if h.k8s != nil {
		ns := h.k8s.UserNamespace(fmt.Sprintf("%d", session.UserID))
		h.k8s.DeleteSetupResources(ctx, ns, session.ID)
		h.k8s.DeleteVtaResources(ctx, ns, session.ID)
	}

	// Delete this session's VTA secrets from Vault (best-effort).
	if h.orch != nil {
		h.orch.TeardownVaultSecrets(ctx, session.UserID, session.ID)
	}

	if err := h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if isPoolSession {
			if err := tx.Delete(&model.PoolSession{}, "session_id = ?", session.ID).Error; err != nil {
				return err
			}
		}
		if err := tx.Delete(session).Error; err != nil {
			return err
		}
		if !isPoolSession {
			return nil
		}
		var remainingSessions int64
		if err := tx.Model(&model.SetupSession{}).Where("user_id = ?", session.UserID).Count(&remainingSessions).Error; err != nil {
			return err
		}
		if remainingSessions == 0 {
			var user model.User
			if err := tx.First(&user, session.UserID).Error; err != nil {
				return err
			}
			var passkeys int64
			if err := tx.Model(&model.UserPasskey{}).Where("user_id = ?", user.ID).Count(&passkeys).Error; err != nil {
				return err
			}
			if user.Email == nil && passkeys == 0 && !user.FullstackAccess {
				if err := tx.Delete(&user).Error; err != nil {
					return err
				}
			}
		}
		var remainingMembers int64
		if err := tx.Model(&model.PoolSession{}).Where("batch_id = ?", poolMembership.BatchID).Count(&remainingMembers).Error; err != nil {
			return err
		}
		if remainingMembers == 0 {
			if err := tx.Where("id = ? AND cleanup_requested_at IS NOT NULL", poolMembership.BatchID).
				Delete(&model.PoolBatch{}).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return http.StatusInternalServerError, errors.New("failed to delete session")
	}

	if h.k8s != nil {
		var remaining int64
		h.db.Model(&model.SetupSession{}).Where("user_id = ?", session.UserID).Count(&remaining)
		if remaining == 0 {
			_ = h.k8s.DeleteNamespace(ctx, fmt.Sprintf("%d", session.UserID))
			// Last session for this user → remove their Vault policy + k8s role.
			if h.orch != nil {
				h.orch.TeardownVaultUserAccess(ctx, session.UserID)
			}
		}
	}
	return http.StatusNoContent, nil
}

// cleanupPoolSession finalizes a session that QueueCleanup already protected
// and moved to deleting. It is called by the durable pool runner and can be
// retried after a process restart.
func (h *SetupHandler) cleanupPoolSession(ctx context.Context, sessionID uint) error {
	var session model.SetupSession
	if err := h.db.WithContext(ctx).First(&session, sessionID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	var membership int64
	if err := h.db.WithContext(ctx).Model(&model.PoolSession{}).
		Where("session_id = ?", sessionID).Count(&membership).Error; err != nil {
		return err
	}
	if membership == 0 {
		return nil
	}
	if session.Status != "deleting" || session.AdminDid != "" {
		return errors.New("pool session is no longer eligible for cleanup")
	}
	var confirmed int64
	if err := h.db.WithContext(ctx).Model(&model.MobileConnection{}).
		Where("session_id = ? AND confirmed_at IS NOT NULL", sessionID).Count(&confirmed).Error; err != nil {
		return err
	}
	if confirmed != 0 {
		return errors.New("confirmed pool claim cannot be cleaned as unused inventory")
	}
	if err := h.prepareSessionTeardown(ctx, sessionID); err != nil {
		return err
	}
	release, err := h.acquireTeardownMaintenance(sessionID)
	if err != nil {
		return err
	}
	defer release()
	_, err = h.teardownVtaOnlySession(ctx, &session)
	return err
}

// GET /api/v1/setup/:id/logs
func (h *SetupHandler) Logs(c *gin.Context) {
	if session := h.userSession(c); session != nil {
		h.streamSessionLogs(c, session)
	}
}

func (h *SetupHandler) streamSessionLogs(c *gin.Context, session *model.SetupSession) {
	if h.k8s == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "k8s not configured"})
		return
	}

	if session.IsFullStack() {
		h.logsFullStack(c, session)
		return
	}

	if session.Status == model.StatusSetupPending || session.Status == "dns_provisioned" {
		c.JSON(http.StatusConflict, gin.H{"error": "setup not started yet"})
		return
	}

	ns := h.k8s.UserNamespace(fmt.Sprintf("%d", session.UserID))

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	sseError := func(err error) {
		fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", err.Error())
		c.Writer.Flush()
	}

	if source := c.Query("source"); source != "" {
		switch source {
		case "setup":
			sawMarker := false
			if err := h.k8s.StreamJobLogs(c.Request.Context(), ns, k8s.SetupJobName(session.ID), func(line string) {
				if line == "---DID_LOG_START---" {
					sawMarker = true
				}
				if !sawMarker {
					fmt.Fprintf(c.Writer, "data: %s\n\n", line)
					c.Writer.Flush()
				}
			}); err != nil && c.Request.Context().Err() == nil {
				sseError(err)
			}
		case "provision":
			if err := h.k8s.StreamJobLogs(c.Request.Context(), ns, k8s.ProvisionJobName(session.ID), func(line string) {
				fmt.Fprintf(c.Writer, "data: %s\n\n", line)
				c.Writer.Flush()
			}); err != nil && c.Request.Context().Err() == nil {
				sseError(err)
			}
		case "vta":
			if err := h.k8s.StreamVtaPodLogs(c.Request.Context(), ns, session.ID, true, func(line string) {
				fmt.Fprintf(c.Writer, "data: %s\n\n", line)
				c.Writer.Flush()
			}); err != nil && c.Request.Context().Err() == nil {
				sseError(err)
			}
		default:
			fmt.Fprintf(c.Writer, "event: error\ndata: unknown source %q\n\n", source)
			c.Writer.Flush()
		}
		fmt.Fprintf(c.Writer, "event: done\ndata: stream ended\n\n")
		c.Writer.Flush()
		return
	}

	switch session.Status {
	case "vta_setup_running":
		sawMarker := false
		if err := h.k8s.StreamJobLogs(c.Request.Context(), ns, k8s.SetupJobName(session.ID), func(line string) {
			if line == "---DID_LOG_START---" {
				sawMarker = true
			}
			if !sawMarker {
				fmt.Fprintf(c.Writer, "data: %s\n\n", line)
				c.Writer.Flush()
			}
		}); err != nil && c.Request.Context().Err() == nil {
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", err.Error())
			c.Writer.Flush()
		}
	case "provisioning":
		if err := h.k8s.StreamJobLogs(c.Request.Context(), ns, k8s.ProvisionJobName(session.ID), func(line string) {
			fmt.Fprintf(c.Writer, "data: %s\n\n", line)
			c.Writer.Flush()
		}); err != nil && c.Request.Context().Err() == nil {
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", err.Error())
			c.Writer.Flush()
		}
	case "vta_starting", "running", "complete":
		if err := h.k8s.StreamVtaPodLogs(c.Request.Context(), ns, session.ID, false, func(line string) {
			fmt.Fprintf(c.Writer, "data: %s\n\n", line)
			c.Writer.Flush()
		}); err != nil && c.Request.Context().Err() == nil {
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", err.Error())
			c.Writer.Flush()
		}
	case "vta_setup_complete", "awaiting_did_publication":
		logs, err := h.k8s.JobLogs(c.Request.Context(), ns, k8s.SetupJobName(session.ID))
		if err != nil {
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", err.Error())
		} else {
			for _, line := range splitLines(logs) {
				if line == "---DID_LOG_START---" {
					break
				}
				fmt.Fprintf(c.Writer, "data: %s\n\n", line)
			}
		}
		c.Writer.Flush()
	default: // failed — replay import job if it exists, else setup job
		jobName := k8s.ProvisionJobName(session.ID)
		logs, err := h.k8s.JobLogs(c.Request.Context(), ns, jobName)
		if err != nil {
			logs, err = h.k8s.JobLogs(c.Request.Context(), ns, k8s.SetupJobName(session.ID))
		}
		if err != nil {
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", err.Error())
		} else {
			for _, line := range splitLines(logs) {
				fmt.Fprintf(c.Writer, "data: %s\n\n", line)
			}
		}
		c.Writer.Flush()
	}

	fmt.Fprintf(c.Writer, "event: done\ndata: stream ended\n\n")
	c.Writer.Flush()
}

// POST /api/v1/setup/:id/admin
// userSession loads the session named by :id, scoped to the calling user, and
// adminSession loads it by vta_name alone.
//
// Every session action exists in both cookie families: the user-facing route
// owns the caller's session, and the admin twin reaches any of them. The twins
// are not a convenience — the platform stack is owned by a passkey-less system
// account, so a route that filters by user_id can never be called for it.
// Splitting the lookup from the action keeps one implementation of each action;
// a divergent second copy is how the two drift.
//
// Both write the 404 themselves and return nil when they do.
func (h *SetupHandler) userSession(c *gin.Context) *model.SetupSession {
	userID := c.MustGet(middleware.ContextUserID).(uint)
	return h.findSession(c, h.db.Where("vta_name = ? AND user_id = ?", c.Param("id"), userID))
}

func (h *SetupHandler) adminSession(c *gin.Context) *model.SetupSession {
	return h.findSession(c, h.db.Where("vta_name = ?", c.Param("id")))
}

func (h *SetupHandler) findSession(c *gin.Context, q *gorm.DB) *model.SetupSession {
	var session model.SetupSession
	if err := q.First(&session).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return nil
	}
	return &session
}

func (h *SetupHandler) ProvisionAdmin(c *gin.Context) {
	if s := h.userSession(c); s != nil {
		h.provisionAdmin(c, s)
	}
}

// AdminProvisionAdmin — POST /api/v1/admin/setup-sessions/:id/admin (admin only).
//
// An earlier attempt to dodge needing this — requiring admin_did at create time
// — was impossible to satisfy: `pnm setup` mints that DID locally from the VTA
// DID, which does not exist until the pipeline has already run and parked.
func (h *SetupHandler) AdminProvisionAdmin(c *gin.Context) {
	if s := h.adminSession(c); s != nil {
		h.provisionAdmin(c, s)
	}
}

// provisionAdmin resumes a session parked waiting for its PNM admin DID.
// Ownership is the caller's business — both routes above funnel through here so
// the state machine has one entry point.
func (h *SetupHandler) provisionAdmin(c *gin.Context, session *model.SetupSession) {
	if h.orch == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "k8s not configured"})
		return
	}

	var req struct {
		AdminDid string `json:"admin_did" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := connection.AcceptManual(c.Request.Context(), h.db, session.ID, req.AdminDid, false); err != nil {
		writeConnectionError(c, err)
		return
	}
	h.orch.KickProvision(session.ID)

	c.JSON(http.StatusAccepted, gin.H{"status": "provisioning"})
}

func splitLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}
