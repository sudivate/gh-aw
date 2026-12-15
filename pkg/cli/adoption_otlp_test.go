//go:build !integration

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/github/gh-aw/pkg/lifecycle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func adoptionOTLPTestReport() OutcomeReport {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	merged := created.Add(3 * time.Hour)
	observed := created.Add(24 * time.Hour)
	record := &lifecycle.Record{
		ID: "item-1",
		Identity: lifecycle.Identity{
			Repository: "octo/repo", Workflow: ".github/workflows/daily-docs.lock.yml", RunID: 42, RunAttempt: 1,
			Type: "create_pull_request", TargetURL: "https://github.com/octo/repo/pull/7",
		},
		Delivery: lifecycle.Delivery{State: "delivered", At: created},
		Adoption: lifecycle.Adoption{
			State: "accepted", Signal: "merged", At: merged, ObservedAt: observed,
			AcceptanceKind: "human", HumanVerified: true, Coverage: "complete",
		},
		Survival: lifecycle.Survival{State: "surviving", Coverage: "complete"},
	}
	report := OutcomeReport{Lifecycle: record, ZeroTouch: true, ZeroTouchEvidenceComplete: true}
	report.OutcomeStatus = "accepted"
	return report
}

func adoptionOTLPAttrs(t *testing.T, span otlpJSONSpan) map[string]any {
	t.Helper()
	attrs := map[string]any{}
	for _, attr := range span.Attributes {
		switch {
		case attr.Value.StringValue != nil:
			attrs[attr.Key] = *attr.Value.StringValue
		case attr.Value.IntValue != nil:
			attrs[attr.Key] = *attr.Value.IntValue
		case attr.Value.BoolValue != nil:
			attrs[attr.Key] = *attr.Value.BoolValue
		}
	}
	return attrs
}

func TestAdoptionOTLPSpanMapping(t *testing.T) {
	span, ok := adoptionSpan(adoptionOTLPTestReport(), "Daily docs")
	require.True(t, ok)
	assert.Equal(t, "gh-aw.adoption.evaluate", span.Name)
	assert.Equal(t, 1, span.Kind)
	assert.Len(t, span.TraceID, 32)
	assert.Len(t, span.SpanID, 16)
	attrs := adoptionOTLPAttrs(t, span)
	assert.Equal(t, "accepted", attrs["gh-aw.adoption.result"])
	assert.Equal(t, "create_pull_request", attrs["gh-aw.adoption.type"])
	assert.Equal(t, "42", attrs["gh-aw.adoption.source_run_id"])
	assert.Equal(t, "Daily docs", attrs["gh-aw.adoption.source_workflow"], "display name joins gh-aw.workflow.name on run spans")
	assert.Equal(t, ".github/workflows/daily-docs.lock.yml", attrs["gh-aw.adoption.source_workflow_path"])
	assert.Equal(t, "octo/repo", attrs["gh-aw.adoption.repo"])
	assert.Equal(t, "https://github.com/octo/repo/pull/7", attrs["gh-aw.adoption.url"])
	assert.Equal(t, "10800", attrs["gh-aw.adoption.resolution_sec"])
	assert.Equal(t, true, attrs["gh-aw.adoption.zero_touch"])
	assert.Equal(t, true, attrs["gh-aw.adoption.human_verified"])
	assert.NotContains(t, attrs, "gh-aw.run.id", "adoption spans must not join the source run trace")
	assert.NotContains(t, attrs, "gh-aw.adoption.pending_age_sec")
}

func TestAdoptionOTLPPendingAgeAndSkips(t *testing.T) {
	report := adoptionOTLPTestReport()
	report.Lifecycle.Adoption.State, report.Lifecycle.Adoption.At = "pending", time.Time{}
	span, ok := adoptionSpan(report, "")
	require.True(t, ok)
	attrs := adoptionOTLPAttrs(t, span)
	assert.Equal(t, "86400", attrs["gh-aw.adoption.pending_age_sec"])
	assert.NotContains(t, attrs, "gh-aw.adoption.resolution_sec")

	_, ok = adoptionSpan(OutcomeReport{}, "")
	assert.False(t, ok, "reports without a lifecycle record produce no span")
	body, count, err := buildAdoptionOTLPPayload([]OutcomeReport{{}}, "")
	require.NoError(t, err)
	assert.Zero(t, count)
	assert.Nil(t, body)
}

func TestAdoptionOTLPDeterministicIDs(t *testing.T) {
	first, _ := adoptionSpan(adoptionOTLPTestReport(), "")
	second, _ := adoptionSpan(adoptionOTLPTestReport(), "")
	assert.Equal(t, first.TraceID, second.TraceID)
	assert.Equal(t, first.SpanID, second.SpanID)

	later := adoptionOTLPTestReport()
	later.Lifecycle.Adoption.ObservedAt = later.Lifecycle.Adoption.ObservedAt.Add(time.Hour)
	third, _ := adoptionSpan(later, "")
	assert.NotEqual(t, first.TraceID, third.TraceID, "a new observation is a new span")
}

func TestAdoptionOTLPExport(t *testing.T) {
	var gotPath, gotAuth string
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer test")

	target, err := newAdoptionOTLPTargetFromEnv()
	require.NoError(t, err)
	body, count, err := buildAdoptionOTLPPayload([]OutcomeReport{adoptionOTLPTestReport()}, "Daily docs")
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	require.NoError(t, target.export(context.Background(), body))
	assert.Equal(t, "/v1/traces", gotPath)
	assert.Equal(t, "Bearer test", gotAuth)
	assert.Contains(t, got, "resourceSpans")
}

func TestAdoptionOTLPExportRejections(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{"partial success", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"partialSuccess":{"rejectedSpans":"1","errorMessage":"bad"}}`))
		}, "partially rejected"},
		{"http error", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}, "HTTP 401"},
		{"redirect not followed", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com/v1/traces", http.StatusTemporaryRedirect)
		}, "HTTP 307"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
			target, err := newAdoptionOTLPTargetFromEnv()
			require.NoError(t, err)
			err = target.export(context.Background(), []byte(`{}`))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestAdoptionOTLPRequiresEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	_, err := newAdoptionOTLPTargetFromEnv()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OTEL_EXPORTER_OTLP_ENDPOINT")
}
