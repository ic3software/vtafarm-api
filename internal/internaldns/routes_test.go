package internaldns

import (
	"testing"

	core "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ic3software/vtafarm-api/internal/model"
)

func TestExistingStackRoutesAndRemoval(t *testing.T) {
	s := model.SetupSession{ID: 7, UserID: 3, Domain: "example.test", MediatorSubdomain: "dev-mediator", DidsSubdomain: "dev-dids", VtcSubdomain: "dev-vtc"}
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
	preview := func() []Route {
		t.Helper()
		r, err := routes([]model.SetupSession{s}, namespace, services, ingresses)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := preview()
	if len(r) != 4 || r[0].Via != "public-dns" || r[3].Host != "fs-7-trust-registry.farm-user-3.svc.cluster.local" {
		t.Fatalf("unexpected inventory: %+v", r)
	}
	want := "rewrite name exact dev-mediator.example.test " + traefik + "\nrewrite name exact dev-vtc.example.test " + traefik + "\n"
	if got := render(r); got != want {
		t.Fatalf("unexpected rules: %q", got)
	}
	// An unrelated host, a backend in another namespace, and a removed
	// mediator must all disappear at the next full reconciliation.
	ingresses[0].Spec.Rules[0].Host = "wrong.example.test"
	ingresses[2].Namespace = "other"
	services = append(services[:1], services[2:]...)
	if got := render(preview()); got != "" {
		t.Fatalf("retained stale rules: %q", got)
	}
}
