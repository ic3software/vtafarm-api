// Command backup-cleanup inventories tenant BackupVolumes and expires marked orphans.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/client-go/rest"
)

const (
	sinceKey   = "vtafarm.io/orphaned-at"
	backupKey  = "vtafarm.io/orphaned-backup"
	protectKey = "vtafarm.io/backup-protected"
)

type client struct {
	http *http.Client
	base string
}

func newClient(cfg *rest.Config) (*client, error) {
	cfg.Timeout = 30 * time.Second
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	return &client{
		http: httpClient,
		base: cfg.Host + "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/",
	}, nil
}

func (c *client) request(method, path string, body, result any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequest(method, c.base+path, &buf)
	if err != nil {
		return err
	}
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s", method, path, res.Status)
	}
	if result == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(result)
}

type metadata struct {
	Name, UID, ResourceVersion, DeletionTimestamp string
	Annotations, Labels                           map[string]string
}
type list[T any] struct {
	Metadata struct{ Continue string }
	Items    []T
}
type claim struct{ Namespace, PVCName, PVName string }
type volume struct {
	Metadata metadata
	Spec     struct{ MigrationNodeID, FromBackup string }
	Status   struct {
		CurrentMigrationNodeID            string
		RestoreRequired, RestoreInitiated bool
		KubernetesStatus                  *claim
	}
}
type backupVolume struct {
	Metadata metadata
	Spec     struct{ VolumeName, BackupTargetName string }
	Status   struct {
		LastBackupName, LastBackupAt, StorageClassName, DataStored string
		Labels, Messages                                           map[string]string
	}
}
type inventory struct {
	volumes, claims map[string]bool
}

func (c *client) inventory(now time.Time) (inventory, error) {
	var target struct {
		Metadata metadata
		Status   struct {
			Available    bool
			LastSyncedAt time.Time
		}
	}
	if err := c.request("GET", "backuptargets/default", nil, &target); err != nil {
		return inventory{}, err
	}
	if target.Metadata.DeletionTimestamp != "" || !target.Status.Available || now.Sub(target.Status.LastSyncedAt) > time.Hour {
		return inventory{}, errors.New("default backup target unavailable or stale")
	}
	var live list[volume]
	if err := c.request("GET", "volumes", nil, &live); err != nil {
		return inventory{}, err
	}
	if len(live.Items) == 0 || live.Metadata.Continue != "" {
		return inventory{}, errors.New("empty or partial volume inventory")
	}
	inv := inventory{make(map[string]bool), make(map[string]bool)}
	for _, v := range live.Items {
		if v.Spec.MigrationNodeID != "" || v.Status.CurrentMigrationNodeID != "" || v.Status.RestoreRequired || v.Status.RestoreInitiated {
			return inventory{}, errors.New("migration or restore in progress")
		}
		k := v.Status.KubernetesStatus
		if v.Metadata.Name == "" || k == nil {
			return inventory{}, errors.New("incomplete volume metadata")
		}
		inv.volumes[v.Metadata.Name] = true
		inv.claims[k.Namespace+"/"+k.PVCName] = true
		// A restored or standby volume can still refer to the original backup.
		if v.Spec.FromBackup != "" {
			u, err := url.Parse(v.Spec.FromBackup)
			if err != nil || u.Query().Get("volume") == "" {
				return inventory{}, errors.New("cannot identify restore source")
			}
			inv.volumes[u.Query().Get("volume")] = true
		}
	}
	return inv, nil
}

var tenantPVC = regexp.MustCompile(`^(vta-data-[0-9]+|fs-[0-9]+-(vta|mediator|dids|vtc|trust-registry))$`)

type policy struct {
	job, prefix string
	days, limit int
	dryRun      bool
}

func (p policy) classify(b backupVolume, inv inventory) string {
	source, s := b.Spec.VolumeName, b.Status
	if inv.volumes[source] {
		return "live"
	}
	for _, labels := range []map[string]string{b.Metadata.Annotations, b.Metadata.Labels, s.Labels} {
		if _, ok := labels[protectKey]; ok {
			return "protected"
		}
	}
	if b.Spec.BackupTargetName != "default" || len(s.Messages) > 0 || s.StorageClassName != "longhorn" ||
		s.Labels["RecurringJob"] != p.job || s.LastBackupName == "" || s.LastBackupAt == "" {
		return "protected"
	}
	var k claim
	if json.Unmarshal([]byte(s.Labels["KubernetesStatus"]), &k) != nil || k.Namespace == "" || k.PVCName == "" {
		return "unknown"
	}
	id, ok := strings.CutPrefix(k.Namespace, p.prefix+"-")
	if !ok || id == "" || strings.Trim(id, "0123456789") != "" ||
		!tenantPVC.MatchString(k.PVCName) || k.PVName != source || !strings.HasPrefix(source, "pvc-") {
		return "non-tenant"
	}
	if inv.claims[k.Namespace+"/"+k.PVCName] {
		return "replaced"
	}
	return "candidate"
}

func (p policy) decide(b backupVolume, inv inventory, now time.Time, deleted int) (string, map[string]any) {
	if b.Metadata.DeletionTimestamp != "" {
		return "deleting", nil
	}
	a := b.Metadata.Annotations
	if reason := p.classify(b, inv); reason != "candidate" {
		if a[sinceKey] != "" || a[backupKey] != "" {
			return "unmark-" + reason, map[string]any{sinceKey: nil, backupKey: nil}
		}
		return reason, nil
	}
	// LastBackupAt can predate tenant deletion by months. A new backup resets the clock.
	since, err := time.Parse(time.RFC3339, a[sinceKey])
	if err != nil || a[backupKey] != b.Status.LastBackupName {
		return "mark", map[string]any{sinceKey: now.Format(time.RFC3339Nano), backupKey: b.Status.LastBackupName}
	}
	if now.Before(since.UTC().AddDate(0, 0, p.days)) {
		return "retain", nil
	}
	if deleted >= p.limit {
		return "defer", nil
	}
	return "delete", nil
}

func (c *client) deleteIfUnchanged(b backupVolume, p policy, now time.Time) error {
	m := b.Metadata
	path := "backupvolumes/" + m.Name
	var current backupVolume
	if err := c.request("GET", path, nil, &current); err != nil {
		return err
	}
	inv, err := c.inventory(now)
	if err != nil {
		return err
	}
	action, _ := p.decide(current, inv, now, 0)
	if current.Metadata.UID != m.UID || current.Metadata.ResourceVersion != m.ResourceVersion || action != "delete" {
		return fmt.Errorf("inventory changed before deletion of %s", m.Name)
	}
	return c.request("DELETE", path, map[string]any{"preconditions": map[string]string{
		"uid": m.UID, "resourceVersion": m.ResourceVersion,
	}}, nil)
}

func (c *client) run(p policy, now time.Time, out io.Writer) error {
	if p.days < 1 || p.limit < 1 || p.job == "" || p.prefix == "" {
		return errors.New("expected backup job, tenant prefix and positive retention and deletion limits")
	}
	inv, err := c.inventory(now)
	if err != nil {
		return err
	}
	var backups list[backupVolume]
	if err := c.request("GET", "backupvolumes", nil, &backups); err != nil {
		return err
	}
	if backups.Metadata.Continue != "" || backups.Items == nil {
		return errors.New("incomplete backup inventory")
	}
	report := json.NewEncoder(out)
	counts := map[string]int{}
	for _, b := range backups.Items {
		m := b.Metadata
		if m.Name == "" || m.UID == "" || m.ResourceVersion == "" {
			return errors.New("missing backup identity")
		}
		action, changes := p.decide(b, inv, now, counts["delete"])
		if !p.dryRun {
			switch {
			case changes != nil:
				patch := map[string]any{"metadata": map[string]any{"resourceVersion": m.ResourceVersion, "annotations": changes}}
				err = c.request("PATCH", "backupvolumes/"+m.Name, patch, nil)
			case action == "delete":
				err = c.deleteIfUnchanged(b, p, now)
			}
			if err != nil {
				return err
			}
		}
		counts[action]++
		if action != "live" {
			if err := report.Encode(map[string]any{
				"dryRun": p.dryRun, "action": action, "backupVolume": m.Name,
				"sourceVolume": b.Spec.VolumeName, "dataStored": b.Status.DataStored,
				"orphanedAt": m.Annotations[sinceKey], "lastBackupAt": b.Status.LastBackupAt,
			}); err != nil {
				return err
			}
		}
	}
	return report.Encode(map[string]any{"dryRun": p.dryRun, "retentionDays": p.days, "counts": counts})
}

func main() {
	dev := flag.Bool("dev", false, "use the local dev schedule and kubeconfig (dry run by default)")
	flag.Parse()
	if *dev {
		runDev()
		return
	}

	p := policy{job: os.Getenv("BACKUP_JOB"), prefix: os.Getenv("TENANT_PREFIX"), dryRun: os.Getenv("DRY_RUN") != "false"}
	var err error
	if p.days, err = strconv.Atoi(os.Getenv("RETENTION_DAYS")); err != nil {
		log.Fatal(err)
	}
	if p.limit, err = strconv.Atoi(os.Getenv("MAX_DELETIONS")); err != nil {
		log.Fatal(err)
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal(err)
	}
	c, err := newClient(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if err := c.run(p, time.Now().UTC(), os.Stdout); err != nil {
		log.Fatal(err)
	}
}
