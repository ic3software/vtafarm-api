// Package internaldns reconciles Farm-owned routes with the CoreDNS rules mount.
package internaldns

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"gorm.io/gorm"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/webvh"
)

const (
	configMap  = "vtafarm-internal-dns"
	rulesKey   = "farm.rules"
	serviceDNS = "service-dns"
)

type Route struct {
	Namespace string
	Service   string
	Host      string
	Via       string
}

// Preview cross-checks the database's assigned host with a live Farm backend.
// An Ingress in a user namespace cannot nominate an arbitrary cluster-wide name.
func Preview(ctx context.Context, db *gorm.DB, client *k8s.Client, ingressIP string) ([]Route, error) {
	ip, err := netip.ParseAddr(ingressIP)
	if err != nil || !ip.Is4() || !webvh.IsPublicAddress(ip.AsSlice()) {
		return nil, fmt.Errorf("CLUSTER_INGRESS_IP must be a public ingress IPv4 address")
	}
	var sessions []model.SetupSession
	if err := db.WithContext(ctx).Select("id", "mode", "user_id", "domain", "subdomain", "mediator_subdomain", "dids_subdomain", "vtc_subdomain").
		Where("mode IN ? AND status = ?", []string{model.ModeFullStack, model.ModeVtaOnly}, "running").Find(&sessions).Error; err != nil {
		return nil, err
	}
	services, err := client.Kubernetes().CoreV1().Services("").List(ctx, meta.ListOptions{LabelSelector: "app in (vta,fs-vta,fs-mediator,fs-dids,fs-vtc,fs-trust-registry),session-id"})
	if err != nil {
		return nil, err
	}
	ingresses, err := client.Kubernetes().NetworkingV1().Ingresses("").List(ctx, meta.ListOptions{})
	if err != nil {
		return nil, err
	}
	return routes(sessions, client.UserNamespace, services.Items, ingresses.Items, ip)
}

type component struct {
	app, name, host string
}

func sessionComponents(s model.SetupSession) []component {
	switch s.Mode {
	case model.ModeVtaOnly:
		return []component{{"vta", k8s.VtaServiceName(s.ID), s.FQDN()}}
	case model.ModeFullStack:
		return []component{
			{"fs-vta", k8s.FSVtaName(s.ID), s.FQDN()},
			{"fs-mediator", k8s.FSMediatorName(s.ID), s.MediatorFQDN()},
			{"fs-dids", k8s.FSDidsName(s.ID), s.DidsFQDN()},
			{"fs-vtc", k8s.FSVtcName(s.ID), s.VtcFQDN()},
			{"fs-trust-registry", k8s.FSTrustRegistryName(s.ID), ""},
		}
	default:
		return nil
	}
}

func routes(sessions []model.SetupSession, namespaceForUser func(string) string, services []core.Service, ingresses []networking.Ingress, ingressIP netip.Addr) ([]Route, error) {
	svcByName := make(map[types.NamespacedName]core.Service)
	for _, svc := range services {
		svcByName[types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}] = svc
	}
	ingByName := make(map[types.NamespacedName]networking.Ingress)
	for _, ing := range ingresses {
		ingByName[types.NamespacedName{Namespace: ing.Namespace, Name: ing.Name}] = ing
	}
	var result []Route
	seen := make(map[string]bool)
	for _, s := range sessions {
		ns := namespaceForUser(fmt.Sprint(s.UserID))
		for _, component := range sessionComponents(s) {
			key := types.NamespacedName{Namespace: ns, Name: component.name}
			svc, ok := svcByName[key]
			if !ok || svc.DeletionTimestamp != nil || svc.Spec.Type != core.ServiceTypeClusterIP || svc.Labels["session-id"] != fmt.Sprint(s.ID) || svc.Labels["app"] != component.app {
				continue
			}
			r := Route{Namespace: ns, Service: component.name, Host: component.host, Via: ingressIP.String()}
			if component.app == "fs-trust-registry" {
				r.Host, r.Via = component.name+"."+ns+".svc.cluster.local", serviceDNS
			} else {
				if len(validation.IsDNS1123Subdomain(r.Host)) != 0 || !matchesIngress(ingByName[key], r) {
					continue
				}
			}
			if seen[r.Host] {
				return nil, fmt.Errorf("duplicate Farm route for %s", r.Host)
			}
			seen[r.Host] = true
			result = append(result, r)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Host < result[j].Host })
	return result, nil
}

func matchesIngress(ing networking.Ingress, r Route) bool {
	if ing.DeletionTimestamp != nil || ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != k8s.IngressClass {
		return false
	}
	for _, rule := range ing.Spec.Rules {
		if rule.Host != r.Host || rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			if path.Path == "/" && path.Backend.Service != nil && path.Backend.Service.Name == r.Service {
				return true
			}
		}
	}
	return false
}

func render(routes []Route) string {
	var rules strings.Builder
	for _, r := range routes {
		if r.Via == serviceDNS {
			continue
		}
		if rules.Len() == 0 {
			// Only inline Farm entries belong in cluster DNS, never the CoreDNS pod's /etc/hosts.
			rules.WriteString("hosts /dev/null {\n")
		}
		fmt.Fprintf(&rules, "    %s %s\n", r.Via, r.Host)
	}
	if rules.Len() > 0 {
		rules.WriteString("    ttl 30\n    no_reverse\n    reload 0s\n    fallthrough\n}\n")
	}
	return rules.String()
}

func Sync(ctx context.Context, db *gorm.DB, client *k8s.Client, ingressIP string) error {
	maps := client.Kubernetes().CoreV1().ConfigMaps("kube-system")
	// Read before discovery so an older snapshot cannot overwrite a concurrent refresh.
	cm, err := maps.Get(ctx, configMap, meta.GetOptions{})
	if err != nil {
		return err
	}
	routes, err := Preview(ctx, db, client, ingressIP)
	if err != nil {
		return err
	}
	rules := render(routes)
	if cm.Data[rulesKey] == rules {
		return nil
	}
	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	cm.Data[rulesKey] = rules
	_, err = maps.Update(ctx, cm, meta.UpdateOptions{})
	return err
}
