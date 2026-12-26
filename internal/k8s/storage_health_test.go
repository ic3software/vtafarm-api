package k8s

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestSummarizeStorage(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, state, robustness, since string
		want                           StorageHealth
	}{
		{"healthy", "attached", "healthy", "", StorageHealth{Healthy: 1}},
		{"unused", "detached", "unknown", "", StorageHealth{Detached: 1}},
		{"detached healthy", "detached", "healthy", "", StorageHealth{Detached: 1}},
		{"detached faulted", "detached", "faulted", "", StorageHealth{Faulted: 1}},
		{"attached unknown", "attached", "unknown", "", StorageHealth{Unknown: 1}},
		{"missing status", "", "", "", StorageHealth{Unknown: 1}},
		{"rebuilding", "attached", "degraded", "2026-12-26T11:55:01Z", StorageHealth{Degraded: 1}},
		{"five minutes", "attached", "degraded", "2026-12-26T11:55:00Z", StorageHealth{Degraded: 1, DegradedAlarm: 1}},
		{"older", "attached", "degraded", "2026-12-26T12:54:59+01:00", StorageHealth{Degraded: 1, DegradedAlarm: 1}},
		{"missing time", "attached", "degraded", "", StorageHealth{Degraded: 1, DegradedAlarm: 1}},
		{"invalid time", "attached", "degraded", "invalid", StorageHealth{Degraded: 1, DegradedAlarm: 1}},
		{"future time", "attached", "degraded", "2026-12-26T12:02:00Z", StorageHealth{Degraded: 1, DegradedAlarm: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := map[string]any{"state": tc.state, "robustness": tc.robustness, "lastDegradedAt": tc.since}
			input := []unstructured.Unstructured{{Object: map[string]any{"status": status}}}
			tc.want.Volumes = 1
			if got := summarizeStorage(input, now); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
