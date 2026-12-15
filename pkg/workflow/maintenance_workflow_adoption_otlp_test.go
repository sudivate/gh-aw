//go:build !integration

package workflow

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/github/gh-aw/pkg/workflow/feature/observability"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func otlpWorkflowData(name, url, headers string, auth *observability.GitHubAppAuth) *WorkflowData {
	return &WorkflowData{
		Name: name, WorkflowID: name,
		Env: "env:\n  OTEL_EXPORTER_OTLP_ENDPOINT: " + url + "\n",
		Slices: FeatureSlices{Observability: observability.Resolved{
			State:     observability.StateConfigured,
			Endpoints: []observability.ResolvedEndpoint{{URL: url, Headers: headers}},
			GitHubApp: auth,
		}},
	}
}

func TestCollectMaintenanceAdoptionOTLPEndpoint(t *testing.T) {
	const url = "${{ secrets.GH_AW_OTEL_ENDPOINT }}"
	const headers = "${{ secrets.GH_AW_OTEL_HEADERS }}"
	oidc := &observability.GitHubAppAuth{Audience: "collector"}

	_, ok := collectMaintenanceAdoptionOTLPEndpoint([]*WorkflowData{nil, {Name: "plain"}})
	require.False(t, ok, "workflows without OTLP must not select an endpoint")

	_, ok = collectMaintenanceAdoptionOTLPEndpoint([]*WorkflowData{otlpWorkflowData("oidc", url, "", oidc)})
	require.False(t, ok, "OIDC-authenticated endpoints need per-job tokens and must be skipped")

	endpoint, ok := collectMaintenanceAdoptionOTLPEndpoint([]*WorkflowData{
		otlpWorkflowData("oidc", "https://oidc.example.com", "", oidc),
		otlpWorkflowData("first", url, headers, nil),
		otlpWorkflowData("second", "https://other.example.com", "", nil),
	})
	require.True(t, ok)
	require.Equal(t, url, endpoint.URL)
	require.Equal(t, headers, endpoint.Headers)
}

type adoptionJobStep struct {
	Name string `yaml:"name"`
	Run  string `yaml:"run"`
}

func TestMaintenanceAdoptionOTLPJob(t *testing.T) {
	endpoint := &observability.ResolvedEndpoint{
		URL:     "${{ secrets.GH_AW_OTEL_ENDPOINT }}",
		Headers: "${{ secrets.GH_AW_OTEL_HEADERS }}",
	}
	opts := buildMaintenanceWorkflowYAMLOptions{
		cronSchedule: "37 0 * * *", scheduleDesc: "Daily", runsOnValue: "ubuntu-slim",
		actionMode: ActionModeRelease, version: "v1.0.0", minExpiresDays: 7,
	}
	type job struct {
		If          string            `yaml:"if"`
		Needs       string            `yaml:"needs"`
		Permissions map[string]string `yaml:"permissions"`
		Env         map[string]string `yaml:"env"`
		Steps       []adoptionJobStep `yaml:"steps"`
	}
	parse := func(t *testing.T, o buildMaintenanceWorkflowYAMLOptions) map[string]job {
		t.Helper()
		generated, err := buildMaintenanceWorkflowYAML(context.Background(), o)
		require.NoError(t, err)
		var document struct {
			Jobs map[string]job `yaml:"jobs"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(generated), &document))
		return document.Jobs
	}

	require.NotContains(t, parse(t, opts), maintenanceAdoptionOTLPJob)

	opts.adoptionOTLP = endpoint
	jobs := parse(t, opts)
	require.Contains(t, jobs, maintenanceAdoptionOTLPJob)
	dueJob := jobs[maintenanceAdoptionOTLPDueJob]
	require.Contains(t, dueJob.If, "github.event_name == 'schedule'")
	require.Contains(t, dueJob.If, "github.event.repository.fork")
	require.Empty(t, dueJob.Permissions, "the schedule probe needs no token permissions")
	exportJob := jobs[maintenanceAdoptionOTLPJob]
	require.Equal(t, maintenanceAdoptionOTLPDueJob, exportJob.Needs)
	require.Equal(t, "${{ needs.adoption_otlp_due.outputs.due == 'true' }}", exportJob.If)
	require.Equal(t, map[string]string{"actions": "read", "contents": "read", "issues": "read", "pull-requests": "read", "discussions": "read"}, exportJob.Permissions)
	require.Equal(t, endpoint.URL, exportJob.Env["OTEL_EXPORTER_OTLP_ENDPOINT"])
	require.Equal(t, endpoint.Headers, exportJob.Env["OTEL_EXPORTER_OTLP_HEADERS"])
	require.Equal(t, "${{ vars.GH_AW_OTEL_METRICS || 'true' }}", exportJob.Env["GH_AW_OTEL_METRICS"], "metrics follow the same opt-out as run metrics")
	var stepNames []string
	var exportRun string
	for _, step := range exportJob.Steps {
		stepNames = append(stepNames, step.Name)
		if step.Name == "Export adoption spans" {
			exportRun = step.Run
		}
	}
	require.Contains(t, stepNames, "Mask OTLP telemetry headers")
	require.Less(t, slices.Index(stepNames, "Mask OTLP telemetry headers"), slices.Index(stepNames, "Export adoption spans"))
	require.Contains(t, exportRun, "--adoption-otlp-state ./.cache/gh-aw/adoption-otlp/otlp-state.json")
	require.Contains(t, exportRun, "--max-github-api-rate-limit")
	require.Contains(t, exportRun, "--timeout 20")

	opts.adoptionOTLP = &observability.ResolvedEndpoint{URL: endpoint.URL}
	jobs = parse(t, opts)
	require.NotContains(t, jobs[maintenanceAdoptionOTLPJob].Env, "OTEL_EXPORTER_OTLP_HEADERS")
	require.NotContains(t, adoptionJobStepNames(jobs[maintenanceAdoptionOTLPJob].Steps), "Mask OTLP telemetry headers")

	opts.maintenanceConfig = &MaintenanceConfig{DisabledJobs: []string{"ADOPTION-OTLP"}}
	require.NotContains(t, parse(t, opts), maintenanceAdoptionOTLPJob)
	require.NotContains(t, parse(t, opts), maintenanceAdoptionOTLPDueJob)
}

func TestMaintenanceWorkflowGeneratedForAdoptionOTLPOnly(t *testing.T) {
	data := otlpWorkflowData("otel", "${{ secrets.GH_AW_OTEL_ENDPOINT }}", "", nil)
	for _, tt := range []struct {
		name   string
		config *RepoConfig
		want   bool
	}{
		{name: "otlp only", want: true},
		{name: "job disabled", config: &RepoConfig{Maintenance: &MaintenanceConfig{DisabledJobs: []string{"adoption_otlp"}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			directory := t.TempDir()
			require.NoError(t, GenerateMaintenanceWorkflow(context.Background(), GenerateMaintenanceWorkflowOptions{
				WorkflowDataList: []*WorkflowData{data},
				WorkflowDir:      directory,
				Version:          "v1.0.0",
				ActionMode:       ActionModeRelease,
				RepoConfig:       tt.config,
			}))
			content, err := os.ReadFile(filepath.Join(directory, "agentics-maintenance.yml"))
			if !tt.want {
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			require.NoError(t, err)
			require.Contains(t, string(content), "for adoption telemetry export")
			require.Contains(t, string(content), "\n  "+maintenanceAdoptionOTLPJob+":")
		})
	}
}

func adoptionJobStepNames(steps []adoptionJobStep) []string {
	names := make([]string, 0, len(steps))
	for _, step := range steps {
		names = append(names, step.Name)
	}
	return names
}
