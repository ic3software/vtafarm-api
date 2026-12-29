package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
var farm = policy{job: "longhorn-daily-backup", prefix: "vtafarm-user", days: 30, limit: 1}

func tenant(age int) backupVolume {
	var b backupVolume
	b.Metadata = metadata{Name: "bv", UID: "id", ResourceVersion: "4", Annotations: map[string]string{}}
	b.Spec.VolumeName = "pvc-old"
	b.Spec.BackupTargetName = "default"
	b.Status.LastBackupName = "backup-1"
	b.Status.LastBackupAt = "2025-01-01T00:00:00Z"
	b.Status.StorageClassName = "longhorn"
	b.Status.Labels = map[string]string{"RecurringJob": farm.job, "KubernetesStatus": `{"namespace":"vtafarm-user-7","pvcName":"vta-data-8","pvName":"pvc-old"}`}
	if age > 0 {
		b.Metadata.Annotations[sinceKey] = now.AddDate(0, 0, -age).Format(time.RFC3339)
		b.Metadata.Annotations[backupKey] = b.Status.LastBackupName
	}
	return b
}

func TestTenantScope(t *testing.T) {
	b := tenant(0)
	for _, raw := range []string{"invalid", "{}", `{"namespace":"vault","pvcName":"vta-data-8","pvName":"pvc-old"}`,
		`{"namespace":"vtafarm-user-7","pvcName":"postgres","pvName":"pvc-old"}`,
		`{"namespace":"vtafarm-user-7","pvcName":"vta-data-8","pvName":"other"}`} {
		b.Status.Labels["KubernetesStatus"] = raw
		if action, patch := farm.decide(b, inventory{}, now, 0); action == "delete" || patch != nil {
			t.Fatalf("unexpected %s for %s", action, raw)
		}
	}
	b.Status.Labels["KubernetesStatus"] = `{"namespace":"fpp-user-7","pvcName":"fs-8-trust-registry","pvName":"pvc-old"}`
	dev := farm
	dev.prefix = "fpp-user"
	if farm.classify(b, inventory{}) != "non-tenant" || dev.classify(b, inventory{}) != "candidate" {
		t.Fatal("incorrect tenant prefix")
	}
	b.Metadata.Annotations[protectKey] = "true"
	if dev.classify(b, inventory{}) != "protected" {
		t.Fatal("ignored protection")
	}
}

func TestGracePeriod(t *testing.T) {
	for _, tc := range []struct {
		age  int
		want string
	}{{0, "mark"}, {29, "retain"}, {30, "delete"}} {
		if got, _ := farm.decide(tenant(tc.age), inventory{}, now, 0); got != tc.want {
			t.Errorf("age %d: %s", tc.age, got)
		}
	}
	b := tenant(40)
	b.Status.LastBackupName = "backup-2"
	if action, patch := farm.decide(b, inventory{}, now, 0); action != "mark" || patch[backupKey] != "backup-2" || patch[sinceKey] != now.Format(time.RFC3339) {
		t.Fatal("new backup did not restart grace period")
	}
}

func TestReturnClearsMark(t *testing.T) {
	for reason, inv := range map[string]inventory{
		"live":     {volumes: map[string]bool{"pvc-old": true}},
		"replaced": {claims: map[string]bool{"vtafarm-user-7/vta-data-8": true}},
	} {
		action, changes := farm.decide(tenant(40), inv, now, 0)
		if action != "unmark-"+reason || len(changes) != 2 || changes[sinceKey] != nil || changes[backupKey] != nil {
			t.Errorf("%s: %v", action, changes)
		}
	}
}

const healthyTarget = `{"status":{"available":true,"lastSyncedAt":"2026-12-29T00:00:00Z"}}`
const liveVolumes = `{"items":[{"metadata":{"name":"pvc-live"},"status":{"kubernetesStatus":{}}}]}`

func TestCleanup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dry    bool
		age    int
		change string
		want   string
	}{
		{"first observation", false, 0, "", "mark"},
		{"dry run new", true, 0, "", "mark"},
		{"dry run expired", true, 31, "", "delete"},
		{"delete with limit", false, 30, "", "delete"},
		{"volume returned", false, 31, "volume", ""},
		{"backup changed", false, 31, "backup", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := tenant(tc.age)
			second := b
			second.Metadata.Name = "second"
			volumeReads, writes := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /backuptargets/default":
					io.WriteString(w, healthyTarget)
				case "GET /volumes":
					volumeReads++
					if volumeReads > 1 && tc.change == "volume" {
						io.WriteString(w, strings.ReplaceAll(liveVolumes, "pvc-live", "pvc-old"))
					} else {
						io.WriteString(w, liveVolumes)
					}
				case "GET /backupvolumes":
					items := []backupVolume{b}
					if tc.age > 0 {
						items = append(items, second)
					}
					json.NewEncoder(w).Encode(list[backupVolume]{Items: items})
				case "GET /backupvolumes/bv":
					current := b
					if tc.change == "backup" {
						current.Metadata.ResourceVersion = "5"
					}
					json.NewEncoder(w).Encode(current)
				case "PATCH /backupvolumes/bv":
					writes++
					var patch struct{ Metadata metadata }
					if err := json.NewDecoder(r.Body).Decode(&patch); err != nil ||
						patch.Metadata.ResourceVersion != "4" || patch.Metadata.Annotations[sinceKey] != now.Format(time.RFC3339) ||
						r.Header.Get("Content-Type") != "application/merge-patch+json" {
						t.Error("invalid first mark")
					}
				case "DELETE /backupvolumes/bv":
					writes++
					var body struct{ Preconditions metadata }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Preconditions.ResourceVersion != "4" || body.Preconditions.UID != "id" {
						t.Error("missing delete preconditions")
					}
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			c := client{http: server.Client(), base: server.URL + "/"}
			p := farm
			p.dryRun = tc.dry
			var output bytes.Buffer
			err := c.run(p, now, &output)
			server.Close()
			if tc.change != "" {
				if err == nil || writes != 0 {
					t.Fatalf("inventory changed: err=%v writes=%d", err, writes)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if tc.dry {
				want = 0
			}
			if writes != want || !strings.Contains(output.String(), fmt.Sprintf(`"action":%q`, tc.want)) ||
				(tc.age > 0 && !strings.Contains(output.String(), `"defer":1`)) {
				t.Fatalf("writes=%d report=%s", writes, output.String())
			}
		})
	}
}

func TestUnsafeInventory(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{"unavailable", "/backuptargets/default", `{"status":{"available":false}}`},
		{"stale", "/backuptargets/default", strings.ReplaceAll(healthyTarget, "2026", "2025")},
		{"empty", "/volumes", `{"items":[]}`},
		{"restore", "/volumes", strings.ReplaceAll(liveVolumes, `"status":{`, `"status":{"restoreRequired":true,`)},
		{"migration", "/volumes", strings.ReplaceAll(liveVolumes, `"status":{`, `"status":{"currentMigrationNodeID":"node",`)},
		{"partial", "/backupvolumes", `{"metadata":{"continue":"more"},"items":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := map[string]string{"/backuptargets/default": healthyTarget, "/volumes": liveVolumes, "/backupvolumes": `{"items":[]}`}
			replies[tc.path] = tc.body
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Error("unexpected write")
				}
				io.WriteString(w, replies[r.URL.Path])
			}))
			defer server.Close()
			c := client{http: server.Client(), base: server.URL + "/"}
			if err := c.run(farm, now, io.Discard); err == nil {
				t.Fatal("unsafe inventory accepted")
			}
		})
	}
}
