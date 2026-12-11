---
"gh-aw": minor
---

Emit per-pool work queue OpenTelemetry metrics (work and dispatch gauges, capacity, oldest available age with a checkpoint lower bound, wait and service duration histograms, and a transitions counter with reason), record Work and Dispatch IDs with a bounded transition list on queue publication spans, and join worker runs to the dispatcher's trace and episode through `aw_context`.
