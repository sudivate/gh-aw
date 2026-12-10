---
"gh-aw": minor
---

Add an opt-in `azure-target: agent365` preset to `observability.otlp.workload-identity`. It exports traces to Microsoft Agent 365 observability. The preset pins both the Agent 365 traces route and the Agent 365 Entra token scope, supports only the public cloud, and adds its hosts to the firewall allowlist only when selected. Spans sent to Agent 365 are shaped to its contract (`invoke_agent`/`chat`/`execute_tool` operations, run-wide agent and conversation attributes, string values, 1 MB batches), and per-span ingestion results are checked; other destinations receive unshaped spans. Optional `azure-agent-id` runs the export as a Microsoft Entra Agent ID agent identity, with `azure-client-id` as its blueprint. When the preset is not used, Azure Monitor exports work as before.
