//go:build !integration

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdoptionOTLPStateExportsOnlyChanges(t *testing.T) {
	var requests atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
	statePath := filepath.Join(t.TempDir(), "nested", "state.json")

	run := func(report OutcomeReport) *adoptionOTLPTarget {
		t.Helper()
		target, err := newAdoptionOTLPTargetFromEnv()
		require.NoError(t, err)
		target.state, err = loadAdoptionOTLPState(statePath)
		require.NoError(t, err)
		exportRunAdoption(withAdoptionOTLP(context.Background(), target), 42, "Daily docs", []OutcomeReport{report})
		require.NoError(t, target.finish())
		return target
	}

	first := run(adoptionOTLPTestReport())
	assert.Equal(t, 1, first.exported)
	assert.Equal(t, int32(1), requests.Load())

	// A later evaluation with the same state, more comments and a new observation time is skipped.
	same := adoptionOTLPTestReport()
	same.HumanComments = 3
	same.Lifecycle.Adoption.ObservedAt = same.Lifecycle.Adoption.ObservedAt.Add(24 * time.Hour)
	second := run(same)
	assert.Equal(t, 0, second.exported)
	assert.Equal(t, 1, second.unchanged)
	assert.Equal(t, int32(1), requests.Load(), "unchanged items send no request")

	// A failed export is not recorded, so the change is retried next time.
	reverted := adoptionOTLPTestReport()
	reverted.Lifecycle.Survival.State = "reversed"
	status.Store(http.StatusServiceUnavailable)
	failed := run(reverted)
	assert.Equal(t, 1, failed.failed)
	status.Store(http.StatusOK)
	retried := run(reverted)
	assert.Equal(t, 1, retried.exported)
	assert.Equal(t, int32(3), requests.Load())
}

func TestAdoptionOTLPStatePrunesAndToleratesDamage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))
	state, err := loadAdoptionOTLPState(path)
	require.NoError(t, err, "a damaged state file must not stop the export")

	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	state.now = func() time.Time { return now.Add(-adoptionOTLPStateRetention - time.Hour) }
	state.record("old", "a", false, false)
	state.now = func() time.Time { return now }
	state.record("recent", "b", true, false)
	require.NoError(t, state.save())

	reloaded, err := loadAdoptionOTLPState(path)
	require.NoError(t, err)
	assert.NotContains(t, reloaded.items, "old")
	assert.Contains(t, reloaded.items, "recent")
	assert.True(t, reloaded.items["recent"].Resolved, "one-time metric flags survive a reload")
}

func TestAdoptionOTLPMetricsSkipFallbackResolution(t *testing.T) {
	report := adoptionOTLPTestReport()
	report.Lifecycle.Adoption.AcceptanceKind = "fallback_delivery"
	report.ZeroTouch = false
	m := newAdoptionMetrics(time.Now())
	resolved, _ := m.add(report, "Daily docs", true, true)
	assert.False(t, resolved, "a later real resolution must still be countable")
	assert.Empty(t, m.resolution, "delivery-fallback acceptance is not a resolution")
	assert.Len(t, m.evaluations, 1)
}

func TestAdoptionOTLPMetricsCountOncePerItem(t *testing.T) {
	var mu sync.Mutex
	var metricBodies []map[string]any
	var metricsStatus atomic.Int32
	metricsStatus.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/metrics") {
			return
		}
		var body map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		mu.Lock()
		metricBodies = append(metricBodies, body)
		mu.Unlock()
		w.WriteHeader(int(metricsStatus.Load()))
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL+"/otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
	statePath := filepath.Join(t.TempDir(), "state.json")

	run := func(report OutcomeReport) {
		t.Helper()
		target, err := newAdoptionOTLPTargetFromEnv()
		require.NoError(t, err)
		target.state, err = loadAdoptionOTLPState(statePath)
		require.NoError(t, err)
		target.enableMetrics()
		exportRunAdoption(withAdoptionOTLP(context.Background(), target), 42, "Daily docs", []OutcomeReport{report})
		require.NoError(t, target.finish())
	}
	// metricsOf returns name -> data points of the last metrics request.
	metricsOf := func() (map[string]any, map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, metricBodies)
		resource := metricBodies[len(metricBodies)-1]["resourceMetrics"].([]any)[0].(map[string]any)
		points := map[string]any{}
		for _, m := range resource["scopeMetrics"].([]any)[0].(map[string]any)["metrics"].([]any) {
			metric := m.(map[string]any)
			for _, kind := range []string{"sum", "histogram"} {
				if data, ok := metric[kind].(map[string]any); ok {
					points[metric["name"].(string)] = data["dataPoints"].([]any)[0]
				}
			}
		}
		return resource["resource"].(map[string]any), points
	}

	run(adoptionOTLPTestReport())
	resource, points := metricsOf()
	assert.Contains(t, fmt.Sprint(resource), "Daily docs", "workflow name is a resource attribute like run metrics")
	assert.Equal(t, "1", points["gh_aw.adoption.evaluations"].(map[string]any)["asInt"])
	assert.Equal(t, "1", points["gh_aw.adoption.zero_touch"].(map[string]any)["asInt"])
	resolution := points["gh_aw.adoption.resolution.duration"].(map[string]any)
	assert.Equal(t, "1", resolution["count"])
	assert.InDelta(t, 3*time.Hour.Seconds(), resolution["sum"], 0.001)
	assert.Equal(t, "1", resolution["bucketCounts"].([]any)[2], "3h falls in the (1h, 4h] bucket")

	// A later change counts a new evaluation but not the resolution or zero-touch again.
	reverted := adoptionOTLPTestReport()
	reverted.Lifecycle.Survival.State = "reversed"
	run(reverted)
	_, points = metricsOf()
	assert.Contains(t, points, "gh_aw.adoption.evaluations")
	assert.NotContains(t, points, "gh_aw.adoption.resolution.duration")
	assert.NotContains(t, points, "gh_aw.adoption.zero_touch")

	// A failed metrics export keeps the old state, so the change is counted on retry.
	closed := adoptionOTLPTestReport()
	closed.Lifecycle.Survival.State = "closed"
	metricsStatus.Store(http.StatusServiceUnavailable)
	run(closed)
	metricsStatus.Store(http.StatusOK)
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(metricBodies)
	}
	before := count()
	run(closed)
	assert.Equal(t, before+1, count(), "the unsaved change is exported again")
}
