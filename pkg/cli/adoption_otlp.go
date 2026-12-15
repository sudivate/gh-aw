package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/github/gh-aw/pkg/console"
	"github.com/github/gh-aw/pkg/logger"
)

var adoptionOTLPLog = logger.New("cli:adoption_otlp")

// adoptionOTLPSpanName follows specs/otel-observability-spec.md §13.3.
const adoptionOTLPSpanName = "gh-aw.adoption.evaluate"

// adoptionOTLPTarget is the OTLP/HTTP traces endpoint adoption spans are sent to.
type adoptionOTLPTarget struct {
	url     *url.URL
	headers http.Header
	client  *http.Client
	// state, when set, limits export to items whose adoption state changed.
	state *adoptionOTLPState
	// metrics, when set, accumulates the gh_aw.adoption.* metrics sent by finish.
	metrics *adoptionMetrics

	mu                          sync.Mutex
	exported, unchanged, failed int
}

type adoptionOTLPKey struct{}

// withAdoptionOTLP attaches the export target so every logs path that evaluates
// adoption (single, multi-target, stdin, episode retrieval) exports the same way.
func withAdoptionOTLP(ctx context.Context, target *adoptionOTLPTarget) context.Context {
	return context.WithValue(ctx, adoptionOTLPKey{}, target)
}

func adoptionOTLPFromContext(ctx context.Context) *adoptionOTLPTarget {
	target, _ := ctx.Value(adoptionOTLPKey{}).(*adoptionOTLPTarget)
	return target
}

// newAdoptionOTLPTargetFromEnv reads the standard OpenTelemetry exporter variables
// that gh-aw workflows already receive from `observability.otlp`.
func newAdoptionOTLPTargetFromEnv() (*adoptionOTLPTarget, error) {
	endpoint := lookupEnv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		return nil, errors.New("--adoption-otlp requires OTEL_EXPORTER_OTLP_ENDPOINT")
	}
	u, err := envOTELURL(endpoint)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	if raw := lookupEnv("OTEL_EXPORTER_OTLP_HEADERS"); raw != "" {
		if headers, err = envOTELHeaders(u, raw); err != nil {
			return nil, err
		}
	}
	return &adoptionOTLPTarget{
		url: u, headers: headers,
		client: &http.Client{
			Timeout: 30 * time.Second,
			// Never forward credential headers to a redirect destination.
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

type otlpJSONValue struct {
	StringValue *string  `json:"stringValue,omitempty"`
	IntValue    *string  `json:"intValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
}

type otlpJSONAttribute struct {
	Key   string        `json:"key"`
	Value otlpJSONValue `json:"value"`
}

type otlpJSONSpan struct {
	TraceID           string              `json:"traceId"`
	SpanID            string              `json:"spanId"`
	Name              string              `json:"name"`
	Kind              int                 `json:"kind"`
	StartTimeUnixNano string              `json:"startTimeUnixNano"`
	EndTimeUnixNano   string              `json:"endTimeUnixNano"`
	Attributes        []otlpJSONAttribute `json:"attributes"`
}

type otlpAttrs []otlpJSONAttribute

func (a *otlpAttrs) str(key, value string) {
	if value != "" {
		*a = append(*a, otlpJSONAttribute{Key: key, Value: otlpJSONValue{StringValue: &value}})
	}
}

func (a *otlpAttrs) int(key string, value int64) {
	s := strconv.FormatInt(value, 10)
	*a = append(*a, otlpJSONAttribute{Key: key, Value: otlpJSONValue{IntValue: &s}})
}

func (a *otlpAttrs) bool(key string, value bool) {
	*a = append(*a, otlpJSONAttribute{Key: key, Value: otlpJSONValue{BoolValue: &value}})
}

// adoptionSpanIDs derives IDs from the item and observation time, so exporting
// the same observation twice produces the same span and backends can deduplicate.
func adoptionSpanIDs(itemID string, observedAt time.Time) (string, string) {
	sum := sha256.Sum256([]byte("gh-aw.adoption\x00" + itemID + "\x00" + observedAt.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:16]), hex.EncodeToString(sum[16:24])
}

// adoptionSpan maps one evaluated item to a span. Each evaluation is its own
// trace (spec §13.1): it must not extend the source run's trace across days.
// workflowName is the run's display name, matching gh-aw.workflow.name on run
// spans so adoption joins back to them; the lock file path is kept separately.
func adoptionSpan(report OutcomeReport, workflowName string) (otlpJSONSpan, bool) {
	record := report.Lifecycle
	if record == nil || record.Adoption.ObservedAt.IsZero() {
		return otlpJSONSpan{}, false
	}
	adoption := record.Adoption
	observed := adoption.ObservedAt.UTC()
	traceID, spanID := adoptionSpanIDs(record.ID, observed)
	attrs := otlpAttrs{}
	attrs.str("gh-aw.adoption.type", record.Type)
	attrs.str("gh-aw.adoption.result", adoption.State)
	attrs.str("gh-aw.adoption.source_run_id", strconv.FormatInt(record.RunID, 10))
	attrs.int("gh-aw.adoption.source_run_attempt", int64(record.RunAttempt))
	if workflowName == "" {
		workflowName = record.Workflow
	}
	attrs.str("gh-aw.adoption.source_workflow", workflowName)
	attrs.str("gh-aw.adoption.source_workflow_path", record.Workflow)
	attrs.str("gh-aw.adoption.repo", record.Repository)
	attrs.str("gh-aw.adoption.item_id", record.ID)
	url := report.ObjectURL
	if url == "" {
		url = record.TargetURL
	}
	attrs.str("gh-aw.adoption.url", url)
	attrs.str("gh-aw.adoption.adoption_status", string(report.OutcomeStatus))
	attrs.str("gh-aw.adoption.evidence_strength", string(report.EvidenceStrength))
	attrs.str("gh-aw.adoption.signal", adoption.Signal)
	attrs.str("gh-aw.adoption.coverage", adoption.Coverage)
	attrs.str("gh-aw.adoption.acceptance_kind", adoption.AcceptanceKind)
	attrs.bool("gh-aw.adoption.human_verified", adoption.HumanVerified)
	attrs.str("gh-aw.adoption.rule_version", adoption.RuleVersion)
	// Delivery and survival stay distinct from the adoption result (spec §13.3).
	attrs.str("gh-aw.adoption.delivery_state", record.Delivery.State)
	attrs.str("gh-aw.adoption.survival_state", record.Survival.State)
	if !record.Delivery.At.IsZero() {
		attrs.str("gh-aw.adoption.created_at", record.Delivery.At.UTC().Format(time.RFC3339))
		switch {
		case !adoption.At.IsZero():
			attrs.int("gh-aw.adoption.resolution_sec", int64(adoption.At.Sub(record.Delivery.At).Seconds()))
		case adoption.State == "pending":
			attrs.int("gh-aw.adoption.pending_age_sec", int64(observed.Sub(record.Delivery.At).Seconds()))
		}
	}
	if report.ZeroTouchEvidenceComplete {
		attrs.bool("gh-aw.adoption.zero_touch", report.ZeroTouch)
	}
	attrs.int("gh-aw.adoption.comments", int64(report.HumanComments))
	nanos := strconv.FormatInt(observed.UnixNano(), 10)
	return otlpJSONSpan{
		TraceID: traceID, SpanID: spanID, Name: adoptionOTLPSpanName, Kind: 1, // SPAN_KIND_INTERNAL
		StartTimeUnixNano: nanos, EndTimeUnixNano: nanos, Attributes: attrs,
	}, true
}

// buildAdoptionOTLPPayload returns an OTLP/HTTP JSON traces request, or nil when
// no report carries a lifecycle observation.
func buildAdoptionOTLPPayload(reports []OutcomeReport, workflowName string) ([]byte, int, error) {
	spans := make([]otlpJSONSpan, 0, len(reports))
	for _, report := range reports {
		if span, ok := adoptionSpan(report, workflowName); ok {
			spans = append(spans, span)
		}
	}
	if len(spans) == 0 {
		return nil, 0, nil
	}
	resource := otlpAttrs{}
	resource.str("service.name", "gh-aw")
	resource.str("service.version", GetVersion())
	resource.str("gh-aw.adoption.exporter", "gh-aw-cli")
	payload := map[string]any{
		"resourceSpans": []any{map[string]any{
			"resource": map[string]any{"attributes": resource},
			"scopeSpans": []any{map[string]any{
				"scope": map[string]any{"name": "gh-aw/adoption", "version": GetVersion()},
				"spans": spans,
			}},
		}},
	}
	body, err := json.Marshal(payload)
	return body, len(spans), err
}

func (t *adoptionOTLPTarget) enableMetrics() {
	t.metrics = newAdoptionMetrics(time.Now())
}

func (t *adoptionOTLPTarget) export(ctx context.Context, body []byte) error {
	return t.post(ctx, t.url, body)
}

func (t *adoptionOTLPTarget) post(ctx context.Context, target *url.URL, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return errors.New("could not create OTLP adoption request")
	}
	req.Header = t.headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	response, err := t.client.Do(req)
	if err != nil {
		return errors.New("OTLP adoption export failed (network, TLS, or timeout); details withheld")
	}
	defer func() {
		if err := response.Body.Close(); err != nil {
			adoptionOTLPLog.Print("OTLP adoption response cleanup failed")
		}
	}()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("OTLP adoption export returned HTTP %d; response withheld", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, envOTELResponseLimit+1))
	if err != nil || len(data) > envOTELResponseLimit {
		return errors.New("OTLP adoption export response unreadable or exceeds 64 KiB")
	}
	if len(data) == 0 {
		return nil
	}
	if responseType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type")); err == nil && responseType == "application/json" {
		if envOTELJSONResponse(data) != nil {
			return errors.New("OTLP adoption export was partially rejected; response withheld")
		}
	}
	return nil
}

// exportRunAdoption sends one run's observations. Export failures warn and do
// not stop evaluation of other runs.
func exportRunAdoption(ctx context.Context, runID int64, workflowName string, reports []OutcomeReport) {
	target := adoptionOTLPFromContext(ctx)
	if target == nil {
		return
	}
	pending, fingerprints, unchanged := target.selectChanged(reports)
	target.count(0, unchanged, 0)
	body, count, err := buildAdoptionOTLPPayload(pending, workflowName)
	if err != nil {
		target.count(0, 0, len(pending))
		fmt.Fprintln(os.Stderr, console.FormatWarningMessage(fmt.Sprintf("Run %d: encode adoption spans: %v", runID, err)))
		return
	}
	if count == 0 {
		return
	}
	if err := target.export(ctx, body); err != nil {
		target.count(0, 0, count)
		fmt.Fprintln(os.Stderr, console.FormatWarningMessage(fmt.Sprintf("Run %d: %v", runID, err)))
		return
	}
	if target.state != nil {
		for _, report := range pending {
			id := report.Lifecycle.ID
			resolved, zeroTouch := target.state.counted(id)
			if target.metrics != nil {
				countedResolved, countedZeroTouch := target.metrics.add(report, workflowName, !resolved, !zeroTouch)
				resolved = resolved || countedResolved
				zeroTouch = zeroTouch || countedZeroTouch
			}
			target.state.record(id, fingerprints[id], resolved, zeroTouch)
		}
	}
	target.count(count, 0, 0)
	adoptionOTLPLog.Printf("Exported %d adoption spans for run %d", count, runID)
}

// selectChanged drops items whose state matches the last export. Without a
// state file every observation is exported.
func (t *adoptionOTLPTarget) selectChanged(reports []OutcomeReport) ([]OutcomeReport, map[string]string, int) {
	if t.state == nil {
		return reports, nil, 0
	}
	pending := make([]OutcomeReport, 0, len(reports))
	fingerprints := map[string]string{}
	unchanged := 0
	for _, report := range reports {
		record := report.Lifecycle
		if record == nil || record.Adoption.ObservedAt.IsZero() {
			continue
		}
		fingerprint := adoptionFingerprint(report)
		if !t.state.changed(record.ID, fingerprint) {
			unchanged++
			continue
		}
		pending = append(pending, report)
		fingerprints[record.ID] = fingerprint
	}
	return pending, fingerprints, unchanged
}

func (t *adoptionOTLPTarget) count(exported, unchanged, failed int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.exported += exported
	t.unchanged += unchanged
	t.failed += failed
}

// finish sends the adoption metrics, saves the state file and reports totals.
// Failed exports produce a GitHub Actions warning annotation, because the
// command still succeeds. When metrics fail the state is not saved, so the next
// run re-exports the same changes instead of losing their counts.
func (t *adoptionOTLPTarget) finish() error {
	t.mu.Lock()
	exported, unchanged, failed := t.exported, t.unchanged, t.failed
	t.mu.Unlock()
	summary := fmt.Sprintf("Adoption OTLP export: %d exported, %d unchanged, %d failed", exported, unchanged, failed)
	metricsFailed := false
	if t.metrics != nil {
		body, err := t.metrics.payload(time.Now())
		if err == nil && body != nil {
			err = t.post(context.Background(), adoptionMetricsURL(t.url), body)
		}
		if err != nil {
			metricsFailed = true
			summary += "; metrics not exported, state kept for retry"
			fmt.Fprintln(os.Stderr, console.FormatWarningMessage(fmt.Sprintf("Adoption metrics: %v", err)))
		}
	}
	fmt.Fprintln(os.Stderr, console.FormatInfoMessage(summary))
	if (failed > 0 || metricsFailed) && lookupEnv("GITHUB_ACTIONS") == "true" {
		// stderr keeps --json output on stdout intact; the runner reads commands from both.
		fmt.Fprintln(os.Stderr, "::warning title=Adoption telemetry::"+summary)
	}
	if t.state == nil || metricsFailed {
		return nil
	}
	return t.state.save()
}
