# ADR-XXXXX: Export adoption telemetry daily from generated maintenance, once per change

- **Status:** Proposed
- **Date:** 2026-12-15
- **Deciders:** sudivate (PR author)
- **Pull request:** TBD

## Context

`gh aw logs --adoption` computes whether safe outputs (pull requests, issues, comments) were later accepted, rejected or reverted. Spec §13 describes a downstream `gh-aw.adoption.evaluate` span, and §11.3 lists `gh_aw.adoption.evaluations`, `gh_aw.adoption.resolution.duration` and `gh_aw.adoption.zero_touch`. Before this change, nothing in gh-aw produced them, so a repository that exports OTLP had to write its own scheduled exporter to see adoption in its backend.

Adoption is only known hours or days after the source run, so it cannot be emitted from the run itself (§13.1 forbids stretching the source trace). It needs a scheduled evaluator. The compiler already generates one scheduled workflow per repository, `agentics-maintenance.yml`, whose cron follows the shortest `expires` value (every 2 hours in this repository). Every scheduled-only job in that workflow runs on each tick.

Each evaluation looks back 30 days so late merges and reverts are seen. Exporting every observation on every tick would send each item about 12 to 24 times a day and inflate counters.

## Decision

1. **The CLI exports.** `gh aw logs --adoption --adoption-otlp` sends one `gh-aw.adoption.evaluate` span per observation to `OTEL_EXPORTER_OTLP_ENDPOINT`, in its own trace, with span IDs derived from the item and observation time.
2. **Send only on change.** `--adoption-otlp-state FILE` stores a fingerprint of each item's adoption, delivery and survival state, and the command exports only items whose fingerprint changed. Fingerprints are recorded only after a successful export, so failures are retried. Entries unseen for 90 days are pruned.
3. **Metrics need the state file.** With a state file and `GH_AW_OTEL_METRICS=true`, the command sends the three §11.3 metrics as one delta batch per command. `gh-aw.repository` and `gh-aw.workflow.name` are resource attributes, as on run metrics. `gh-aw.adoption.type` and `gh-aw.adoption.result` are the only data-point attributes. The state also marks each item's resolution time and zero-touch as counted, so each is counted at most once. If the metrics request fails, the state is not saved, so the next run re-exports the same changes rather than losing their counts.
4. **Daily cadence without a second cron.** The compiler adds two jobs to `agentics-maintenance.yml` when a workflow exports OTLP with header-based authentication:
   - `adoption_otlp_due`, with no permissions, probes the Actions cache for a key ending in the UTC date (`lookup-only`).
   - `adoption_otlp` runs only when that key is missing. It restores the previous state, runs the export with a 300-request GitHub API reserve and a 20-minute limit, and saves the state under the day's key.

   The export therefore runs on the first scheduled tick of each UTC day. The job reads runs, artifacts, issues, pull requests and discussions, and writes nothing to the repository.

## Alternatives Considered

1. **Add a daily cron entry to the maintenance workflow.** Rejected. The other scheduled-only maintenance jobs gate on `github.event_name == 'schedule'` and would run on the extra tick too.
2. **Shrink the look-back window instead of tracking state.** Rejected. Observations carry the evaluation time, so a short window still repeats items on every tick and misses merges older than the window.
3. **Emit adoption from the conclusion job of the source run.** Rejected. Adoption is not known yet, and §13.1 forbids extending the source trace across days.
4. **Leave export to adopters.** Rejected. That is the custom exporter this change removes.

## Consequences

**Positive**

- Repositories that already export OTLP get adoption spans and metrics after recompiling, with no custom workflow.
- Backends receive one span per state change and counters that are not inflated by re-evaluation.
- `maintenance.disabled_jobs: [adoption_otlp]` removes both jobs.

**Negative**

- If the cache is evicted (7 days unused), every item in the window is exported once more and counted again in `gh_aw.adoption.evaluations`. Resolution time and zero-touch are also counted again.
- Workflows that authenticate to OTLP with OIDC or workload identity, multi-endpoint-only configurations, and side-repository maintenance get no job.
- A metrics failure re-sends that day's spans on the next run, with a new observation time.
