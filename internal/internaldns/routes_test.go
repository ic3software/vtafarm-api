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

func TestExistingStackRoutesAndRemoval(t *testing.T) {
	s := model.SetupSession{ID: 7, UserID: 3, Domain: "example.test", Subdomain: "dev-vta", MediatorSubdomain: "dev-mediator", DidsSubdomain: "dev-dids", VtcSubdomain: "dev-vtc"}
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
		path := netv1.HTTPIngressPath{Path: "/", Backend: netv1.IngressBackend{Service: &netv1.IngressServiceBackend{Name: name}}}
		rule := netv1.IngressRule{Host: "dev-" + kind + ".example.test", IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{Paths: []netv1.HTTPIngressPath{path}}}}
		ingresses = append(ingresses, netv1.Ingress{ObjectMeta: obj, Spec: netv1.IngressSpec{IngressClassName: ptr.To("traefik"), Rules: []netv1.IngressRule{rule}}})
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

func TestPreviewRejectsInvalidIngressBeforeDiscovery(t *testing.T) {
	for _, ip := range []string{"", "not-an-ip", "10.43.0.80", "127.0.0.1", "169.254.169.254", "100.64.0.1", "192.0.2.1", "2606:4700:4700::1111"} {
		if _, err := Preview(context.Background(), nil, nil, ip); err == nil || !strings.Contains(err.Error(), "CLUSTER_INGRESS_IP") {
			t.Errorf("Preview with %q: got %v", ip, err)
		}
	}
}
