---
"gh-aw": minor
---

Emit per-pool work queue OpenTelemetry metrics (work and dispatch gauges, capacity, oldest available age, wait and service duration histograms, and a transitions counter with reason) and join worker runs to the dispatcher's trace through `aw_context`.
