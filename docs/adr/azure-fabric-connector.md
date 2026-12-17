# ADR: Microsoft Fabric Connector via REST Readers and an Azure OIDC Job Writer

**Date**: 2026-12-17
**Status**: Draft
**Deciders**: sudivate
**Related**: [ADR-74077](74077-declarative-connectors-replace-native-provider-integrations.md), [ADR-80825](80825-extend-azure-oidc-to-reads-remote-mcp-and-safe-outputs.md), [ADR-88587](88587-azure-databricks-connector.md)

## Context

Teams that run data pipelines and notebooks in Microsoft Fabric want agentic workflows to:
- check recent pipeline or notebook runs and explain failures, for example in a daily data-health report or an issue triage;
- hand a rerun of an approved pipeline or notebook back to Fabric, after review.

Before this connector, that meant either:
- a hand-written `mcp-servers` entry pointing at a Fabric MCP server; or
- a custom safe-output job calling the Fabric REST API with a stored secret.

Neither approach bounded which items could be read or run. Neither separated the reader identity from the writer identity.

Fabric exposes the relevant operations through its public REST API at `https://api.fabric.microsoft.com`:
- `GET /v1/workspaces/{workspaceId}/items/{itemId}` returns item metadata.
- `GET .../items/{itemId}/jobs/instances` returns the most recent job instances, paged.
- `POST .../items/{itemId}/jobs/{jobType}/instances` starts an on-demand run. It returns `202 Accepted` with the job instance URL only in the `Location` header. The call is not idempotent.

These endpoints accept Entra app-only tokens for `https://api.fabric.microsoft.com/.default`, provided that:
- a Fabric administrator enables the tenant setting *Service principals can call Fabric public APIs*;
- the service principal holds a workspace role.

Fabric also offers remote MCP servers:
- The Data Warehouse MCP `executeSQL` tool runs arbitrary T-SQL, including writes.
- Data Agent MCP tool names and arguments are specific to each agent and are not documented as a stable contract.

ADR-80825 added `azure-oidc` for connector reads and safe outputs. ADR-88587 used it for an Azure Databricks reader and job writer.

Forces:

- **Writer isolation:** the token that can start a run must never be available during the agent phase.
- **Bounded items:** read access to an item must not imply run access.
- **No custom code:** the connector must be a declaration with no provider runtime code or shared-infrastructure change.
- **Identity correlation:** a response must describe the item the agent asked for, not some other allowed item.

## Decision

Add an experimental, declaration-only connector, `.github/workflows/connectors/azure-fabric.md`.

1. **Reads through fixed REST requests.**
   - `get-item` (`get_item`) projects only `id`, `workspaceId`, `type`, `displayName` and `description`.
     - `responseResourceInputs` requires the returned `id` and `workspaceId` to equal the requested IDs.
   - `list-item-job-instances` (`list_item_job_instances`) returns the first page only.
     - Each instance must carry the requested `itemId`, and the page is limited to 100 entries.
     - Pagination is not followed. The continuation token is returned so the agent can tell the list may be incomplete.
   - Both readers bound the response size and check inputs against lowercase GUID patterns before minting a token.
2. **Two app-only `azure-oidc` credentials, bound to phases.**
   - `reader` is used in the agent phase; `job-runner` in the safe-output phase.
   - Both request `https://api.fabric.microsoft.com/.default`, using different client IDs.
   - The writer's federated credential trusts only the subject of the literal `safe-outputs.environment`.
3. **Separate read and run grants.**
   - `items` authorizes reads. `job-items` authorizes runs.
   - Both are exact GUID allowlists, empty by default, alongside a `workspaces` allowlist.
4. **One protected effect, `run-item-job`.**
   - `job-type` is restricted to `Pipeline` or `RunNotebook`.
   - The request carries no body, so the run uses the item's saved configuration.
   - The effect is never retried. Staged mode acquires no token and sends no request.
5. **No hosted Fabric MCP servers.** Neither the write-capable warehouse `executeSQL` tool nor the per-agent Data Agent tools are declared.

## Alternatives Considered

1. **Declaring the Fabric Data Warehouse MCP server.** Rejected. Its only query tool accepts arbitrary T-SQL, including writes, so read-only enforcement would rest on SQL grants alone.
2. **Declaring a Fabric Data Agent MCP tool.** Deferred. The native tool name and argument are generated per agent and are not a documented stable contract.
3. **A raw `mcp-servers` entry plus a custom safe-output job.** Rejected as the shipped route. It lacks:
   - grant checks before credentials are resolved;
   - phase-bound reader and writer credentials;
   - credential-free staging;
   - response identity checks;
   - reuse through `imports: uses:`.
4. **One Entra identity for reads and runs.** Rejected, for the same reasons as ADR-80825 alternative 4.
5. **Using the Fabric workspace identity as the caller.** Rejected. A workspace identity authenticates Fabric to data sources. It is not designed as an external GitHub OIDC caller.
6. **Passing `executionData` parameters or polling the run.** Out of scope.
   - Parameters are item-specific.
   - The job instance URL is only in a response header that declarations cannot project.
   - Observing the run is left to `list_item_job_instances` in a later read.
7. **Lakehouse, warehouse, KQL and semantic model queries, Git integration and deployment pipelines.** Out of scope for this first connector. Each needs its own read contract and evidence.

## Consequences

**Positive**

- Fabric pipeline and notebook checks and rerun hand-offs need no stored secrets.
- Only granted items can be read, and only separately granted items can run. The writer token exists only in `safe_outputs`, and staged runs acquire none.
- Response identity checks stop a confused or mismatched response from being attributed to the requested item.
- No provider runtime code and no shared-infrastructure change.

**Negative**

- The connector is experimental.
- Operators must:
  - enable a Fabric tenant setting;
  - provision two Entra apps with federated credentials and a protected environment;
  - assign workspace roles (Viewer for the reader, Contributor or another role with execute permission for the writer).
- `run-item-job` cannot report the job instance ID, because Fabric returns it only in the `Location` header. A later `list_item_job_instances` read is needed to observe the run.
- `list_item_job_instances` returns one page. Fabric retains only about 100 recent completed instances per item.
- Job runs on a workspace without suitable capacity fail inside Fabric after the request is accepted. The effect reports success because Fabric returned `202`.
- Fabric runs a pipeline as its `LastModifiedBy` identity. Unless the writer application last modified it, the accepted run fails with `UserAccessTokenException`. Operators must have the writer update the pipeline once.

## Live validation

Run in a private test repository, against workspace LoopEngineering on capacity `loopfabricapacity` (tenant-scoped test resources):

- **Read** (`get_item`, `list_item_job_instances`, ungranted item): passed. The reader got its token keylessly, and the ungranted item was rejected before any token was minted. The first attempt failed because `continuationToken` was projected as required evidence while Fabric omits it on the last page. That projection was removed.
- **Staged `run-item-job`:** passed. Nothing was delivered and no Fabric job instance was created.
- **Live `run-item-job`** (`max: 1`, protected environment): the writer got its token, and Fabric accepted the request and created one `Manual` `Pipeline` instance. The instance failed at start with `UserAccessTokenException`, because the pipeline's `LastModifiedBy` was a user, not the writer.
- **Pipeline ownership fix:** the writer application updated the pipeline description once. A later rerun reached `Completed`.

High-value scenarios:

| Scenario | Result |
| --- | --- |
| Failure triage and self-heal: read history, explain the latest failure in an issue, request one protected rerun if it failed | Passed. The issue explained `UserAccessTokenException` and its retriability. The rerun reached `Completed`. |
| Healthy check: the same workflow when the latest instance succeeded | Passed. It reported `Completed` and requested no rerun, so no new instance was created. |
| Live grant enforcement: rerun requests for an item approved for reads only, and for an unapproved workspace | Passed. Both were rejected as "outside approved resources", with no retry. The token broker recorded no token request, and no Fabric instance was created. |
| Staged guardrails: an ungranted item, a job type outside the enum, and over `max` | The job-type enum and the `max` budget are enforced in the agent's safe-outputs tool. Resource grants are not evaluated in staged preview, so an ungranted item previews as accepted. |

Observations:

- Connector safe-output handlers define no `validatePreview`. Staged runs therefore show neither grant rejections nor credential use. Do not treat a clean staged preview as evidence that grants are correct.
- When the live probe was worded as a "grant probe", the agent declined to call the effect. That is a useful extra layer, but the deterministic checks are the handler grants and the protected environment.
- `RunNotebook` was not exercised live.
