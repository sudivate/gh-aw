package workflow

import (
	"context"
	"strings"

	"github.com/github/gh-aw/pkg/workflow/feature/observability"
)

// maintenanceAdoptionOTLPJob is the job ID; list it under
// maintenance.disabled_jobs to omit the job.
const maintenanceAdoptionOTLPJob = "adoption_otlp"

// maintenanceAdoptionOTLPDueJob decides whether today's export has already run.
const maintenanceAdoptionOTLPDueJob = "adoption_otlp_due"

// maintenanceAdoptionOTLPCacheDir holds downloaded run data and the export state.
const maintenanceAdoptionOTLPCacheDir = "./.cache/gh-aw/adoption-otlp"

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
	notForkSchedule := RenderCondition(BuildAnd(buildNotForkCondition(), BuildEventTypeEquals("schedule")))
	var b strings.Builder
	// The maintenance workflow runs as often as every hour, so a lookup-only cache
	// probe keyed by the UTC date limits the export to the first run of each day
	// without checking out the repository or installing the CLI.
	b.WriteString(`
  ` + maintenanceAdoptionOTLPDueJob + `:
    name: Check adoption telemetry schedule
    if: ${{ ` + notForkSchedule + ` }}
    runs-on: ` + opts.runsOnValue + `
    timeout-minutes: 5
    permissions: {}
    outputs:
      due: ${{ steps.lookup.outputs.cache-hit != 'true' }}
      key: ${{ steps.day.outputs.key }}
    steps:
      - name: Compute daily cache key
        id: day
        shell: bash
        run: echo "key=${RUNNER_OS}-adoption-otlp-${GITHUB_REPOSITORY}-$(date -u +%F)" >> "$GITHUB_OUTPUT"
      - name: Check for today's export
        id: lookup
        uses: ` + getActionPin("actions/cache/restore") + `
        with:
          path: ` + maintenanceAdoptionOTLPCacheDir + `
          key: ${{ steps.day.outputs.key }}
          lookup-only: true

  ` + maintenanceAdoptionOTLPJob + `:
    name: Export adoption telemetry
    needs: ` + maintenanceAdoptionOTLPDueJob + `
    if: ${{ needs.` + maintenanceAdoptionOTLPDueJob + `.outputs.due == 'true' }}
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
      GH_AW_OTEL_METRICS: ${{ vars.GH_AW_OTEL_METRICS || 'true' }}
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
	b.WriteString(`      - name: Restore adoption export state
        uses: ` + getActionPin("actions/cache/restore") + `
        with:
          path: ` + maintenanceAdoptionOTLPCacheDir + `
          key: ${{ needs.` + maintenanceAdoptionOTLPDueJob + `.outputs.key }}
          restore-keys: |
            ${{ runner.os }}-adoption-otlp-${{ github.repository }}-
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
          # Re-evaluate 30 days so late merges and reverts are seen; the state file
          # limits export to items whose adoption state changed.
          ${GH_AW_CMD_PREFIX} logs \
            --repo "$GITHUB_REPOSITORY" \
            --start-date -30d \
            --count 200 \
            --adoption \
            --adoption-otlp \
            --adoption-otlp-state ` + maintenanceAdoptionOTLPCacheDir + `/otlp-state.json \
            --max-github-api-rate-limit -300 \
            --timeout 20 \
            --output ` + maintenanceAdoptionOTLPCacheDir + `
      - name: Save adoption export state
        if: ${{ always() }}
        uses: ` + getActionPin("actions/cache/save") + `
        with:
          path: ` + maintenanceAdoptionOTLPCacheDir + `
          key: ${{ needs.` + maintenanceAdoptionOTLPDueJob + `.outputs.key }}
`)
	return b.String()
}
