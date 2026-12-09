package handler

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/model"
	"golang.org/x/sync/errgroup"
)

// Query by session label so replaced pods contribute to the same seven-day peak.
func (h *MetricsHandler) AdminResourceUsage(c *gin.Context) {
	var input struct {
		MemoryPeakOnly bool     `json:"memory_peak_only"`
		SessionIDs     []string `json:"session_ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || len(input.SessionIDs) == 0 || len(input.SessionIDs) > maxResourceBatchSessions {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid session selection"})
		return
	}
	var sessions []model.SetupSession
	if err := h.db.WithContext(c.Request.Context()).Select("id", "user_id", "vta_name", "mode", "trust_registry_enabled", "trust_registry_did").Where("vta_name IN ?", input.SessionIDs).Find(&sessions).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load sessions"})
		return
	}
	if len(sessions) != len(input.SessionIDs) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown or duplicate session"})
		return
	}
	type values map[string]map[string]float64
	usage := map[string]values{}
	if h.client == nil || h.k8s == nil {
		c.JSON(http.StatusOK, usage)
		return
	}
	ids := make([]string, 0, len(sessions))
	byID := map[string]model.SetupSession{}
	for _, session := range sessions {
		id := fmt.Sprint(session.ID)
		ids = append(ids, id)
		byID[id] = session
	}
	selector := fmt.Sprintf(`{label_session_id=~%q}`, strings.Join(ids, "|"))
	memory := "vtafarm:pod_memory_working_set_bytes" + selector
	cpu := "vtafarm:pod_cpu_usage_cores:rate5m" + selector
	group := "max by (namespace,label_session_id,label_app)"
	// Merge replacement pods before taking a percentile so each point in
	// time carries equal weight regardless of how often a pod restarted.
	p95 := func(metric string) string {
		return "quantile_over_time(0.95, (" + group + "(" + metric + "))[7d:5m])"
	}
	peak := func(metric string) string { return group + "(max_over_time(" + metric + "[7d]))" }
	queries := map[string]string{
		"memory_peak_bytes": peak(memory), "memory_p95_bytes": p95(memory),
		"cpu_peak_cores": peak(cpu), "cpu_p95_cores": p95(cpu),
		"storage_used_bytes": "max by (namespace,label_session_id,label_app,persistentvolumeclaim)(vtafarm:pod_persistent_volume_used_bytes" + selector + ")",
	}
	if input.MemoryPeakOnly {
		queries = map[string]string{"memory_peak_bytes": peak(memory)}
	}
	var queriesGroup errgroup.Group
	queriesGroup.SetLimit(3)
	at := time.Now().UTC()
	for key, query := range queries {
		valuesForMetric := values{}
		usage[key] = valuesForMetric
		queriesGroup.Go(func() error {
			series, warnings, err := h.client.Instant(c.Request.Context(), key, query, at)
			if err != nil || len(warnings) > 0 {
				return nil
			}
			for _, sample := range series {
				session, ok := byID[sample.Labels["label_session_id"]]
				component := publicIncidentComponent(sample.Labels["label_app"])
				if !ok || component == "" || sample.Labels["namespace"] != h.k8s.UserNamespace(fmt.Sprint(session.UserID)) || len(sample.Points) == 0 {
					continue
				}
				if key == "storage_used_bytes" {
					target, exists := sessionWorkloadTarget(&session, component)
					claim := target.Deployment
					if !session.IsFullStack() {
						claim = k8s.VtaPVCName(session.ID)
					}
					if !exists || sample.Labels["persistentvolumeclaim"] != claim {
						continue
					}
				}
				value := sample.Points[0].Value
				if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
					continue
				}
				if valuesForMetric[session.VtaName] == nil {
					valuesForMetric[session.VtaName] = map[string]float64{}
				}
				valuesForMetric[session.VtaName][component] = max(value, valuesForMetric[session.VtaName][component])
			}
			return nil
		})
	}
	_ = queriesGroup.Wait()
	c.JSON(http.StatusOK, usage)
}
