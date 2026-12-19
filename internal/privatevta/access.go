package privatevta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/ic3software/vtafarm-api/internal/cloudflare"
	"github.com/ic3software/vtafarm-api/internal/config"
	"github.com/ic3software/vtafarm-api/internal/didhosting"
	"github.com/ic3software/vtafarm-api/internal/dnscheck"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/ic3software/vtafarm-api/internal/webvh"
)

func Eligible(s model.SetupSession, env, domain string) bool {
	m := migration{s: s}
	return domain != "" && m.validate(&config.Config{AppEnv: env, ClusterDomain: domain}) == nil
}

// A retry may have created DNS before saving its ID. Only a record marked
// for this session can be recovered in that case. Legacy IDs stay pinned.
func SessionDNS(cf *cloudflare.Client, s model.SetupSession) *cloudflare.Client {
	if s.CFRecordID != "" {
		return cf
	}
	return cf.ForRecordOwner(fmt.Sprintf("vtafarm-session-%d", s.ID))
}

func Change(ctx context.Context, s model.SetupSession, enable bool, env, domain, ip string, k *k8s.Client, cf *cloudflare.Client, factory *didhosting.Factory) (map[string]any, error) {
	m := migration{
		s: s, k: k, ns: k.UserNamespace(fmt.Sprint(s.UserID)), ip: ip,
		resolver: webvh.NewResolver(10 * time.Second), dns: SessionDNS(cf, s), selfService: true,
	}
	if err := m.validate(&config.Config{AppEnv: env, ClusterDomain: domain}); err != nil {
		return nil, err
	}
	host, err := factory.For(s.DidHostingControlURL, s.DIDHostingDid)
	if err != nil {
		return nil, errors.New("DID host unavailable")
	}
	m.host = host
	fields, err := m.run(ctx, !enable, false)
	if err != nil {
		return nil, err
	}
	// Save the actual route even on verification failure so teardown and
	// retries have an authoritative record ID.
	return fields, m.verifyRoute(ctx, enable)
}

func (m *migration) verifyRoute(ctx context.Context, enable bool) error {
	client := webvh.NewPublicHTTPClient(8*time.Second, dnscheck.New().LookupIPAddr)
	defer client.CloseIdleConnections()
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 6*time.Minute, true, func(ctx context.Context) (bool, error) {
		if !enable {
			_, ing := m.k.Kubernetes().NetworkingV1().Ingresses(m.ns).Get(ctx, m.name(), meta.GetOptions{})
			_, svc := m.k.Kubernetes().CoreV1().Services(m.ns).Get(ctx, m.name(), meta.GetOptions{})
			if !apierrors.IsNotFound(ing) || !apierrors.IsNotFound(svc) {
				return false, nil
			}
			id, err := m.record(ctx)
			if err != nil || id != "" {
				return false, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.url()+"/readyz", nil)
		if err != nil {
			return false, err
		}
		req.Header.Set("Cache-Control", "no-cache")
		resp, err := client.Do(req)
		if err != nil {
			return !enable, nil
		}
		resp.Body.Close()
		return (resp.StatusCode == http.StatusOK) == enable, nil
	})
	if err != nil {
		return errors.New("public endpoint change not confirmed")
	}
	return nil
}
