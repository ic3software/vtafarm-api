// Package internaldns reconciles Farm-owned routes with the CoreDNS rules mount.
package internaldns

import (
	"context"
	"fmt"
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
)

const (
	configMap = "vtafarm-internal-dns"
	rulesKey  = "farm.rules"
	traefik   = "rke2-traefik.kube-system.svc.cluster.local"
)

type Route struct {
	Namespace string
	Service   string
	Host      string
	Via       string
}

// Preview cross-checks the database's assigned host with a live Farm backend.
// An Ingress in a user namespace cannot nominate an arbitrary cluster-wide name.
func Preview(ctx context.Context, db *gorm.DB, client *k8s.Client) ([]Route, error) {
	var sessions []model.SetupSession
	if err := db.WithContext(ctx).Select("id", "user_id", "domain", "mediator_subdomain", "dids_subdomain", "vtc_subdomain").
		Where("mode = ? AND status = ?", model.ModeFullStack, "running").Find(&sessions).Error; err != nil {
		return nil, err
	}
	services, err := client.Kubernetes().CoreV1().Services("").List(ctx, meta.ListOptions{LabelSelector: "app in (fs-mediator,fs-dids,fs-vtc,fs-trust-registry),session-id"})
	if err != nil {
		return nil, err
	}
	ingresses, err := client.Kubernetes().NetworkingV1().Ingresses("").List(ctx, meta.ListOptions{})
	if err != nil {
		return nil, err
	}
	return routes(sessions, client.UserNamespace, services.Items, ingresses.Items)
}

func routes(sessions []model.SetupSession, namespaceForUser func(string) string, services []core.Service, ingresses []networking.Ingress) ([]Route, error) {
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
		for _, component := range []struct{ kind, name, host string }{
			{"mediator", k8s.FSMediatorName(s.ID), s.MediatorFQDN()},
			{"dids", k8s.FSDidsName(s.ID), s.DidsFQDN()},
			{"vtc", k8s.FSVtcName(s.ID), s.VtcFQDN()},
			{"trust-registry", k8s.FSTrustRegistryName(s.ID), ""},
		} {
			key := types.NamespacedName{Namespace: ns, Name: component.name}
			svc, ok := svcByName[key]
			if !ok || svc.DeletionTimestamp != nil || svc.Spec.Type != core.ServiceTypeClusterIP || svc.Labels["session-id"] != fmt.Sprint(s.ID) || svc.Labels["app"] != "fs-"+component.kind {
				continue
			}
			r := Route{Namespace: ns, Service: component.name, Host: component.host, Via: "traefik"}
			if component.kind == "trust-registry" {
				r.Host, r.Via = component.name+"."+ns+".svc.cluster.local", "service-dns"
			} else {
				if len(validation.IsDNS1123Subdomain(r.Host)) != 0 || !matchesIngress(ingByName[key], r) {
					continue
				}
				if component.kind == "dids" {
					r.Via = "public-dns"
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
	var rewrites strings.Builder
	for _, r := range routes {
		if r.Via == "traefik" {
			fmt.Fprintf(&rewrites, "rewrite name exact %s %s\n", r.Host, traefik)
		}
	}
	return rewrites.String()
}

func Sync(ctx context.Context, db *gorm.DB, client *k8s.Client) error {
	maps := client.Kubernetes().CoreV1().ConfigMaps("kube-system")
	// Read before discovery so an older snapshot cannot overwrite a concurrent refresh.
	cm, err := maps.Get(ctx, configMap, meta.GetOptions{})
	if err != nil {
		return err
	}
	routes, err := Preview(ctx, db, client)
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
