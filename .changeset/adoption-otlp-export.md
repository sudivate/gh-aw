---
"gh-aw": minor
---

Export adoption observations as OpenTelemetry spans and metrics. `gh aw logs --adoption --adoption-otlp` sends one `gh-aw.adoption.evaluate` span per observation to `OTEL_EXPORTER_OTLP_ENDPOINT`. Adding `--adoption-otlp-state FILE` sends only items whose adoption state changed. With a state file and `GH_AW_OTEL_METRICS=true`, it also sends the `gh_aw.adoption.evaluations`, `gh_aw.adoption.resolution.duration` and `gh_aw.adoption.zero_touch` metrics. Repositories whose workflows export OTLP with header-based authentication now get `adoption_otlp_due` and `adoption_otlp` jobs in `agentics-maintenance.yml`, which run this export once a day. Recompile to add them, or list `adoption_otlp` in `maintenance.disabled_jobs` to opt out.
