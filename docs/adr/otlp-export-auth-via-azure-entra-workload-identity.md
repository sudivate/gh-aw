# ADR: OTLP Export Authentication via Microsoft Entra Workload Identity Federation

**Date**: 2026-08-12
**Status**: Draft
**Deciders**: Unknown
**Related**: [ADR-50184](50184-otlp-export-auth-via-google-workload-identity-federation.md)

---

### Context

ADR-50184 added `observability.otlp.workload-identity` with `provider: google`. In that flow, gh-aw mints a GitHub Actions OIDC token and exchanges it for a Google access token, so it can export OTLP without a stored secret. Azure Monitor now accepts OTLP natively through Data Collection Endpoints (DCEs) and Data Collection Rules (DCRs). The ingestion endpoint requires a Microsoft Entra ID access token for the `https://monitor.azure.com` resource. The token's identity needs the **Monitoring Metrics Publisher** role on the DCR. Without a token, the endpoint returns HTTP 401 `MissingToken`. With a token whose identity lacks the role, it returns HTTP 403.

Today, Azure users must either run a collector that holds credentials or store a pre-minted bearer token as an Actions secret. That token expires within about 60–90 minutes, so the secret is impractical. Entra supports workload identity federation natively. In a client-credentials grant whose `client_assertion` is a GitHub OIDC JWT, Entra validates the JWT against a federated credential on an app registration or a user-assigned managed identity. gh-aw already performs this exact exchange for Azure inference connectors in `connector_azure_oidc.cjs`.

### Decision

Extend `workload-identity` with `provider: azure`. Reuse the existing mint → exchange → setup pipeline, and share the Entra request and response logic with the connector broker.

#### Schema

```yaml
observability:
  otlp:
    endpoint: https://<logs-dce-domain>/datacollectionRules/<dcr-immutable-id>/streams/Microsoft-OTLP-Traces/otlp/v1/traces
    workload-identity:
      provider: azure                       # google | azure
      azure-tenant-id: ${{ vars.AZURE_TENANT_ID }} # required for azure (GUID)
      azure-client-id: ${{ vars.AZURE_CLIENT_ID }} # required for azure (GUID)
      audience: api://AzureADTokenExchange   # optional; default shown
      azure-cloud: public                          # optional: public | usgovernment | china
```

- `provider` is the only property that is always required. Schema `if`/`then` rules require `audience` for `google`, and `azure-tenant-id` plus `azure-client-id` for `azure`.
- `audience` is optional for Azure. It defaults to `api://AzureADTokenExchange`, the Entra default for federated credentials.

#### Compile-time validation (`validateOTLPWorkloadIdentity`)

- Dispatches on `provider`. An unknown provider produces the error `provider must be google or azure`.
- Azure fields use the `azure-` prefix so they match upstream HTTP MCP `auth` (`provider: azure` with `azure-tenant-id`, `azure-client-id`, `azure-scope` and `azure-cloud`). OTLP export omits `azure-scope`: the token is always requested for the Azure Monitor scope of the configured cloud. A workflow then configures Entra federation the same way for MCP servers and for OTLP export.
- Google requires `audience`. It rejects the Azure-only fields `azure-tenant-id`, `azure-client-id` and `azure-cloud`.
- Azure requires `azure-tenant-id` and `azure-client-id`, and rejects `service-account`.
  - Literal values must be GUIDs. `${{ ... }}` expressions are accepted at compile time and validated at run time.
  - There is no `azure-scope` field. The exchange derives the scope from `azure-cloud` (`https://monitor.azure.com/.default`, `https://monitor.azure.us/.default` or `https://monitor.azure.cn/.default`). This keeps the token, which later steps in the job can read from the exporter headers, limited to telemetry ingestion.
  - Every endpoint `url` and `metrics-url` must be an `https://` Azure Monitor ingestion URL for the cloud on the default port (host ending in `.monitor.azure.com`, `.monitor.azure.us` or `.monitor.azure.cn`, with DNS-shaped labels), or a loopback collector. URLs with user info are rejected. The compiler and the runtime exchange apply the same rule, and the exchange fails closed when `GH_AW_OTLP_ENDPOINTS` cannot be parsed. This applies to endpoints from imported workflows too, so an import cannot direct the token to another host.
  - The exchange step repeats the endpoint checks at run time, before any network call, so values supplied through `${{ ... }}` expressions are held to the same rules.
  - `azure-cloud` must be one of the known authorities.
- The existing mutual exclusion with `observability.otlp.github-app` is unchanged.
- The network allowlist gains only the Entra authority host for the configured cloud: `login.microsoftonline.com`, `login.microsoftonline.us` or `login.chinacloudapi.cn`.

#### Generated steps and environment wiring

For each span-emitting job, before the setup step:

1. **Mint** (`mint-otlp-oidc-token`): `core.getIDToken(<audience>)`, with the audience set to `api://AzureADTokenExchange` by default.
2. **Exchange** (`exchange-otlp-workload-identity-token`, the same step ID as Google). This is an inline `actions/github-script` step with these environment variables:
   - `GH_AW_OTLP_OIDC_TOKEN`: the minted JWT.
   - `GH_AW_OTLP_AZURE_TENANT_ID` and `GH_AW_OTLP_AZURE_CLIENT_ID`.
   - `GH_AW_OTLP_AZURE_CLOUD`: defaults to `public`.
3. **Setup** receives `otlp-oidc-token: ${{ steps.exchange-otlp-workload-identity-token.outputs.token }}`. The downstream path is unchanged: `action_setup_otlp.cjs` merges `Authorization: Bearer <token>` into the exporter headers.

The compiler already grants `id-token: write` to jobs that use any workload identity, and it does so regardless of provider.

#### Runtime flow and code sharing

- `actions/setup/js/azure_entra_token.cjs` is a new dependency-free module that holds:
  - the authority host map;
  - GUID and scope validation;
  - `buildAzureEntraTokenRequest`, which builds the `POST https://<authority>/<tenant>/oauth2/v2.0/token` request with `grant_type=client_credentials`, `client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer` and `client_assertion=<GitHub JWT>`;
  - `parseAzureEntraTokenResponse`, which requires a `Bearer` token type and a positive integral `expires_in`.
- `connector_azure_oidc.cjs` is refactored to use this module, and its behavior is unchanged.
- `exchange_otlp_azure_workload_identity.cjs` performs the OTLP exchange.
  - It runs before setup copies `.cjs` files to the runner, so it cannot `require` them. The compiler inlines the helper ahead of the script and publishes its functions on `globalThis.__ghAwAzureEntraToken`.
  - The script falls back to `require` when it runs under unit tests.
  - Embedded copies under `pkg/workflow/js/` are kept byte-identical, and a sync test enforces this.
- The exchange step outputs `token`, which is masked, and `expires-at` in epoch seconds.

#### Error handling and logging

- The step masks the GitHub JWT and the Entra access token with `core.setSecret` before any output. It never logs tokens, assertions or response bodies.
- Invalid configuration fails closed before any network call, with a message that names the fields to check and does not echo their values.
- Network errors are replaced with a generic message, and the original error is not chained as `cause`, because fetch diagnostics can echo request data. Requests use `redirect: "error"`, `credentials: "omit"`, `cache: "no-store"` and a 30-second timeout, and a response marked `redirected` is refused.
- When `HTTPS_PROXY`, `https_proxy`, `ALL_PROXY` or `all_proxy` is set, the request goes through `curl`, which honors the proxy, with `--disable` (no `.curlrc`), no `--location`, `--proto =https`, a 30-second timeout and a 64 KiB response limit. The request body, including the GitHub assertion, is sent on stdin so it never appears in process arguments. Node's `fetch` does not use the proxy variables, so without this the exchange would fail on proxied runners.
- Compile-time endpoint errors name the endpoint index, the field (`url`, `metrics-url` or `metrics-endpoint`) and the host only, and include a placeholder example. They never echo the full URL, which can contain path or query secrets.
- A non-2xx response reports only the HTTP status and status text, and points to the federated credential's subject and audience as the likely cause.
- If the exchange step fails, the job fails before the agent runs. This matches the Google provider: a configured but broken identity is a visible error rather than silently dropped telemetry. Export failures after setup remain non-fatal, as they are for all OTLP export.

#### Token lifetime and refresh

Entra access tokens for app registrations typically last 60–90 minutes. Tokens for user-assigned managed identities last much longer: about 24 hours in live testing. The current Google provider acquires its token once per job and does not refresh it. Azure matches that behavior in this iteration, and each job mints its own token. A job that outlives its token gets 401 responses on later exports. Those failures are reported by the exporter diagnostics and do not fail the workflow.

Proposed follow-up, applicable to both providers:

- Persist `expires-at` alongside the token.
- In `send_otlp_span.cjs`, re-run the provider exchange when less than 5 minutes remain, using `ACTIONS_ID_TOKEN_REQUEST_URL` and `ACTIONS_ID_TOKEN_REQUEST_TOKEN`, which exist in jobs with `id-token: write`.
- Refresh only the in-process header, and mask the new token.

This follow-up needs the exporter to run in-process with access to those runner variables. It also needs a decision on whether the agent sandbox may hold OIDC-request credentials. That decision is a security review item, so it is deferred.

#### Per-signal endpoints

The exporter rewrites `/streams/Microsoft-OTLP-(Traces|Logs|Metrics)/otlp` per signal on the configured host. This sends traces and logs to their streams on the logs DCE. Azure Monitor ingests OTLP metrics on a separate host (`<dce>.<region>-1.metrics.ingest.monitor.azure.com`), through a `Custom-Metrics-*` stream that routes to an Azure Monitor Workspace. Metrics sent to the logs host are rejected.

The schema therefore adds a per-endpoint metrics URL:

- `observability.otlp.metrics-endpoint` for the string `endpoint` form.
- `metrics-url` on object and array endpoint entries.

The compiler encodes it as `metrics_url` in `GH_AW_OTLP_ENDPOINTS` and adds its host to the network allowlist. Because it receives the endpoint credentials, it must use `https://` (or `http://` to a loopback collector) for every backend. The compiler rejects other literal values, and the exporter ignores them at run time. The exporter sends the metrics signal to `metrics_url` when it is set, using it as the final URL: it does not append `/v1/metrics` or rewrite the stream, matching `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` semantics. Azure metrics URLs must therefore end in `/otlp/v1/metrics`. Headers are normalized separately for the metrics host and encoded as `metrics_headers` when they differ from the trace endpoint's (for example, a Sentry trace endpoint whose `Authorization` header is rewritten to `x-sentry-auth`). The setup step merges the workload-identity token into both. Traces and logs still use `url`. The setting is backend-neutral and applies to any split-host OTLP backend. It covers gh-aw's own metrics, not metrics emitted directly by the engine or the MCP gateway.

### Alternatives Considered

#### Alternative 1: Pre-minted bearer token in an Actions secret

This works today without code changes, but the token expires within about 90 minutes. It would need an external rotation job and storage of a credential with standing access. Rejected.

#### Alternative 2: Collector with Azure credentials (for example, the OpenTelemetry Collector with the Azure Monitor exporter)

This is robust and handles token refresh and metrics routing, but it requires users to deploy and operate infrastructure. It remains the recommended option for jobs that outlive their token and for engine or gateway metrics.

#### Alternative 3: A separate `observability.otlp.azure` block

This would avoid overloading `workload-identity`, but it would fork the configuration model and duplicate the compiler pipeline. A provider discriminator keeps one well-understood mint → exchange → setup flow.

#### Alternative 4: Duplicate the Entra logic instead of sharing it with `connector_azure_oidc.cjs`

This is simpler to inline, but it creates two copies of security-sensitive validation that could drift. Rejected in favor of the shared helper module.

### Consequences

#### Positive
- Keyless, collector-free export to Azure Monitor native OTLP, with short-lived job-scoped tokens.
- A single, tested implementation of the Entra federated exchange shared by inference connectors and OTLP export.
- Sovereign clouds are supported through `azure-cloud`.

#### Negative
- Each span-emitting job makes one extra Entra round trip.
- There is no token refresh: jobs longer than the token lifetime lose telemetry after expiry. The same limitation applies to Google.
- Split-host metrics require a second URL (`metrics-endpoint` or `metrics-url`) and an Azure Monitor Workspace destination on the DCR.
- The allowlist gains one Entra authority host.

#### Neutral
- The schema `required` list for `workload-identity` changes from `[provider, audience]` to `[provider]` with conditional rules. Existing Google configurations are unaffected.

### Security Considerations

- No secrets are stored. Trust is anchored in the federated credential's issuer (`https://token.actions.githubusercontent.com`), subject and audience. Users should use narrow subjects, such as a specific branch or environment, instead of broad wildcards.
- Grant **Monitoring Metrics Publisher** only on the target DCR, not at subscription scope.
- Tokens are masked, and requests do not follow redirects. The authority host is fixed per cloud and is never derived from user input.
- OTLP exports do not follow redirects when the endpoint has configured headers (including the workload-identity token). Both `fetch` and `curl --location` forward custom headers such as `x-sentry-auth` to the redirect target. A 3xx response is reported as a non-retried export failure. `curl` also receives `--disable` so a `.curlrc` cannot re-enable redirects.

### Test Plan

- Go:
  - `TestValidateOTLPWorkloadIdentity`, for Azure valid and error cases;
  - `TestAllowOTLPEndpointDomainsAzureWorkloadIdentity`;
  - `TestGenerateSetupStepExchangesAzureOTLPWorkloadIdentityToken`;
  - `TestExchangeOTLPAzureWorkloadIdentityScriptsInSync` and `TestGetExchangeOTLPAzureWorkloadIdentityScript`;
  - `TestInjectOTLPConfig_MultipleEndpoints`, which checks that metrics URLs are encoded and their hosts allowlisted.
- JavaScript:
  - `exchange_otlp_azure_workload_identity.test.cjs`, which covers the request shape, sovereign cloud, masking order, `expires-at`, fail-closed validation, HTTP errors, non-chained fetch errors, and malformed responses;
  - `send_otlp_span.test.cjs`, which covers `metrics_url` parsing and routing metrics to it with the Authorization header preserved;
  - the existing `connector_azure_oidc.test.cjs` and `setup_sh_file_lists.test.cjs` for the refactor.
- Manual validation, performed against a test DCE and DCR with `http/protobuf`:
  - Traces: spans from every job (setup and conclusion) and from the MCP gateway arrived in the `OTelSpans` table. The first attempt failed with HTTP 401 because the federated credential used the classic `repo:<owner>/<repo>:...` subject, while the repository emitted immutable OIDC subjects (`repo:<owner>@<owner-id>/<repo>@<repo-id>:...`). Matching the subject fixed it.
  - Metrics: with `metrics-endpoint` pointing at the metrics ingestion host and a `Custom-Metrics-Otel` stream routed to an Azure Monitor Workspace, the built-in `gh_aw.*` and `gen_ai.*` metrics from every job could be queried with PromQL.
  - Logs: with `GH_AW_OTLP_LOGS_ENABLED=true`, the conclusion job's compact session events arrived in the `OTelLogs` table through the `Microsoft-OTLP-Logs` stream (rewritten from the traces URL). They carry the run's trace ID.
  - 403: after the identity's Monitoring Metrics Publisher role was removed, the token exchange still succeeded, and every export returned HTTP 403. The exporter logged `OTLP export authorization failed: HTTP 403 Forbidden ... will not be retried` and did not retry, nothing was ingested, every job still succeeded, and the logs contained no JWTs.
  - Not exercised: token expiry mid-job. Managed-identity tokens outlast the 6-hour job limit on GitHub-hosted runners.

---

*Review and finalize before changing status from Draft to Accepted. Rename to `<PR#>-otlp-export-auth-via-azure-entra-workload-identity.md` once an upstream PR number exists.*
