---
"gh-aw": minor
---

Export adoption observations as OpenTelemetry spans. `gh aw logs --adoption --adoption-otlp` sends one `gh-aw.adoption.evaluate` span per observation to `OTEL_EXPORTER_OTLP_ENDPOINT`. Repositories whose workflows export OTLP with header-based authentication now get an `adoption_otlp` job in `agentics-maintenance.yml` that runs this export daily; recompile to add it, or list `adoption_otlp` in `maintenance.disabled_jobs` to opt out.
