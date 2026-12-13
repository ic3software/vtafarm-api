package privatevta

import (
	"context"
	"errors"
	"fmt"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ic3software/vtafarm-api/internal/k8s"
)

type dnsClient interface {
	FindARecord(context.Context, string, string) (string, error)
	EnsureARecord(context.Context, string, string) (string, error)
	DeleteRecord(context.Context, string) error
}

func guardedDelete(obj meta.Object) meta.DeleteOptions {
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	return meta.DeleteOptions{Preconditions: &meta.Preconditions{UID: &uid, ResourceVersion: &rv}}
}

// Legacy Farm Ingresses carry no owner label. Check the entire route and
// backend before removing either object, including on a resumed run.
func (m *migration) routes(ctx context.Context, remove, required bool) error {
	ingresses := m.k.Kubernetes().NetworkingV1().Ingresses(m.ns)
	services := m.k.Kubernetes().CoreV1().Services(m.ns)
	name := m.name()
	ing, err := ingresses.Get(ctx, name, meta.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	hasIngress := err == nil
	if hasIngress {
		s := ing.Spec
		if s.IngressClassName == nil || *s.IngressClassName != k8s.IngressClass || s.DefaultBackend != nil || len(s.TLS) != 0 || len(s.Rules) != 1 || s.Rules[0].Host != m.fqdn || s.Rules[0].HTTP == nil || len(s.Rules[0].HTTP.Paths) != 1 {
			return errors.New("unexpected Ingress")
		}
		p := s.Rules[0].HTTP.Paths[0]
		if p.Path != "/" || p.Backend.Service == nil || p.Backend.Service.Name != name || p.Backend.Service.Port.Number != 8100 {
			return errors.New("unexpected Ingress backend")
		}
	}
	svc, err := services.Get(ctx, name, meta.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	hasService := err == nil
	if hasService {
		s := svc.Spec
		if s.Type != core.ServiceTypeClusterIP || len(s.Ports) != 1 || s.Ports[0].Port != 8100 || s.Ports[0].TargetPort.IntVal != 8100 || len(s.Selector) != 2 ||
			s.Selector["app"] != "vta" || s.Selector["session-id"] != fmt.Sprint(m.s.ID) || svc.Labels["session-id"] != fmt.Sprint(m.s.ID) || svc.Labels["app"] != "vta" {
			return errors.New("unexpected VTA Service")
		}
	}
	if required && (!hasIngress || !hasService) {
		return errors.New("expected Farm ingress and service")
	}
	if !remove {
		return nil
	}
	if hasIngress {
		if err := ingresses.Delete(ctx, name, guardedDelete(ing)); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	if hasService {
		if err := services.Delete(ctx, name, guardedDelete(svc)); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (m *migration) record(ctx context.Context) (string, error) {
	id, err := m.dns.FindARecord(ctx, m.fqdn, m.ip)
	if err != nil {
		return "", err
	}
	if id != "" && m.s.CFRecordID != "" && id != m.s.CFRecordID {
		return "", errors.New("Cloudflare record ID mismatch")
	}
	return id, nil
}

func (m *migration) finish(ctx context.Context, private bool) (map[string]any, error) {
	id, err := m.record(ctx)
	if err != nil {
		return nil, err
	}
	if private && id != "" && id != m.s.CFRecordID {
		return nil, errors.New("cannot remove an untracked DNS record")
	}
	if err = m.routes(ctx, private, false); err != nil {
		return nil, err
	}
	if private {
		if id != "" {
			if err := m.dns.DeleteRecord(ctx, id); err != nil {
				return nil, err
			}
		}
		return map[string]any{"domain": "", "subdomain": "", "cf_record_id": ""}, nil
	}
	if err = m.k.CreateVtaService(ctx, m.ns, m.s.ID); err != nil {
		return nil, err
	}
	if err = m.k.CreateVtaIngress(ctx, m.ns, m.s.ID, m.fqdn); err != nil {
		return nil, err
	}
	if err = m.routes(ctx, false, true); err != nil {
		return nil, err
	}
	id, err = m.dns.EnsureARecord(ctx, m.fqdn, m.ip)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, errors.New("no Cloudflare ID on restore")
	}
	return map[string]any{"domain": m.domain, "subdomain": m.label, "cf_record_id": id}, nil
}
