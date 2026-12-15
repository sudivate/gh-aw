package workflow

import (
	"context"
	"strings"

	"github.com/github/gh-aw/pkg/workflow/feature/observability"
)

// maintenanceAdoptionOTLPJob is the job ID; list it under
// maintenance.disabled_jobs to omit the job.
const maintenanceAdoptionOTLPJob = "adoption_otlp"

// collectMaintenanceAdoptionOTLPEndpoint returns the OTLP endpoint that adoption
// spans are exported to: the primary endpoint of the first workflow that
// exports OTLP with header-based authentication. Workflows using OIDC or
// workload identity are skipped, because those credentials are minted per job
// from workflow-specific configuration that the maintenance job does not have.
func collectMaintenanceAdoptionOTLPEndpoint(workflowDataList []*WorkflowData) (observability.ResolvedEndpoint, bool) {
	var selected observability.ResolvedEndpoint
	found := false
	for _, data := range workflowDataList {
		if !isOTLPEnabled(data) || hasOTLPGitHubOIDCAuth(data) {
			continue
		}
		endpoint := observabilityPrimaryEndpoint(data)
		if strings.TrimSpace(endpoint.URL) == "" {
			continue
		}
		if !found {
			selected, found = endpoint, true
			continue
		}
		if endpoint.URL != selected.URL {
			maintenanceLog.Printf("Workflow %q uses a different OTLP endpoint; adoption spans go to the first configured endpoint only", data.Name)
		}
	}
	return selected, found
}

// buildMaintenanceAdoptionOTLPJob evaluates the adoption of recent safe outputs
// on schedule and exports each observation as a gh-aw.adoption.evaluate span
// (specs/otel-observability-spec.md §13), so adoption telemetry needs no
// repository-specific exporter workflow.
func buildMaintenanceAdoptionOTLPJob(ctx context.Context, opts buildMaintenanceWorkflowYAMLOptions, setupActionRef string) string {
	if opts.adoptionOTLP == nil || opts.adoptionOTLP.URL == "" || opts.maintenanceConfig.IsJobDisabled(maintenanceAdoptionOTLPJob) {
		return ""
	}
	endpoint := opts.adoptionOTLP
	var b strings.Builder
	b.WriteString(`
  ` + maintenanceAdoptionOTLPJob + `:
    name: Export adoption telemetry
    if: ${{ ` + RenderCondition(BuildAnd(buildNotForkCondition(), BuildEventTypeEquals("schedule"))) + ` }}
    runs-on: ` + opts.runsOnValue + `
    timeout-minutes: 30
    # Reading runs, artifacts, issues, pull requests and discussions is enough to evaluate adoption.
    permissions:
      actions: read
      contents: read
      issues: read
      pull-requests: read
      discussions: read
    env:
      OTEL_EXPORTER_OTLP_ENDPOINT: ` + endpoint.URL + `
`)
	if endpoint.Headers != "" {
		b.WriteString("      OTEL_EXPORTER_OTLP_HEADERS: " + endpoint.Headers + "\n")
	}
	b.WriteString("    steps:\n")
	writeMaintenanceRepositoryCheckoutStep(&b)
	writeMaintenanceSetupScriptsStep(&b, setupActionRef)
	if endpoint.Headers != "" {
		b.WriteString(generateOTLPHeadersMaskStep())
		b.WriteString("\n")
	}
	b.WriteString(generateInstallCLISteps(ctx, opts.actionMode, opts.version, opts.actionTag, opts.resolver))
	b.WriteString(`      - name: Restore adoption logs cache
        id: adoption_logs_cache
        uses: ` + getActionPin("actions/cache/restore") + `
        with:
          path: ./.cache/gh-aw/adoption-logs
          key: ${{ runner.os }}-adoption-logs-${{ github.repository }}-${{ github.run_id }}
          restore-keys: |
            ${{ runner.os }}-adoption-logs-${{ github.repository }}-
      - name: Export adoption spans
        timeout-minutes: 25
        shell: bash
        env:
          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}
          GH_AW_CMD_PREFIX: ` + getCLICmdPrefix(opts.actionMode) + `
        run: |
          if [ -z "${OTEL_EXPORTER_OTLP_ENDPOINT}" ]; then
            echo "No OTLP endpoint is configured; skipping adoption export."
            exit 0
          fi
          ${GH_AW_CMD_PREFIX} logs \
            --repo "$GITHUB_REPOSITORY" \
            --start-date -30d \
            --count 200 \
            --adoption \
            --adoption-otlp \
            --output ./.cache/gh-aw/adoption-logs
      - name: Save adoption logs cache
        if: ${{ always() }}
        uses: ` + getActionPin("actions/cache/save") + `
        with:
          path: ./.cache/gh-aw/adoption-logs
          key: ${{ steps.adoption_logs_cache.outputs.cache-primary-key }}
`)
	return b.String()
}
