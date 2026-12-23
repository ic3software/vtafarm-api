// Package privatevta migrates Farm-managed VTA-only sessions in place.
package privatevta

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"github.com/ic3software/vtafarm-api/internal/cloudflare"
	"github.com/ic3software/vtafarm-api/internal/config"
	"github.com/ic3software/vtafarm-api/internal/database"
	"github.com/ic3software/vtafarm-api/internal/didhosting"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/setup"
	"github.com/ic3software/vtafarm-api/internal/webvh"
)

type options struct {
	id                              uint
	list, all, apply, rollback, dry bool
}

func parse(args []string) (options, error) {
	var o options
	f := flag.NewFlagSet("migrate-private-vta", flag.ContinueOnError)
	f.UintVar(&o.id, "session-id", 0, "numeric VTA-only session ID")
	f.BoolVar(&o.list, "list", false, "list public VTA-only sessions owned by users without Full Stack Access")
	f.BoolVar(&o.all, "all", false, "process eligible VTA-only sessions owned by users without Full Stack Access")
	f.BoolVar(&o.apply, "apply", false, "migrate in place (brief downtime)")
	f.BoolVar(&o.rollback, "rollback", false, "restore one migrated session")
	f.BoolVar(&o.dry, "dry-run", false, "preview without writes (default without --apply or --rollback)")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	var explicitID bool
	f.Visit(func(f *flag.Flag) {
		if f.Name == "session-id" {
			explicitID = true
		}
	})
	if (explicitID && o.id == 0) || f.NArg() != 0 || (o.list && (o.id != 0 || o.all || o.apply || o.rollback || o.dry)) ||
		(!o.list && (o.id > 0) == o.all) || (o.apply && (o.rollback || o.dry)) || (o.rollback && o.all) {
		return o, errors.New("use --list, --session-id N [--apply | --rollback] or --all [--apply]; --dry-run previews")
	}
	return o, nil
}

func batchSessions(db *gorm.DB) *gorm.DB {
	return db.Model(&model.SetupSession{}).
		Joins("JOIN users AS owner ON owner.id = setup_sessions.user_id").
		Where("owner.fullstack_access = FALSE").
		Where("setup_sessions.mode = ? AND setup_sessions.status = ? AND setup_sessions.subdomain <> ''", model.ModeVtaOnly, "running")
}

func Run(ctx context.Context, cfg *config.Config, args []string) error {
	o, err := parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	db, err := database.Connect(cfg)
	if err != nil {
		return errors.New("cannot connect to Farm database")
	}
	db = db.Session(&gorm.Session{Logger: db.Logger.LogMode(logger.Error)})
	ids := []uint{o.id}
	if o.list || o.all {
		var sessions []model.SetupSession
		if err = batchSessions(db.WithContext(ctx)).
			Select("setup_sessions.id", "connection_source", "domain_type", "provider_session_id", "load_test_run_id").
			Order("setup_sessions.id").Find(&sessions).Error; err != nil {
			return err
		}
		ids = nil
		for _, s := range sessions {
			if s.ConnectionSource == model.ConnectionExternal || s.IsOrphaned() || s.DomainType != model.DomainManaged || s.LoadTestRunID != nil {
				fmt.Printf("session %d: skipped (unsupported hosting or load test)\n", s.ID)
				continue
			}
			ids = append(ids, s.ID)
			if o.list {
				fmt.Printf("session %d: VTA-only with public hostname\n", s.ID)
			}
		}
		if o.list || len(ids) == 0 {
			return nil
		}
	}
	if cfg.Cloudflare.APIToken == "" || cfg.Cloudflare.ZoneID == "" || cfg.ClusterDomain == "" || net.ParseIP(cfg.ClusterIngressIP).To4() == nil {
		return errors.New("configure Cloudflare, CLUSTER_DOMAIN and CLUSTER_INGRESS_IP")
	}
	k, err := k8s.NewClient(cfg)
	if err != nil {
		return errors.New("cannot initialize Kubernetes client")
	}
	factory := didhosting.NewFactory(cfg.DidHosting.Did, cfg.DidHosting.PrivateKey)
	preview := o.dry || (!o.apply && !o.rollback)
	for _, id := range ids {
		var outcome string
		err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var s model.SetupSession
			query := tx.Session(&gorm.Session{})
			// A grant can change while earlier sessions migrate. Recheck it
			// here so FOR UPDATE also locks the owner during a batch apply.
			if o.all {
				query = batchSessions(query)
			}
			if !preview {
				query = query.Clauses(clause.Locking{Strength: "UPDATE", Options: "NOWAIT"})
			}
			if e := query.First(&s, id).Error; e != nil {
				if o.all && errors.Is(e, gorm.ErrRecordNotFound) {
					outcome = "Skipped (no longer eligible for batch migration)."
					return nil
				}
				return e
			}
			if s.Mode != model.ModeVtaOnly || s.Status != "running" {
				return errors.New("requires a running VTA-only session")
			}
			if s.PublicRESTBusy() {
				return errors.New("public REST change in progress")
			}
			if !o.rollback && s.Subdomain == "" && s.Domain == "" && s.CFRecordID == "" {
				outcome = "Already private. No migration needed."
				return nil
			}
			var busy int64
			if e := tx.Model(&model.UpgradeTask{}).Where("session_id = ? AND status IN ?", id, []string{model.UpgradeTaskPending, model.UpgradeTaskRunning, model.UpgradeTaskRollingBack}).Count(&busy).Error; e != nil {
				return e
			}
			if busy > 0 {
				return errors.New("an image upgrade is pending or active")
			}
			m := migration{
				s: s, k: k, ns: k.UserNamespace(strconv.FormatUint(uint64(s.UserID), 10)),
				resolver: webvh.NewResolver(10 * time.Second),
				dns:      cloudflare.New(cfg.Cloudflare.APIToken, cfg.Cloudflare.ZoneID),
				ip:       cfg.ClusterIngressIP,
			}
			if e := m.validate(cfg); e != nil {
				return e
			}
			host, e := factory.For(s.DidHostingControlURL, s.DIDHostingDid)
			if e != nil {
				return errors.New("check the Farm DID hosting configuration and credentials")
			}
			m.host = host
			sessionCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			defer cancel()
			updates, e := m.run(sessionCtx, !o.rollback, preview)
			if e != nil {
				return e
			}
			if preview {
				outcome = m.previewResult(o.rollback)
				return nil
			}
			result := tx.Model(&s).Updates(updates)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errors.New("session disappeared during migration")
			}
			outcome = "Migration complete."
			if o.rollback {
				outcome = "Rollback complete."
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("session %d: %w", id, err)
		}
		fmt.Printf("Session %d: %s\n", id, outcome)
	}
	return nil
}

type migration struct {
	s                                           model.SetupSession
	k                                           cluster
	dns                                         dnsClient
	resolver                                    history
	host                                        publisher
	selfService                                 bool
	expectedHead                                string
	previewWarning                              string
	ns, ip, domain, label, fqdn, path, original string
}

func (m *migration) previewResult(rollback bool) string {
	if m.previewWarning != "" {
		return "Dry run needs review. " + m.previewWarning + " No changes made."
	}
	if rollback {
		return "Dry run passed. Ready to roll back. No changes made."
	}
	return "Dry run passed. Ready to migrate. No changes made."
}

func (m *migration) url() string { return "https://" + m.fqdn }

func (m *migration) validate(cfg *config.Config) error {
	s := m.s
	if s.Mode != model.ModeVtaOnly || s.Status != "running" || s.DomainType != model.DomainManaged || s.DomainID != nil || s.LoadTestRunID != nil || s.IsOrphaned() ||
		(s.ConnectionSource != model.ConnectionPlatform && s.ConnectionSource != model.ConnectionInFarm) || s.MediatorDid == "" || s.DIDHostingDid == "" || s.VtaImage == "" || setup.ValidateName(s.VtaName) != nil {
		return errors.New("only running Farm-hosted managed VTA-only sessions are supported")
	}
	m.label, _, _, _ = setup.FullStackHosts(cfg.AppEnv, s.VtaName, "")
	m.domain = cfg.ClusterDomain
	m.fqdn = m.label + "." + m.domain
	if (s.Domain != "" || s.Subdomain != "" || s.CFRecordID != "") && (s.Domain != m.domain || s.Subdomain != m.label || s.CFRecordID == "") {
		return errors.New("legacy hostname or record does not match this environment")
	}
	m.path = setup.VtaDidPath(s.VtaName)
	u, err := url.Parse(s.DidHostingServerURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Hostname() == m.fqdn || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		s.DidHostingControlURL != s.DidHostingServerURL || s.VtaDidUrl != s.DidHostingServerURL+"/"+m.path || !strings.HasSuffix(s.VtaDid, ":"+u.Host+":"+m.path) {
		return errors.New("VTA DID and Farm hosting origin or path do not match")
	}
	return nil
}

func (m *migration) run(ctx context.Context, private, preview bool) (map[string]any, error) {
	d, err := m.workload(ctx)
	if err != nil {
		return nil, err
	}
	m.original = d.Annotations[checkpoint]
	fresh := m.original == ""
	if *d.Spec.Replicas == 0 && d.Annotations[maintenance] != "true" {
		return nil, errors.New("refusing an independently scaled-down VTA")
	}
	initialPrivate := fresh && m.selfService && m.s.FQDN() == ""
	loopback := d.Spec.Template.Spec.Containers[0].ReadinessProbe.Exec != nil
	if fresh && (*d.Spec.Replicas != 1 || loopback != initialPrivate || (!private && !initialPrivate)) {
		return nil, errors.New("missing migration checkpoint or unexpected legacy state")
	}
	if err = m.routes(ctx, false, fresh && !initialPrivate); err != nil {
		return nil, err
	}
	id, err := m.record(ctx)
	if err != nil {
		return nil, err
	}
	if initialPrivate && id != "" {
		return nil, errors.New("public hostname already in use")
	}
	// For native sessions SessionDNS checks the owner comment. Pin the
	// recovered ID before any route changes, including a failed enable's cleanup.
	if m.selfService && m.s.CFRecordID == "" && id != "" {
		m.s.CFRecordID = id
	}
	if fresh && !initialPrivate && id == "" {
		return nil, errors.New("managed Cloudflare record missing")
	}
	remote, err := m.published(ctx)
	if err != nil {
		return nil, err
	}
	if fresh {
		m.original = remote[len(remote)-1].Version
		if initialPrivate {
			m.original = "private:" + m.original
		}
	}
	_, changed, err := m.edit(remote, private)
	if err != nil {
		return nil, err
	}
	m.previewWarning = "No running pod to check configuration and CLI support."
	if *d.Spec.Replicas == 1 {
		pod, _, e := m.k.RunningPod(ctx, m.ns, m.selector())
		if e != nil && fresh {
			return nil, e
		}
		if e == nil {
			m.previewWarning = ""
			raw, e := m.readConfig(ctx, pod)
			if e != nil {
				return nil, e
			}
			if _, e = m.config(raw, private); e != nil {
				return nil, e
			}
			if fresh {
				before, e := m.config(raw, initialPrivate)
				if e != nil || !bytes.Equal(raw, before) {
					return nil, errors.New("listener does not match the assigned hostname")
				}
				if strings.HasPrefix(m.s.MediatorDid, "did:webvh:") {
					if _, e := m.resolver.ResolveLog(ctx, m.s.MediatorDid); e != nil {
						return nil, errors.New("mediator DID is not resolvable")
					}
				}
				logs, e := m.k.PodLogsSnapshot(ctx, m.ns, m.selector(), 2000)
				if e != nil || messagingState(logs) < 0 {
					return nil, errors.New("check current mediator connection before migrating")
				}
				if messagingState(logs) == 0 {
					m.previewWarning = "No recent mediator connection event. Verify wallet connectivity before applying."
					if !preview {
						fmt.Println(m.previewWarning)
					}
				}
			}
			const tools = `for tool in curl sha256sum mktemp cut sleep; do command -v "$tool" >/dev/null; done
vta did-mgmt dids edit --help >/dev/null
vta did-mgmt dids get-log --help >/dev/null`
			if _, e = m.exec(ctx, pod, []string{"sh", "-ec", tools}, nil); e != nil {
				return nil, errors.New("image lacks required VTA CLI or curl tools")
			}
		}
	}
	fmt.Printf("Session %d plan (brief downtime)\n", m.s.ID)
	switch {
	case !changed:
		fmt.Println("  The published DID document already matches the target.")
	case private:
		fmt.Println("  Remove VTARest from the DID document, sign and publish the update.")
	default:
		fmt.Println("  Restore VTARest in the DID document, sign and publish the update.")
	}
	if private {
		fmt.Println("  Bind REST to localhost and switch probes to exec.")
		fmt.Println("  Remove the Ingress, Service and public DNS record after verification.")
	} else {
		fmt.Println("  Restore public REST, HTTP probes, Service, Ingress and DNS.")
	}
	if preview {
		return nil, nil
	}
	fmt.Println("  stop VTA and open maintenance pod")
	if err = m.offline(ctx, d, private); err != nil {
		return nil, err
	}
	fmt.Println("  verify restarted VTA before changing routes")
	if err = m.verifyRunning(ctx, private); err != nil {
		return nil, err
	}
	remote, err = m.confirmHead(ctx)
	if err != nil {
		return nil, err
	}
	if _, changed, err = m.edit(remote, private); err != nil || changed {
		return nil, errors.New("published DID verification failed")
	}
	return m.finish(ctx, private)
}
