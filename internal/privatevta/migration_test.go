package privatevta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	app "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	network "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktest "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/ic3software/vtafarm-api/internal/config"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/testutil"
)

const originalDoc = `{"id":"did:webvh:scid:dids.example.org:alice-vta","service":[{"id":"#vta-rest","type":"VTARest","serviceEndpoint":"https://vta-alice.example.org"},{"id":"#didcomm","type":"DIDCommMessaging","serviceEndpoint":{"uri":"did:web:relay.example.org","accept":["didcomm/v2"]}},{"id":"#tsp","type":"TSPTransport","serviceEndpoint":"did:web:relay.example.org"}],"extra":9007199254740993}`

const legacy = `public_url = "https://vta-alice.example.org"
vta_did = "did:webvh:scid:dids.example.org:alice-vta"
[server]
host = "0.0.0.0"
port = 8100
[services]
rest = true
tsp = true
didcomm = true
[messaging]
mediator_did = "did:web:relay.example.org"
[log]
level = "info" # keep
`

func TestOptions(t *testing.T) {
	for _, args := range []string{"", "--apply", "--all --session-id 0 --apply", "--session-id 1 --all", "--apply --dry-run --session-id 1", "--all --rollback", "--list --apply", "--rollback --apply --session-id 2", "--session-id 1 extra"} {
		if _, err := parse(strings.Fields(args)); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	for _, args := range []string{"--session-id 1", "--list", "--all", "--session-id 3 --dry-run", "--all --apply", "--session-id 3 --rollback --dry-run"} {
		if _, err := parse(strings.Fields(args)); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestBatchSessionsExcludeFullStacksAndFullStackOwners(t *testing.T) {
	db := testutil.Postgres(t)
	ordinary := testutil.SetupSession(t, db, model.ModeVtaOnly)
	privileged := testutil.SetupSession(t, db, model.ModeVtaOnly)
	stack := testutil.SetupSession(t, db, model.ModeFullStack)
	private := testutil.SetupSession(t, db, model.ModeVtaOnly)
	for _, s := range []*model.SetupSession{&ordinary, &privileged, &stack, &private} {
		s.Status = "running"
		s.Subdomain = "vta-" + s.VtaName
		if s == &private {
			s.Subdomain, s.Domain = "", ""
		}
		if err := db.Save(s).Error; err != nil {
			t.Fatal(err)
		}
	}
	grant := func(id uint) {
		t.Helper()
		if err := db.Model(&model.User{}).Where("id = ?", id).Update("fullstack_access", true).Error; err != nil {
			t.Fatal(err)
		}
	}
	grant(privileged.UserID)
	var ids []uint
	if err := batchSessions(db).Pluck("setup_sessions.id", &ids).Error; err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != ordinary.ID {
		t.Fatalf("expected only ordinary VTA-only session %d, got %v", ordinary.ID, ids)
	}
	lookup := func() error {
		return batchSessions(db).Clauses(clause.Locking{Strength: "UPDATE", Options: "NOWAIT"}).
			First(&model.SetupSession{}, ordinary.ID).Error
	}
	if err := lookup(); err != nil {
		t.Fatal(err)
	}
	grant(ordinary.UserID)
	if err := lookup(); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected batch to skip newly granted owner, got %v", err)
	}
}

func TestScopeAndConfig(t *testing.T) {
	m, _ := fixture(t)
	for _, change := range []func(*model.SetupSession){
		func(s *model.SetupSession) { s.Mode = model.ModeFullStack },
		func(s *model.SetupSession) { s.ConnectionSource = model.ConnectionExternal },
		func(s *model.SetupSession) { s.Status = "deleting" },
		func(s *model.SetupSession) { s.Domain = "other.test" },
		func(s *model.SetupSession) { s.VtaDidUrl = "https://other.test/else" },
	} {
		copy := *m
		change(&copy.s)
		if copy.validate(&config.Config{ClusterDomain: "example.org"}) == nil {
			t.Error("accepted out-of-scope session")
		}
	}
	for _, raw := range []string{strings.Replace(legacy, "rest = true", "rest = false", 1), legacy + "\n[other]\nhost = \"0.0.0.0\"\n", strings.Replace(legacy, "scid", "other", 1)} {
		if _, err := m.config([]byte(raw), true); err == nil {
			t.Error("accepted unsafe config")
		}
	}
}

type rig struct {
	client                  *fake.Clientset
	service                 *core.Service
	ingress                 *network.Ingress
	raw, local, remote, id  string
	edits                   int
	failPublish, failHealth bool
}

func fixture(t *testing.T) (*migration, *rig) {
	t.Helper()
	log := `{"versionId":"1-a","state":` + originalDoc + "}\n"
	r := &rig{raw: legacy, local: log, remote: log, id: "original"}
	s := model.SetupSession{ID: 42, Mode: model.ModeVtaOnly, Status: "running", DomainType: model.DomainManaged, ConnectionSource: model.ConnectionPlatform,
		VtaName: "alice", VtaDid: "did:webvh:scid:dids.example.org:alice-vta", MediatorDid: "did:web:relay.example.org", DIDHostingDid: "did:webvh:host:dids.example.org",
		DidHostingServerURL: "https://dids.example.org", DidHostingControlURL: "https://dids.example.org", VtaDidUrl: "https://dids.example.org/alice-vta",
		Domain: "example.org", Subdomain: "vta-alice", VtaImage: "vta:test", CFRecordID: r.id}
	m := &migration{s: s, k: r, host: r, resolver: r, dns: r, ns: "test"}
	if err := m.validate(&config.Config{ClusterDomain: s.Domain}); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"app": "vta", "session-id": "42"}
	obj := meta.ObjectMeta{Name: m.name(), Namespace: m.ns, Labels: labels}
	probe := func(path string, period, n int32) *core.Probe {
		return &core.Probe{PeriodSeconds: period, FailureThreshold: n, TimeoutSeconds: 2, ProbeHandler: core.ProbeHandler{HTTPGet: &core.HTTPGetAction{Path: path, Port: intstr.FromInt(8100)}}}
	}
	c := core.Container{Name: "vta", Image: s.VtaImage, WorkingDir: "/work/vta", Ports: []core.ContainerPort{{ContainerPort: 8100}}, VolumeMounts: []core.VolumeMount{{Name: "data", MountPath: "/work/vta"}},
		StartupProbe: probe("/livez", 2, 60), ReadinessProbe: probe("/readyz", 2, 3), LivenessProbe: probe("/livez", 10, 3)}
	dep := &app.Deployment{ObjectMeta: obj}
	dep.UID = "deployment"
	dep.Spec.Replicas = ptr.To[int32](1)
	dep.Spec.Template.Labels = labels
	dep.Spec.Template.Spec = core.PodSpec{ServiceAccountName: k8s.VtaServiceAccount, Containers: []core.Container{c}, Volumes: []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: k8s.VtaPVCName(s.ID)}}}}}
	r.service = &core.Service{ObjectMeta: obj, Spec: core.ServiceSpec{Type: core.ServiceTypeClusterIP, Selector: labels, Ports: []core.ServicePort{{Port: 8100, TargetPort: intstr.FromInt(8100)}}}}
	rule := network.IngressRule{Host: m.fqdn}
	rule.HTTP = &network.HTTPIngressRuleValue{Paths: []network.HTTPIngressPath{{Path: "/", Backend: network.IngressBackend{Service: &network.IngressServiceBackend{Name: m.name(), Port: network.ServiceBackendPort{Number: 8100}}}}}}
	r.ingress = &network.Ingress{ObjectMeta: obj, Spec: network.IngressSpec{IngressClassName: ptr.To(k8s.IngressClass), Rules: []network.IngressRule{rule}}}
	r.client = fake.NewSimpleClientset(dep, r.service, r.ingress)
	r.client.PrependReactor("create", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
		pod := a.(ktest.CreateAction).GetObject().(*core.Pod)
		pod.UID = "worker"
		pod.Status.Phase = core.PodRunning
		return false, nil, nil
	})
	return m, r
}

func (r *rig) Kubernetes() kubernetes.Interface { return r.client }
func (r *rig) RunningPod(context.Context, string, string) (string, string, error) {
	return "running", "vta", nil
}
func (r *rig) WaitForComponentPodsGone(context.Context, string, string, time.Duration) error {
	return nil
}
func (r *rig) WaitForComponentDeploymentReadyOrRestarts(context.Context, string, string, string, time.Duration, int32) error {
	return nil
}
func (r *rig) PodLogsSnapshot(context.Context, string, string, int64) (string, error) {
	return "VTA messaging connected to mediator", nil
}
func (r *rig) CreateVtaService(ctx context.Context, ns string, id uint) error {
	_, e := r.client.CoreV1().Services(ns).Create(ctx, r.service, meta.CreateOptions{})
	return e
}
func (r *rig) CreateVtaIngress(ctx context.Context, ns string, id uint, host string) error {
	_, e := r.client.NetworkingV1().Ingresses(ns).Create(ctx, r.ingress, meta.CreateOptions{})
	return e
}
func (r *rig) ResolveLog(context.Context, string) ([]byte, error) { return []byte(r.remote), nil }
func (r *rig) ValidateLog([]byte, string) ([]byte, error)         { return nil, nil }
func (r *rig) RegisterDid(_ context.Context, path, log string) error {
	if path != "alice-vta" || r.failPublish {
		return errors.New("refused")
	}
	r.remote = log
	return nil
}
func (r *rig) FindARecord(context.Context, string, string) (string, error) { return r.id, nil }
func (r *rig) EnsureARecord(context.Context, string, string) (string, error) {
	r.id = "restored"
	return r.id, nil
}
func (r *rig) DeleteRecord(_ context.Context, id string) error {
	if id != r.id {
		return errors.New("wrong record")
	}
	r.id = ""
	return nil
}
func (r *rig) ExecInput(_ context.Context, ns, pod, container string, cmd []string, input io.Reader) (string, error) {
	switch {
	case strings.Contains(cmd[2], "vtafarm-before-private"):
		return "", nil
	case strings.Contains(cmd[2], "cat config.toml"):
		return r.raw, nil
	case strings.Contains(cmd[2], "--help"):
		return "", nil
	case strings.Contains(cmd[2], "get-log"):
		return r.local, nil
	case strings.Contains(cmd[2], "--options-file"):
		var opts struct {
			Document          json.RawMessage
			ExpectedVersionID string
		}
		l, _ := entries([]byte(r.local))
		if err := json.NewDecoder(input).Decode(&opts); err != nil || opts.ExpectedVersionID != l[len(l)-1].Version {
			return "", errors.New("bad precondition")
		}
		r.edits++
		r.local += fmt.Sprintf("{\"versionId\":\"%d-a\",\"state\":%s}\n", r.edits+1, opts.Document)
	case strings.Contains(cmd[2], "mv "):
		b, _ := io.ReadAll(input)
		r.raw = string(b)
	case strings.Contains(cmd[2], "curl"):
		if r.failHealth {
			return "", errors.New("not ready")
		}
	default:
		return "", errors.New("unexpected exec")
	}
	return "", nil
}

type noMediatorLogs struct{ *rig }

func (noMediatorLogs) PodLogsSnapshot(context.Context, string, string, int64) (string, error) {
	return "", nil
}

func TestPreviewNeedsReviewWithoutMediatorEvidence(t *testing.T) {
	m, r := fixture(t)
	m.k = noMediatorLogs{r}
	if _, err := m.run(t.Context(), true, true); err != nil {
		t.Fatal(err)
	}
	if got := m.previewResult(false); !strings.Contains(got, "needs review") || strings.Contains(got, "Ready") {
		t.Fatal(got)
	}
}

func TestPreviewApplyAndRollback(t *testing.T) {
	m, r := fixture(t)
	ctx := t.Context()
	if _, err := m.run(ctx, true, true); err != nil {
		t.Fatal(err)
	}
	if got := m.previewResult(false); got != "Dry run passed. Ready to migrate. No changes made." {
		t.Fatal(got)
	}
	for _, a := range r.client.Actions() {
		if a.GetVerb() != "get" {
			t.Fatalf("preview attempted %s", a.GetVerb())
		}
	}
	if r.raw != legacy || r.edits != 0 || r.id != "original" {
		t.Fatal("preview mutated state")
	}
	fields, err := m.run(ctx, true, false)
	if err != nil {
		t.Fatal(err)
	}
	d, err := m.workload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := d.Spec.Template.Spec.Containers[0]
	if c.ReadinessProbe.Exec == nil || c.StartupProbe.Exec == nil || c.LivenessProbe.Exec == nil || *d.Spec.Replicas != 1 || d.Annotations[checkpoint] != "1-a" {
		t.Fatal("bad private deployment")
	}
	if fields["domain"] != "" || fields["cf_record_id"] != "" || r.id != "" || r.edits != 1 || strings.Contains(r.raw, "public_url") || !strings.Contains(r.raw, "rest = true") || !strings.Contains(r.raw, "127.0.0.1") {
		t.Fatal("bad private state")
	}
	l, _ := entries([]byte(r.remote))
	if bytes.Contains(l[1].State, []byte("VTARest")) || !bytes.Contains(l[1].State, []byte("9007199254740993")) {
		t.Fatal("wrong document")
	}
	m.s.Domain, m.s.Subdomain, m.s.CFRecordID = "", "", ""
	if _, err := m.run(ctx, false, true); err != nil {
		t.Fatal(err)
	}
	if got := m.previewResult(true); got != "Dry run passed. Ready to roll back. No changes made." {
		t.Fatal(got)
	}
	fields, err = m.run(ctx, false, false)
	if err != nil {
		t.Fatal(err)
	}
	d, err = m.workload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l, _ = entries([]byte(r.remote))
	if d.Spec.Template.Spec.Containers[0].StartupProbe.HTTPGet == nil || r.raw != legacy || fields["cf_record_id"] != "restored" || len(l) != 3 || !sameJSON(l[2].State, []byte(originalDoc)) {
		t.Fatal("rollback failed")
	}
}

func TestFailedPublishAndHealthKeepRoutesAndResume(t *testing.T) {
	m, r := fixture(t)
	ctx := t.Context()
	r.failPublish = true
	if _, err := m.run(ctx, true, false); err == nil {
		t.Fatal("accepted failed publication")
	}
	dep, err := m.workload(ctx)
	if err != nil || *dep.Spec.Replicas != 1 || dep.Spec.Template.Spec.Containers[0].LivenessProbe.HTTPGet == nil || r.raw != legacy || r.edits != 1 || r.id == "" {
		t.Fatal("did not recover original listener")
	}
	r.failPublish = false
	r.failHealth = true
	if _, err := m.run(ctx, true, false); err == nil {
		t.Fatal("accepted failed probe")
	}
	if m.routes(ctx, false, true) != nil || r.id == "" {
		t.Fatal("cleaned up before verification")
	}
	r.failHealth = false
	if _, err := m.run(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if r.edits != 1 || r.id != "" {
		t.Fatal("retry must reuse committed log")
	}
}

func TestLegacyRESTRootSlash(t *testing.T) {
	m, r := fixture(t)
	m.selfService = true
	r.remote = strings.Replace(r.remote, m.url(), m.url()+"/", 1)
	r.local = r.remote
	if _, err := m.run(t.Context(), true, false); err != nil {
		t.Fatal(err)
	}
	m.s.Domain, m.s.Subdomain, m.s.CFRecordID = "", "", ""
	if _, err := m.run(t.Context(), false, false); err != nil {
		t.Fatal(err)
	}
	log, err := entries([]byte(r.remote))
	if err != nil || len(log) != 3 || bytes.Contains(log[1].State, []byte("VTARest")) || !sameJSON(log[0].State, log[2].State) {
		t.Fatal("expected removal and exact restoration of the original REST service")
	}
}

func TestRESTEndpointAfterCheckpoint(t *testing.T) {
	m, r := fixture(t)
	m.original = "1-a"
	log, _ := entries([]byte(r.remote))
	for _, suffix := range []string{"/", "//", "/api", "/?x=1", "/#fragment", ".other/", `/","extra":"changed`} {
		head := strings.Replace(originalDoc, m.url(), m.url()+suffix, 1)
		_, changed, err := m.edit(append(log, entry{Version: "2-b", State: json.RawMessage(head)}), true)
		if suffix == "/" {
			if err != nil || !changed {
				t.Fatalf("root slash: %v", err)
			}
		} else if err == nil {
			t.Errorf("accepted changed service with suffix %q", suffix)
		}
	}
}

func TestRejectMismatches(t *testing.T) {
	for _, change := range []func(*migration, *rig){
		func(m *migration, r *rig) { r.id = "other" },
		func(m *migration, r *rig) {
			r.remote = strings.Replace(r.remote, m.url(), m.url()+"//", 1)
			r.local = r.remote
		},
		func(m *migration, r *rig) { m.s.MediatorDid = "did:web:wrong" },
		func(m *migration, r *rig) { r.local = strings.ReplaceAll(r.local, "1-a", "1-b") },
		func(m *migration, r *rig) { r.local += `{"versionId":"2-a","state":{"id":"unrelated"}}` },
		func(m *migration, r *rig) {
			r.remote = strings.ReplaceAll(r.remote, "https://vta-alice", "https://unexpected")
		},
	} {
		m, r := fixture(t)
		change(m, r)
		if _, err := m.run(t.Context(), true, false); err == nil || r.edits != 0 || r.id == "" || r.raw != legacy {
			t.Fatal("failed open")
		}
	}
}

func TestRollbackPreservesLaterDIDChanges(t *testing.T) {
	m, r := fixture(t)
	m.original = "1-a"
	l, _ := entries([]byte(r.remote))
	private, _, err := m.edit(l, true)
	if err != nil {
		t.Fatal(err)
	}
	later := bytes.Replace(private, []byte(`"extra":9007199254740993`), []byte(`"extra":"new"`), 1)
	restored, changed, err := m.edit(append(l, entry{Version: "2-b", State: later}), false)
	if err != nil || !changed || !bytes.Contains(restored, []byte(`"extra":"new"`)) || bytes.Count(restored, []byte("VTARest")) != 1 {
		t.Fatal("lost a later change")
	}
}

func TestUnknownIngressAndCustomProbeAreUntouched(t *testing.T) {
	for _, kind := range []string{"ingress", "probe", "scaled-down"} {
		t.Run(kind, func(t *testing.T) {
			m, r := fixture(t)
			ctx := t.Context()
			if kind == "ingress" {
				ing := r.ingress.DeepCopy()
				ing.Spec.Rules[0].Host = "other.example.org"
				if _, err := r.client.NetworkingV1().Ingresses(m.ns).Update(ctx, ing, meta.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			} else {
				d, err := m.workload(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if kind == "probe" {
					d.Spec.Template.Spec.Containers[0].StartupProbe.HTTPGet.Path = "/custom"
				} else {
					*d.Spec.Replicas = 0
				}
				if _, err = r.client.AppsV1().Deployments(m.ns).Update(ctx, d, meta.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			r.client.ClearActions()
			if _, err := m.run(ctx, true, false); err == nil {
				t.Fatal("accepted unexpected resource")
			}
			for _, a := range r.client.Actions() {
				if a.GetVerb() != "get" {
					t.Fatal("modified cluster")
				}
			}
		})
	}
}

func TestMessagingStateRespectsEventOrder(t *testing.T) {
	up, down := "VTA messaging connected to mediator", "VTA messaging stopped"
	if messagingState("other") != 0 || messagingState(up+down) >= 0 || messagingState(down+up) <= 0 {
		t.Fatal("mediator state")
	}
}

func TestNativePrivateRESTCycle(t *testing.T) {
	m, r := fixture(t)
	ctx := t.Context()
	// Build a private genesis with no historical VTARest or migration checkpoint.
	m.original = "1-a"
	l, _ := entries([]byte(r.local))
	doc, _, err := m.edit(l, true)
	if err != nil {
		t.Fatal(err)
	}
	r.local = fmt.Sprintf("{\"versionId\":\"1-a\",\"state\":%s}\n", doc)
	r.remote = r.local
	raw, err := m.config([]byte(r.raw), true)
	if err != nil {
		t.Fatal(err)
	}
	r.raw = string(raw)
	d, err := m.workload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = k8s.SetVTAProbeMode(d, true); err != nil {
		t.Fatal(err)
	}
	if _, err = r.client.AppsV1().Deployments(m.ns).Update(ctx, d, meta.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = m.finish(ctx, true); err != nil {
		t.Fatal(err)
	}
	m.s.Domain, m.s.Subdomain, m.s.CFRecordID = "", "", ""
	if _, err = m.run(ctx, false, true); err == nil {
		t.Fatal("operator rollback must still require a checkpoint")
	}
	m.selfService = true
	for i, private := range []bool{false, true, false, true} {
		fields, err := m.run(ctx, private, false)
		if err != nil {
			t.Fatal(err)
		}
		m.s.Domain, m.s.Subdomain, m.s.CFRecordID = fields["domain"].(string), fields["subdomain"].(string), fields["cf_record_id"].(string)
		log, _ := entries([]byte(r.remote))
		head := log[len(log)-1].State
		if len(log) != i+2 || (m.s.PublicURL() == "") != private || strings.Contains(r.raw, "public_url") == private || (r.id == "") != private {
			t.Fatal("inconsistent public REST state")
		}
		if private && !sameJSON(head, doc) {
			t.Fatal("changed non-REST services")
		}
		if !private && (!bytes.Contains(head, []byte(`"serviceEndpoint":"`+m.url()+`"`)) || bytes.Count(head, []byte("VTARest")) != 1) {
			t.Fatal("incorrect public service")
		}
	}
}

type staleHistory struct {
	*rig
	cached string
}

func (s staleHistory) ResolveLog(context.Context, string) ([]byte, error) {
	return []byte(s.cached), nil
}

func TestStalePublishedHeadRestartsBeforeWaiting(t *testing.T) {
	m, r := fixture(t)
	m.selfService = true
	m.resolver = staleHistory{r, r.remote}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := m.run(ctx, true, false); err == nil || !strings.Contains(err.Error(), "head not confirmed") {
		t.Fatalf("expected stale publication: %v", err)
	}
	d, err := m.workload(t.Context())
	if err != nil || *d.Spec.Replicas != 1 || d.Spec.Template.Spec.Containers[0].ReadinessProbe.Exec == nil || r.id == "" || strings.Contains(r.raw, "public_url") {
		t.Fatal("listener must already be private, with cleanup pending")
	}
	m.resolver = r
	if _, err = m.run(t.Context(), true, false); err != nil || r.edits != 1 || r.id != "" {
		t.Fatalf("recovery: %v", err)
	}
}
