---
"gh-aw": minor
---

Add `gh aw logs --adoption --adoption-otlp` to export adoption observations as `gh-aw.adoption.evaluate` OpenTelemetry spans to `OTEL_EXPORTER_OTLP_ENDPOINT`. With `--retained`, only records whose adoption, delivery or survival changed are exported, so a scheduled refresh sends each decision once. Compiled workflows are unchanged.
