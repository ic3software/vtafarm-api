package k8s

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type StorageHealth struct {
	Volumes, Healthy, Detached, Unknown int
	Faulted, Degraded, DegradedAlarm    int
}

func (c *Client) StorageHealth(ctx context.Context) (StorageHealth, error) {
	volumes, err := c.dyn.Resource(longhornVolumesGVR).Namespace(LonghornNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return StorageHealth{}, err
	}
	if len(volumes.Items) == 0 {
		return StorageHealth{}, fmt.Errorf("empty Longhorn volume inventory")
	}
	return summarizeStorage(volumes.Items, time.Now()), nil
}

func summarizeStorage(volumes []unstructured.Unstructured, now time.Time) StorageHealth {
	health := StorageHealth{Volumes: len(volumes)}
	for _, volume := range volumes {
		robustness, _, _ := unstructured.NestedString(volume.Object, "status", "robustness")
		state, _, _ := unstructured.NestedString(volume.Object, "status", "state")
		switch {
		case robustness == "faulted":
			health.Faulted++
		case robustness == "degraded":
			health.Degraded++
			// Longhorn owns the timestamp, so all API replicas share the same grace period.
			raw, _, _ := unstructured.NestedString(volume.Object, "status", "lastDegradedAt")
			start, err := time.Parse(time.RFC3339, raw)
			if err != nil || start.After(now) || now.Sub(start) >= 5*time.Minute {
				health.DegradedAlarm++
			}
		case state == "detached" && (robustness == "unknown" || robustness == "healthy"):
			health.Detached++
		case robustness == "healthy":
			health.Healthy++
		default:
			health.Unknown++
		}
	}
	return health
}
