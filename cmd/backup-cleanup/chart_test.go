package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestChartModes(t *testing.T) {
	render := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("helm", append([]string{"template", "vtafarm-api", "../../helm/vtafarm-api", "--set", "image.repository=registry.example/api"}, args...)...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("render chart: %s", output)
		}
		return string(output)
	}
	normal := "frontendHost=farm.example,cluster.domain=example.org,image.tag=test"
	defaults := render("--set", normal)
	for _, match := range []string{
		"kind: CronJob", "concurrencyPolicy: Forbid", "timeZone: Etc/UTC", `schedule: "0 4 * * *"`,
		`command: ["/app/backup-cleanup"]`, "name: DRY_RUN\n                  value: \"true\"",
		"name: RETENTION_DAYS\n                  value: \"30\"",
	} {
		if !strings.Contains(defaults, match) {
			t.Errorf("missing %s", match)
		}
	}
	if strings.Count(defaults, "image: registry.example/api:test") != 3 {
		t.Error("API, placement and cleanup must share one image")
	}
	disabled := render("--set", normal+",backupCleanup.enabled=false")
	if strings.Contains(disabled, "kind: CronJob") || !strings.Contains(disabled, "kind: Deployment") {
		t.Error("incorrect disabled resources")
	}
	worker := render("--set", normal, "--show-only", "templates/backup-cleanup.yaml")
	if strings.Count(worker, "verbs:") != 2 || !strings.Contains(worker, `verbs: ["list"]`) || !strings.Contains(worker, `verbs: ["get"]`) {
		t.Error("unexpected dry-run permissions")
	}
	active := render("--set", normal+",backupCleanup.dryRun=false,backupCleanup.suspend=true")
	if !strings.Contains(active, `verbs: ["get", "patch", "delete"]`) || !strings.Contains(active, "suspend: true") {
		t.Error("incorrect suspended resources")
	}
}
