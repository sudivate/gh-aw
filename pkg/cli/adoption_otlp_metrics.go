package cli

import (
	"cmp"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// adoptionResolutionBuckets bound gh_aw.adoption.resolution.duration in seconds:
// 5m, 1h, 4h, 1d, 3d, 7d, 14d, 30d.
var adoptionResolutionBuckets = []float64{300, 3600, 14400, 86400, 259200, 604800, 1209600, 2592000}

// adoptionMetricScope becomes the metric resource, matching the
// gh-aw.repository and gh-aw.workflow.name resource keys of run metrics.
type adoptionMetricScope struct{ repo, workflow string }

type adoptionMetricKey struct {
	scope            adoptionMetricScope
	itemType, result string
}

type adoptionHistogram struct {
	count         int64
	sum, min, max float64
	buckets       []int64
}

// adoptionMetrics accumulates the specs/otel-observability-spec.md §11.3
// adoption metrics for one command run; finish sends them as one delta batch.
type adoptionMetrics struct {
	mu          sync.Mutex
	start       time.Time
	evaluations map[adoptionMetricKey]int64
	zeroTouch   map[adoptionMetricKey]int64
	resolution  map[adoptionMetricKey]*adoptionHistogram
}

func newAdoptionMetrics(start time.Time) *adoptionMetrics {
	return &adoptionMetrics{
		start:       start,
		evaluations: map[adoptionMetricKey]int64{},
		zeroTouch:   map[adoptionMetricKey]int64{},
		resolution:  map[adoptionMetricKey]*adoptionHistogram{},
	}
}

// add counts one exported evaluation. Resolution time and zero-touch are
// counted once per item; the return values say whether they were counted now.
func (m *adoptionMetrics) add(report OutcomeReport, workflowName string, countResolution, countZeroTouch bool) (resolved, zeroTouch bool) {
	record := report.Lifecycle
	if workflowName == "" {
		workflowName = record.Workflow
	}
	key := adoptionMetricKey{
		scope:    adoptionMetricScope{repo: record.Repository, workflow: workflowName},
		itemType: record.Type, result: record.Adoption.State,
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evaluations[key]++
	// Delivery-fallback acceptance is the delivery itself, not a resolution; counting
	// it would fill the histogram with zero durations and block a later real one.
	if countResolution && record.Adoption.AcceptanceKind != "fallback_delivery" &&
		!record.Adoption.At.IsZero() && !record.Delivery.At.IsZero() {
		resolved = true
		if seconds := record.Adoption.At.Sub(record.Delivery.At).Seconds(); seconds >= 0 {
			m.observe(key, seconds)
		}
	}
	if countZeroTouch && report.ZeroTouch {
		m.zeroTouch[key]++
		zeroTouch = true
	}
	return resolved, zeroTouch
}

func (m *adoptionMetrics) observe(key adoptionMetricKey, seconds float64) {
	h := m.resolution[key]
	if h == nil {
		h = &adoptionHistogram{min: seconds, max: seconds, buckets: make([]int64, len(adoptionResolutionBuckets)+1)}
		m.resolution[key] = h
	}
	h.count++
	h.sum += seconds
	h.min = min(h.min, seconds)
	h.max = max(h.max, seconds)
	index, _ := slices.BinarySearch(adoptionResolutionBuckets, seconds)
	h.buckets[index]++
}

func sortedAdoptionKeys[V any](values map[adoptionMetricKey]V) []adoptionMetricKey {
	keys := make([]adoptionMetricKey, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b adoptionMetricKey) int {
		return cmp.Or(cmp.Compare(a.scope.repo, b.scope.repo), cmp.Compare(a.scope.workflow, b.scope.workflow),
			cmp.Compare(a.itemType, b.itemType), cmp.Compare(a.result, b.result))
	})
	return keys
}

func adoptionPointAttrs(key adoptionMetricKey) otlpAttrs {
	attrs := otlpAttrs{}
	attrs.str("gh-aw.adoption.type", key.itemType)
	attrs.str("gh-aw.adoption.result", key.result)
	return attrs
}

// payload returns an OTLP/HTTP JSON metrics request, or nil when nothing was counted.
func (m *adoptionMetrics) payload(end time.Time) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.evaluations) == 0 {
		return nil, nil
	}
	start := strconv.FormatInt(m.start.UnixNano(), 10)
	stop := strconv.FormatInt(end.UnixNano(), 10)
	type scopeMetrics struct{ evaluations, zeroTouch, resolution []any }
	scopes := map[adoptionMetricScope]*scopeMetrics{}
	var order []adoptionMetricScope
	get := func(scope adoptionMetricScope) *scopeMetrics {
		if scopes[scope] == nil {
			scopes[scope] = &scopeMetrics{}
			order = append(order, scope)
		}
		return scopes[scope]
	}
	sumPoint := func(key adoptionMetricKey, value int64) map[string]any {
		return map[string]any{"attributes": adoptionPointAttrs(key), "startTimeUnixNano": start, "timeUnixNano": stop, "asInt": strconv.FormatInt(value, 10)}
	}
	for _, key := range sortedAdoptionKeys(m.evaluations) {
		s := get(key.scope)
		s.evaluations = append(s.evaluations, sumPoint(key, m.evaluations[key]))
	}
	for _, key := range sortedAdoptionKeys(m.zeroTouch) {
		s := get(key.scope)
		s.zeroTouch = append(s.zeroTouch, sumPoint(key, m.zeroTouch[key]))
	}
	for _, key := range sortedAdoptionKeys(m.resolution) {
		h := m.resolution[key]
		buckets := make([]string, len(h.buckets))
		for i, n := range h.buckets {
			buckets[i] = strconv.FormatInt(n, 10)
		}
		s := get(key.scope)
		s.resolution = append(s.resolution, map[string]any{
			"attributes": adoptionPointAttrs(key), "startTimeUnixNano": start, "timeUnixNano": stop,
			"count": strconv.FormatInt(h.count, 10), "sum": h.sum, "min": h.min, "max": h.max,
			"bucketCounts": buckets, "explicitBounds": adoptionResolutionBuckets,
		})
	}
	counter := func(name, unit, description string, points []any) map[string]any {
		return map[string]any{"name": name, "unit": unit, "description": description,
			"sum": map[string]any{"aggregationTemporality": 1, "isMonotonic": true, "dataPoints": points}}
	}
	resourceMetrics := make([]any, 0, len(order))
	for _, scope := range order {
		s := scopes[scope]
		metrics := []any{counter("gh_aw.adoption.evaluations", "{evaluation}", "Adoption evaluations by result and item type.", s.evaluations)}
		if len(s.resolution) > 0 {
			metrics = append(metrics, map[string]any{
				"name": "gh_aw.adoption.resolution.duration", "unit": "s", "description": "Time from item creation to terminal resolution.",
				"histogram": map[string]any{"aggregationTemporality": 1, "dataPoints": s.resolution},
			})
		}
		if len(s.zeroTouch) > 0 {
			metrics = append(metrics, counter("gh_aw.adoption.zero_touch", "{item}", "Accepted items requiring no recorded human interaction.", s.zeroTouch))
		}
		resource := otlpAttrs{}
		resource.str("service.name", "gh-aw")
		resource.str("service.version", GetVersion())
		resource.str("gh-aw.repository", scope.repo)
		resource.str("gh-aw.workflow.name", scope.workflow)
		resource.str("gh-aw.adoption.exporter", "gh-aw-cli")
		resourceMetrics = append(resourceMetrics, map[string]any{
			"resource": map[string]any{"attributes": resource},
			"scopeMetrics": []any{map[string]any{
				"scope":   map[string]any{"name": "gh-aw/adoption", "version": GetVersion()},
				"metrics": metrics,
			}},
		})
	}
	return json.Marshal(map[string]any{"resourceMetrics": resourceMetrics})
}

// adoptionMetricsURL swaps the /v1/traces suffix that envOTELURL guarantees for
// /v1/metrics, keeping any collector path prefix and query.
func adoptionMetricsURL(traces *url.URL) *url.URL {
	u := *traces
	u.Path = strings.TrimSuffix(u.Path, "/v1/traces") + "/v1/metrics"
	if u.RawPath != "" {
		u.RawPath = strings.TrimSuffix(u.RawPath, "/v1/traces") + "/v1/metrics"
	}
	return &u
}
