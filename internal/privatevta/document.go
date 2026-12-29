package privatevta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
)

type history interface {
	ResolveLog(context.Context, string) ([]byte, error)
	ValidateLog([]byte, string) ([]byte, error)
}
type publisher interface {
	RegisterDid(context.Context, string, string) error
}

type entry struct {
	Version string          `json:"versionId"`
	State   json.RawMessage `json:"state"`
}

func entries(raw []byte) ([]entry, error) {
	var out []entry
	for line := range bytes.Lines(raw) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e entry
		if json.Unmarshal(line, &e) != nil || e.Version == "" || len(e.State) == 0 {
			return nil, errors.New("invalid WebVH entry")
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, errors.New("empty WebVH history")
	}
	return out, nil
}

// Use the signed pre-migration entry as the rollback source. Never replay
// its keys or its whole document over changes made since migration.
func (m *migration) edit(log []entry, private bool) (json.RawMessage, bool, error) {
	if len(log) == 0 {
		return nil, false, errors.New("no WebVH entries")
	}
	var saved json.RawMessage
	var pos int
	version, initiallyPrivate := strings.CutPrefix(m.original, "private:")
	for _, e := range log {
		if e.Version != version {
			continue
		}
		var doc struct{ Service []json.RawMessage }
		if json.Unmarshal(e.State, &doc) != nil {
			return nil, false, errors.New("invalid original document")
		}
		for i, raw := range doc.Service {
			var s struct{ ID, Type, ServiceEndpoint string }
			if json.Unmarshal(raw, &s) == nil && s.Type == "VTARest" {
				if initiallyPrivate || saved != nil || (s.ID != m.s.VtaDid+"#vta-rest" && s.ID != "#vta-rest") || strings.TrimSuffix(s.ServiceEndpoint, "/") != m.url() {
					return nil, false, errors.New("ambiguous or unexpected original REST service")
				}
				saved, pos = raw, i
			}
		}
		// A native private VTA has no prior REST service to restore. Pin
		// the same Farm-derived entry for every retry and subsequent edit.
		if initiallyPrivate {
			saved, _ = json.Marshal(map[string]string{
				"id": m.s.VtaDid + "#vta-rest", "type": "VTARest", "serviceEndpoint": m.url(),
			})
			pos = len(doc.Service)
		}
	}
	if saved == nil {
		return nil, false, errors.New("no matching original VTARest in signed history")
	}
	var doc map[string]json.RawMessage
	var services []json.RawMessage
	var did string
	if json.Unmarshal(log[len(log)-1].State, &doc) != nil || json.Unmarshal(doc["id"], &did) != nil || did != m.s.VtaDid || json.Unmarshal(doc["service"], &services) != nil {
		return nil, false, errors.New("unexpected DID document")
	}
	rest := -1
	mediated := false
	for i, raw := range services {
		var s struct {
			ID, Type        string
			ServiceEndpoint json.RawMessage
		}
		if json.Unmarshal(raw, &s) != nil {
			return nil, false, errors.New("unsupported service shape")
		}
		if s.Type != "VTARest" && strings.HasSuffix(s.ID, "#vta-rest") {
			return nil, false, errors.New("REST service id collision")
		}
		switch s.Type {
		case "VTARest":
			if rest >= 0 || !m.sameRESTService(raw, saved) {
				return nil, false, errors.New("REST service changed since migration")
			}
			rest = i
		case "DIDCommMessaging", "TSPTransport":
			var endpoint string
			var obj struct{ URI string }
			if json.Unmarshal(s.ServiceEndpoint, &endpoint) != nil && json.Unmarshal(s.ServiceEndpoint, &obj) == nil {
				endpoint = obj.URI
			}
			if endpoint == m.s.MediatorDid {
				mediated = true
			}
		}
	}
	if !mediated {
		return nil, false, errors.New("DID has no route through the session mediator")
	}
	if rest >= 0 {
		services = append(services[:rest], services[rest+1:]...)
	}
	doc["service"], _ = json.Marshal(services)
	stripped, _ := json.Marshal(doc)
	if bytes.Contains(stripped, []byte(m.url())) {
		return nil, false, errors.New("another DID field depends on this URL")
	}
	if private {
		return stripped, rest >= 0, nil
	}
	if rest >= 0 {
		return log[len(log)-1].State, false, nil
	}
	pos = min(pos, len(services))
	services = append(services, nil)
	copy(services[pos+1:], services[pos:])
	services[pos] = saved
	doc["service"], _ = json.Marshal(services)
	updated, err := json.Marshal(doc)
	return updated, true, err
}

// A later DID publication can add or drop the root slash. Compare copies
// so rollback still restores the exact service from the signed checkpoint.
func (m *migration) sameRESTService(current, saved json.RawMessage) bool {
	var a, b map[string]json.RawMessage
	if json.Unmarshal(current, &a) != nil || json.Unmarshal(saved, &b) != nil {
		return false
	}
	var endpoint string
	if json.Unmarshal(a["serviceEndpoint"], &endpoint) != nil || strings.TrimSuffix(endpoint, "/") != m.url() {
		return false
	}
	a["serviceEndpoint"] = b["serviceEndpoint"]
	normalized, err := json.Marshal(a)
	return err == nil && sameJSON(normalized, saved)
}

func sameJSON(a, b []byte) bool {
	var x, y any
	da, db := json.NewDecoder(bytes.NewReader(a)), json.NewDecoder(bytes.NewReader(b))
	da.UseNumber()
	db.UseNumber()
	return da.Decode(&x) == nil && db.Decode(&y) == nil && reflect.DeepEqual(x, y)
}

func (m *migration) published(ctx context.Context) ([]entry, error) {
	raw, err := m.resolver.ResolveLog(ctx, m.s.VtaDid)
	if err != nil {
		return nil, err
	}
	return entries(raw)
}

// A process can die between signing and publication. Only accept a single
// pending extension whose document matches the exact planned change.
func (m *migration) syncLog(ctx context.Context, local []byte) ([]entry, error) {
	if _, err := m.resolver.ValidateLog(local, m.s.VtaDid); err != nil {
		return nil, fmt.Errorf("local log: %w", err)
	}
	l, err := entries(local)
	if err != nil {
		return nil, err
	}
	remote, err := m.published(ctx)
	if err != nil {
		return nil, err
	}
	n := len(remote)
	if len(l) < n || len(l) > n+1 || l[n-1].Version != remote[n-1].Version {
		return nil, errors.New("local and published WebVH histories diverged")
	}
	if len(l) == n {
		m.expectedHead = l[n-1].Version
		return l, nil
	}
	expected, changed, err := m.edit(remote, true)
	if err == nil && !changed {
		expected, changed, err = m.edit(remote, false)
	}
	if err != nil || !changed || !sameJSON(expected, l[n].State) {
		return nil, errors.New("refusing unrelated unpublished changes")
	}
	if err := m.host.RegisterDid(ctx, m.path, string(local)); err != nil {
		return nil, errors.New("DID host refused publication or response failed; retry to reconcile signed head")
	}
	m.expectedHead = l[n].Version
	if !m.selfService {
		if _, err := m.confirmHead(ctx); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// A CDN can keep the old log for five minutes. Self-service changes
// wait for public visibility after restart, outside the PVC outage.
func (m *migration) confirmHead(ctx context.Context) ([]entry, error) {
	var log []entry
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 6*time.Minute, true, func(ctx context.Context) (bool, error) {
		var err error
		log, err = m.published(ctx)
		return err == nil && log[len(log)-1].Version == m.expectedHead, nil
	})
	if err != nil {
		return nil, fmt.Errorf("signed DID head not confirmed on host: %w", err)
	}
	return log, nil
}

func (m *migration) updateDID(ctx context.Context, pod string, private bool) error {
	read := func() ([]byte, error) {
		return m.exec(ctx, pod, []string{"sh", "-ec", `vta did-mgmt dids get-log "$1" --out /tmp/did.jsonl >/dev/null && cat /tmp/did.jsonl`, "read-log", m.s.VtaDid}, nil)
	}
	raw, err := read()
	if err != nil {
		return errors.New("cannot read stopped VTA store with did-mgmt dids get-log")
	}
	log, err := m.syncLog(ctx, raw)
	if err != nil {
		return err
	}
	doc, changed, err := m.edit(log, private)
	if err != nil || !changed {
		return err
	}
	options, _ := json.Marshal(map[string]any{"document": doc, "expectedVersionId": log[len(log)-1].Version})
	_, err = m.exec(ctx, pod, []string{"sh", "-ec", `umask 077
cat > /tmp/edit.json
vta did-mgmt dids edit --did "$1" --options-file /tmp/edit.json --no-confirm >/dev/null`, "edit", m.s.VtaDid}, options)
	if err != nil {
		return errors.New("VTA offline edit failed; recheck local and published versions before retry")
	}
	raw, err = read()
	if err != nil {
		return err
	}
	updated, err := m.syncLog(ctx, raw)
	if err != nil {
		return err
	}
	if len(updated) != len(log)+1 || !sameJSON(updated[len(updated)-1].State, doc) {
		return errors.New("unexpected signed DID update")
	}
	return nil
}
