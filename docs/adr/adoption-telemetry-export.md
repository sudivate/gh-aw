# ADR-XXXXX: Export adoption observations as OTLP spans from the CLI, once per change

- **Status:** Proposed
- **Date:** 2026-12-15
- **Deciders:** sudivate (PR author)
- **Pull request:** TBD

## Context

`gh aw logs --adoption` computes whether safe outputs were later accepted, rejected or reverted, and `--adoption --retained` refreshes a bounded ledger (`lifecycle.jsonl`) of retained deliveries, checking each record at most once per 24 hours. Spec §13 describes a downstream `gh-aw.adoption.evaluate` span, but nothing in gh-aw produces it. Repositories that already export run telemetry over OTLP must write their own converter to see adoption beside cost and runs.

Adoption is known hours or days after the source run, so it cannot be emitted from the run itself (§13.1). gh-aw documents that it has no built-in scheduling service for adoption refresh; repositories schedule `logs` themselves.

## Decision

1. `gh aw logs --adoption --adoption-otlp` sends one `gh-aw.adoption.evaluate` span per observation to `OTEL_EXPORTER_OTLP_ENDPOINT`, authenticated with `OTEL_EXPORTER_OTLP_HEADERS`. Each observation is its own trace, with IDs derived from the item and observation time.
2. With `--retained`, the command exports a refreshed record only when it is the record's first provider observation or its adoption, delivery or survival state changed. The previous ledger entry is the comparison point, so no extra state file is needed.
3. Spans for `acceptance_kind: fallback_delivery` carry no `gh-aw.adoption.resolution_sec`.
4. The CLI emits spans only. Counts, rates and percentiles are left to the backend.
5. The compiler generates nothing. Scheduling and persisting the ledger stay with the repository.

## Alternatives Considered

1. **Generate a daily export job in `agentics-maintenance.yml`.** Prototyped and rejected. The maintenance cron follows the shortest `expires`, so a daily cadence needs a gate job on every tick. The job would add a scheduled workflow to repositories that never asked for one, covers only header-based OTLP authentication, and keeps its state in the Actions cache, which is evicted after 7 days.
2. **Re-evaluate a 30-day window and keep a separate send-on-change state file.** Prototyped and rejected. Each pass re-downloaded and re-checked the whole window (about 4 minutes for 109 items); `--retained` already bounds that work.
3. **Emit `gh_aw.adoption.*` metrics from the CLI.** Rejected for now. Counting each item once needs extra bookkeeping, and backends can aggregate the spans.
4. **Keep export outside the CLI by converting `--adoption-dir` JSONL.** Still viable, but every adopter would maintain the same converter and attribute mapping.

## Consequences

**Positive**

- Repositories that already export OTLP can send adoption with one flag and the variables they already have.
- A scheduled `--retained` run sends each decision once, and its cost grows with due records, not window length.
- Compiled workflows are unchanged.

**Negative**

- Repositories must schedule the command and persist `lifecycle.jsonl` themselves.
- A failed export is reported but not retried; the ledger has already recorded the observation.
- Records first checked by a run without `--adoption-otlp` are exported only when they next change.
- Failed provider checks are not exported; the next successful check is.
