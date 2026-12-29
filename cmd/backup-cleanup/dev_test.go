package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joho/godotenv"
)

func TestDevClientPinsCluster(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	t.Setenv("KUBECONFIG", path)
	const config = `apiVersion: v1
kind: Config
current-context: other
clusters:
- name: dev
  cluster:
    server: https://dev.invalid
- name: other
  cluster:
    server: https://other.invalid
contexts:
- name: other
  context:
    cluster: other
- name: rke2-vtafarm-dev
  context:
    cluster: dev
`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := devClient()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.base, "https://dev.invalid/") {
		t.Fatal("dev worker followed current context")
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(config, devContext, "missing")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := devClient(); err == nil {
		t.Fatal("missing dev context must not fall back to another cluster")
	}
}

type testEnv map[string]string

func (e testEnv) lookup(key string) (string, bool) {
	v, ok := e[key]
	return v, ok
}

func TestDevDefaults(t *testing.T) {
	example, err := godotenv.Read("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range []testEnv{nil, example} {
		cfg, err := readDevConfig(env.lookup)
		if err != nil {
			t.Fatal(err)
		}
		want := policy{job: "longhorn-daily-backup", prefix: "fpp-user", days: 30, limit: 10, dryRun: true}
		if !cfg.enabled || cfg.suspend || cfg.policy != want {
			t.Fatal("expected enabled dry run with default policy")
		}
		checkNextScanUTC(t, cfg)
	}
}

func checkNextScanUTC(t *testing.T, cfg devConfig) {
	t.Helper()
	for input, want := range map[string]string{
		"2026-12-28T19:59:59-08:00": "2026-12-29T04:00:00Z",
		"2026-12-29T04:00:00Z":      "2026-12-30T04:00:00Z",
		"2026-12-31T16:00:00Z":      "2027-01-01T04:00:00Z",
	} {
		start, err := time.Parse(time.RFC3339, input)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.schedule.Next(start.UTC()).Format(time.RFC3339); got != want {
			t.Errorf("after %s got %s, want %s", input, got, want)
		}
	}
}

func TestDevOverrides(t *testing.T) {
	env := testEnv{
		"LONGHORN_BACKUP_CLEANUP_ENABLED":        "false",
		"LONGHORN_BACKUP_CLEANUP_SUSPEND":        "true",
		"LONGHORN_BACKUP_CLEANUP_SCHEDULE":       "15 */6 * * *",
		"LONGHORN_BACKUP_CLEANUP_DRY_RUN":        "false",
		"LONGHORN_BACKUP_CLEANUP_RETENTION_DAYS": "45",
		"LONGHORN_BACKUP_CLEANUP_MAX_DELETIONS":  "2",
		"LONGHORN_BACKUP_CLEANUP_JOB":            "dev-daily",
		"K8S_NAMESPACE_PREFIX":                   "test-user",
	}
	cfg, err := readDevConfig(env.lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.enabled || !cfg.suspend || cfg.policy != (policy{job: "dev-daily", prefix: "test-user", days: 45, limit: 2}) {
		t.Fatal("cleanup overrides ignored")
	}
	if got := cfg.schedule.Next(now.Add(time.Hour)); !got.Equal(now.Add(6*time.Hour + 15*time.Minute)) {
		t.Fatalf("unexpected next scan %v", got)
	}
}

func TestDevInvalidSettings(t *testing.T) {
	for key, value := range map[string]string{
		"ENABLED": "yes", "DRY_RUN": "flase", "SUSPEND": "0", "RETENTION_DAYS": "0",
		"MAX_DELETIONS": "-1", "JOB": "", "SCHEDULE": "0 4 31 2 *",
	} {
		env := testEnv{"LONGHORN_BACKUP_CLEANUP_" + key: value}
		if _, err := readDevConfig(env.lookup); err == nil {
			t.Errorf("accepted invalid %s", key)
		}
	}
}
