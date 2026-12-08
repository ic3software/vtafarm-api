package internaldns

import (
	"context"
	"net/netip"
	"os"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ic3software/vtafarm-api/internal/model"
)

func testIngress(obj meta.ObjectMeta, host string) netv1.Ingress {
	path := netv1.HTTPIngressPath{Path: "/", Backend: netv1.IngressBackend{Service: &netv1.IngressServiceBackend{Name: obj.Name}}}
	rule := netv1.IngressRule{Host: host, IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{Paths: []netv1.HTTPIngressPath{path}}}}
	return netv1.Ingress{ObjectMeta: obj, Spec: netv1.IngressSpec{IngressClassName: ptr.To("traefik"), Rules: []netv1.IngressRule{rule}}}
}

func TestExistingStackRoutesAndRemoval(t *testing.T) {
	s := model.SetupSession{ID: 7, UserID: 3, Mode: model.ModeFullStack, Domain: "example.test", Subdomain: "dev-vta", MediatorSubdomain: "dev-mediator", DidsSubdomain: "dev-dids", VtcSubdomain: "dev-vtc"}
	namespace := func(user string) string { return "farm-user-" + user }
	var services []core.Service
	var ingresses []netv1.Ingress
	for _, kind := range []string{"vtc", "mediator", "dids", "vta", "trust-registry"} {
		name := "fs-7-" + kind
		obj := meta.ObjectMeta{Name: name, Namespace: "farm-user-3", Labels: map[string]string{"app": "fs-" + kind, "session-id": "7"}}
		services = append(services, core.Service{ObjectMeta: obj, Spec: core.ServiceSpec{Type: core.ServiceTypeClusterIP}})
		if kind == "trust-registry" {
			continue
		}
		ingresses = append(ingresses, testIngress(obj, "dev-"+kind+".example.test"))
	}
	ip := netip.MustParseAddr("8.8.8.8")
	preview := func() []Route {
		t.Helper()
		r, err := routes([]model.SetupSession{s}, namespace, services, ingresses, ip)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := preview()
	if len(r) != 5 || r[4].Via != serviceDNS || r[4].Host != "fs-7-trust-registry.farm-user-3.svc.cluster.local" {
		t.Fatalf("unexpected inventory: %+v", r)
	}
	want, err := os.ReadFile("testdata/farm.rules")
	if err != nil {
		t.Fatal(err)
	}
	if got := render(r); got != string(want) {
		t.Fatalf("unexpected rules:\n%s", got)
	}
	ip = netip.MustParseAddr("8.8.4.4")
	if got := render(preview()); got != strings.ReplaceAll(string(want), "8.8.8.8", ip.String()) {
		t.Fatalf("ingress IP change did not update every route:\n%s", got)
	}
	// An unrelated host, a backend in another namespace, and a removed
	// mediator must all disappear at the next full reconciliation.
	ingresses[0].Spec.Rules[0].Host = "wrong.example.test"
	ingresses[2].Namespace = "other"
	services = append(services[:1], services[2:]...)
	ingresses[3].Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name = "wrong-vta"
	if got := render(preview()); got != "" {
		t.Fatalf("retained stale rules: %q", got)
	}
}

func TestVtaOnlyRegistersItsOwnIngress(t *testing.T) {
	s := model.SetupSession{ID: 8, UserID: 3, Mode: model.ModeVtaOnly, Domain: "example.test", Subdomain: "alice", MediatorSubdomain: "provider"}
	ns := func(user string) string { return "farm-user-" + user }
	obj := meta.ObjectMeta{Name: "vta-8", Namespace: "farm-user-3", Labels: map[string]string{"app": "vta", "session-id": "8"}}
	svc := core.Service{ObjectMeta: obj, Spec: core.ServiceSpec{Type: core.ServiceTypeClusterIP}}
	// Even a matching full-stack backend must not publish provider names for a VTA-only session.
	provider := meta.ObjectMeta{Name: "fs-8-mediator", Namespace: obj.Namespace, Labels: map[string]string{"app": "fs-mediator", "session-id": "8"}}
	services := []core.Service{svc, {ObjectMeta: provider, Spec: svc.Spec}}
	ingresses := []netv1.Ingress{testIngress(obj, s.FQDN()), testIngress(provider, s.MediatorFQDN())}
	ip := netip.MustParseAddr("8.8.8.8")

	for _, tt := range []struct {
		name      string
		services  []core.Service
		ingresses []netv1.Ingress
		wantRoute bool
	}{
		{"matching ingress", services, ingresses, true},
		{"missing service", services[1:], ingresses, false},
		{"missing ingress", services, ingresses[1:], false},
		{"different ingress hostname", services, []netv1.Ingress{testIngress(obj, "other.example.test")}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routes([]model.SetupSession{s}, ns, tt.services, tt.ingresses, ip)
			if err != nil {
				t.Fatal(err)
			}
			want := Route{Namespace: obj.Namespace, Service: obj.Name, Host: "alice.example.test", Via: ip.String()}
			if tt.wantRoute {
				if len(got) != 1 || got[0] != want {
					t.Fatalf("got %+v, want only %+v", got, want)
				}
			} else if len(got) != 0 {
				t.Fatalf("unexpected routes: %+v", got)
			}
		})
	}
}

func TestPreviewRejectsInvalidIngressBeforeDiscovery(t *testing.T) {
	for _, ip := range []string{"", "not-an-ip", "10.43.0.80", "127.0.0.1", "169.254.169.254", "100.64.0.1", "192.0.2.1", "2606:4700:4700::1111"} {
		if _, err := Preview(context.Background(), nil, nil, ip); err == nil || !strings.Contains(err.Error(), "CLUSTER_INGRESS_IP") {
			t.Errorf("Preview with %q: got %v", ip, err)
		}
	}
}
