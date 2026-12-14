// @ts-check
// @safe-outputs-exempt SEC-004 — body is an OAuth token exchange payload, not GitHub content.
/**
 * Exchange a GitHub OIDC assertion for an Azure Monitor ingestion token.
 *
 * GH_AW_OTLP_AZURE_TENANT_ID and GH_AW_OTLP_AZURE_CLIENT_ID are Entra UUIDs.
 * GH_AW_OTLP_AZURE_CLOUD defaults to public and determines the Monitor scope.
 * GH_AW_OTLP_WIF_AUDIENCE defaults to api://AzureADTokenExchange.
 * GH_AW_OTLP_AZURE_TARGET selects a preset that pins both the ingestion host and
 * the token scope: azure-monitor (default) or agent365.
 * GH_AW_OTLP_AZURE_AGENT_ID (agent365 only) is an Entra Agent ID agent identity;
 * the client ID is then its blueprint and the agent ID is the URL {agentId}.
 * GH_AW_OTLP_ENDPOINTS must contain only approved destinations.
 */

const CLOUDS = {
  public: { authority: "login.microsoftonline.com", monitor: "monitor.azure.com" },
  usgovernment: { authority: "login.microsoftonline.us", monitor: "monitor.azure.us" },
  china: { authority: "login.chinacloudapi.cn", monitor: "monitor.azure.cn" },
};
// Agent 365 observability S2S ingestion route and Entra resource, as documented in
// https://learn.microsoft.com/microsoft-agent-365/developer/direct-open-telemetry-integration
// Agent 365 is available only in the public cloud.
const AGENT365 = {
  host: "agent365.svc.cloud.microsoft",
  scope: "9b975845-388f-4429-889e-eab1ef63949c/.default",
  path: /^\/observabilityService\/tenants\/([^/]+)\/otlp\/agents\/([^/]+)\/traces$/u,
};
const DEFAULT_AUDIENCE = "api://AzureADTokenExchange";
const UUID = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/iu;
const BEARER = /^[A-Za-z0-9._~+/-]+=*$/u;
const childProcess = require("node:child_process");
let label = "Azure Monitor";
const failure = reason => new Error(`${label} workload identity unavailable: ${reason}`);
const validToken = value => typeof value === "string" && value.length > 0 && value.length <= 16384 && BEARER.test(value);

/** @param {unknown} value @param {string} monitor @param {string} setting @param {{ tenant: string, client: string } | null} [agent365] */
function validateEndpoint(value, monitor, setting, agent365 = null) {
  const kind = agent365 ? "Agent 365 traces URL for the configured tenant and client" : "Azure Monitor ingestion URL";
  const invalid = () => failure(`${setting} must be an HTTPS ${kind} or HTTP(S) loopback URL`);
  if (typeof value !== "string" || value.length > 8192 || /[\s\\#\x00-\x1f\x7f]/u.test(value)) throw invalid();
  let url;
  try {
    url = new URL(value);
  } catch {
    throw invalid();
  }
  if (url.username || url.password || url.hash) throw invalid();
  // Do not accept URL parser aliases such as 127.1, hexadecimal IPs, or empty
  // userinfo: the original authority must spell out the permitted host.
  const authority = value.match(/^https?:\/\/([^/?#]+)/iu)?.[1];
  if (!authority || authority.includes("@")) throw invalid();
  const loopback = /^(?:localhost|127\.0\.0\.1|\[::1\])(?::[0-9]+)?$/iu.test(authority);
  if (loopback && (url.protocol === "http:" || url.protocol === "https:")) return;
  if (agent365) {
    const ids = url.protocol === "https:" && !url.port && url.hostname === AGENT365.host && /^[a-z0-9.-]+(?::443)?$/iu.test(authority) ? AGENT365.path.exec(url.pathname) : null;
    if (!ids || ids[1].toLowerCase() !== agent365.tenant.toLowerCase() || ids[2].toLowerCase() !== agent365.client.toLowerCase()) throw invalid();
    return;
  }
  const suffix = `.ingest.${monitor}`;
  if (url.protocol !== "https:" || url.port || !url.hostname.endsWith(suffix)) throw invalid();
  const prefix = url.hostname.slice(0, -suffix.length);
  if (!prefix || !prefix.split(".").every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/u.test(label))) throw invalid();
  if (!/^[a-z0-9.-]+(?::443)?$/iu.test(authority)) throw invalid();
}

function azureLogsURL(endpoint) {
  const query = endpoint.indexOf("?");
  const base = (query < 0 ? endpoint : endpoint.slice(0, query)).replace(/\/+$/, "").replace(/\/v1\/(?:traces|logs|metrics)$/, "");
  const suffix = query < 0 ? "" : endpoint.slice(query);
  if (!/\/streams\/Microsoft-OTLP-(?:Traces|Logs|Metrics)\/otlp$/.test(base)) return null;
  return base.replace(/\/streams\/Microsoft-OTLP-(?:Traces|Logs|Metrics)\/otlp$/, "/streams/Microsoft-OTLP-Logs/otlp/v1/logs") + suffix;
}

function configuration(env) {
  const target = (env.GH_AW_OTLP_AZURE_TARGET || "").trim().toLowerCase() || "azure-monitor";
  label = target === "agent365" ? "Agent 365" : "Azure Monitor";
  if (target !== "azure-monitor" && target !== "agent365") throw failure("GH_AW_OTLP_AZURE_TARGET must be azure-monitor or agent365");
  const cloud = (env.GH_AW_OTLP_AZURE_CLOUD || "").trim().toLowerCase() || "public";
  if (!Object.hasOwn(CLOUDS, cloud)) throw failure("GH_AW_OTLP_AZURE_CLOUD must be public, usgovernment, or china");
  if (target === "agent365" && cloud !== "public") throw failure("GH_AW_OTLP_AZURE_CLOUD must be public for agent365");
  const { authority, monitor } = CLOUDS[cloud];
  const tenant = env.GH_AW_OTLP_AZURE_TENANT_ID;
  const client = env.GH_AW_OTLP_AZURE_CLIENT_ID;
  // Optional Entra Agent ID: the client is an agent identity blueprint and the
  // token is issued to this agent identity, which must be the URL {agentId}.
  const agent = (env.GH_AW_OTLP_AZURE_AGENT_ID || "").trim();
  if (agent && target !== "agent365") throw failure("GH_AW_OTLP_AZURE_AGENT_ID requires the agent365 target");
  if (agent && (!UUID.test(agent) || agent.toLowerCase() === String(client || "").toLowerCase())) throw failure("GH_AW_OTLP_AZURE_AGENT_ID must be a UUID that differs from the client ID");
  const scope = target === "agent365" ? AGENT365.scope : `https://${monitor}/.default`;
  const agent365 = target === "agent365" ? { tenant: String(tenant || ""), client: agent || String(client || "") } : null;
  /** @param {unknown} value @param {string} setting */
  const check = (value, setting) => validateEndpoint(value, monitor, setting, agent365);
  const audience = env.GH_AW_OTLP_WIF_AUDIENCE || DEFAULT_AUDIENCE;
  const ignoreMissing = (env.GH_AW_OTLP_IF_MISSING || "").trim().toLowerCase() === "ignore";
  let endpoints;
  try {
    endpoints = JSON.parse(env.GH_AW_OTLP_ENDPOINTS || (ignoreMissing ? "[]" : ""));
  } catch {
    throw failure("GH_AW_OTLP_ENDPOINTS must be a JSON array");
  }
  if (!Array.isArray(endpoints)) throw failure("GH_AW_OTLP_ENDPOINTS must be a JSON array");
  const configured = [];
  for (const [index, endpoint] of endpoints.entries()) {
    const setting = `GH_AW_OTLP_ENDPOINTS[${index}]`;
    if (!endpoint || typeof endpoint !== "object" || Array.isArray(endpoint)) throw failure(`${setting} must be an object`);
    const missing = typeof endpoint.url === "string" && !endpoint.url.trim();
    // Agent 365 ingests traces only, so a separate metrics destination is never approved.
    if (agent365 && Object.hasOwn(endpoint, "metrics_url") && endpoint.metrics_url !== "") throw failure(`${setting}.metrics_url is not supported by agent365`);
    if (missing && ignoreMissing) {
      if (Object.hasOwn(endpoint, "metrics_url") && endpoint.metrics_url !== "") check(endpoint.metrics_url, `${setting}.metrics_url`);
      continue;
    }
    check(endpoint.url, `${setting}.url`);
    if (Object.hasOwn(endpoint, "metrics_url") && endpoint.metrics_url !== "") check(endpoint.metrics_url, `${setting}.metrics_url`);
    configured.push(endpoint);
  }
  /** @type {Array<[string, string[]]>} */
  const overrides = [
    ["OTEL_EXPORTER_OTLP_ENDPOINT", configured.slice(0, 1).map(endpoint => endpoint.url)],
    ["OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", configured.map(endpoint => endpoint.url)],
    ["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", configured.flatMap(endpoint => [endpoint.url, azureLogsURL(endpoint.url)])],
    ["OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", configured.flatMap(endpoint => [endpoint.url, endpoint.metrics_url])],
    ["GH_AW_OTLP_METRICS_ENDPOINT", configured.flatMap(endpoint => [endpoint.url, endpoint.metrics_url])],
  ];
  for (const [name, allowed] of overrides) {
    const value = env[name];
    if (!value) continue;
    check(value, name);
    if (!allowed.includes(value)) throw failure(`${name} does not match a configured destination`);
  }
  if (configured.length === 0) {
    if (ignoreMissing) return null;
    throw failure("GH_AW_OTLP_ENDPOINTS has no destination");
  }
  if (!UUID.test(tenant || "")) throw failure("GH_AW_OTLP_AZURE_TENANT_ID must be a UUID");
  if (!UUID.test(client || "")) throw failure("GH_AW_OTLP_AZURE_CLIENT_ID must be a UUID");
  if (audience.length > 2048 || /[\s\x00-\x1f\x7f]/u.test(audience)) throw failure("GH_AW_OTLP_WIF_AUDIENCE is invalid");
  return { authority, tenant, client, agent, scope, audience };
}

async function exchange(url, body) {
  if (process.env.HTTPS_PROXY || process.env.https_proxy || process.env.ALL_PROXY || process.env.all_proxy) {
    // curl honors NO_PROXY and reads credentials only from stdin. Never load curlrc or follow redirects.
    const result = childProcess.spawnSync(
      "curl",
      [
        "--disable",
        "--silent",
        "--show-error",
        "--proto",
        "=https",
        "--max-time",
        "30",
        "--max-filesize",
        "65536",
        "--request",
        "POST",
        "--header",
        "Content-Type: application/x-www-form-urlencoded",
        "--data-binary",
        "@-",
        "--write-out",
        "\n%{http_code}",
        "--",
        url,
      ],
      {
        input: body.toString(),
        encoding: "utf8",
        maxBuffer: 65536 + 4,
        timeout: 31_000,
      }
    );
    if (result.error || result.status !== 0 || !/\n[1-5]\d{2}$/.test(result.stdout || "")) throw failure("Entra request failed; check connectivity and proxy settings");
    const status = Number(result.stdout.slice(-3));
    if (status < 200 || status >= 300) throw failure(`Entra returned HTTP ${status}`);
    const responseBody = result.stdout.slice(0, -4);
    if (Buffer.byteLength(responseBody) > 65536) throw failure("Entra response exceeded the size limit");
    return responseBody;
  }
  let response;
  try {
    response = await fetch(url, { method: "POST", body, redirect: "error", credentials: "omit", cache: "no-store", signal: AbortSignal.timeout(30_000) });
  } catch {
    throw failure("Entra request failed; check connectivity and proxy settings");
  }
  if (response.redirected) throw failure("Entra redirect refused");
  if (!response.ok) throw failure(`Entra returned HTTP ${Number.isInteger(response.status) && response.status >= 100 && response.status <= 599 ? response.status : "error"}`);
  if (!response.body) throw failure("Entra response body is missing");
  const chunks = [];
  let size = 0;
  try {
    for await (const chunk of response.body) {
      size += chunk.length;
      if (size > 65536) throw failure("Entra response exceeded the size limit");
      chunks.push(chunk);
    }
  } catch (error) {
    if (size > 65536) throw failure("Entra response exceeded the size limit");
    throw failure("Entra response could not be read");
  }
  return Buffer.concat(chunks).toString("utf8");
}

async function main() {
  const config = configuration(process.env);
  if (!config) return;
  const { authority, tenant, client, agent, scope, audience } = config;
  let assertion;
  try {
    assertion = await core.getIDToken(audience);
  } catch {
    throw failure("GitHub OIDC assertion request failed; check federation and job id-token permission");
  }
  if (!validToken(assertion)) throw failure("GitHub OIDC assertion is invalid");
  core.setSecret(assertion);

  /** @param {string} clientID @param {string} resource @param {string} clientAssertion @param {Record<string, string>} [extra] */
  const grant = async (clientID, resource, clientAssertion, extra = {}) => {
    const body = new URLSearchParams({
      client_id: clientID,
      scope: resource,
      grant_type: "client_credentials",
      client_assertion_type: "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
      client_assertion: clientAssertion,
      ...extra,
    });
    const responseBody = await exchange(`https://${authority}/${tenant}/oauth2/v2.0/token`, body);
    let result;
    try {
      result = JSON.parse(responseBody);
    } catch {
      throw failure("Entra response is not valid JSON");
    }
    if (!validToken(result?.access_token)) throw failure("Entra response has an invalid access token");
    core.setSecret(result.access_token);
    if (typeof result.token_type !== "string" || result.token_type.toLowerCase() !== "bearer") throw failure("Entra response has an invalid token type");
    return result.access_token;
  };

  // Entra Agent ID: the blueprint exchanges the GitHub assertion for a token
  // scoped to the agent identity (fmi_path), which then requests the resource.
  const token = agent ? await grant(agent, scope, await grant(client, "api://AzureADTokenExchange/.default", assertion, { fmi_path: agent })) : await grant(client, scope, assertion);
  core.setOutput("token", token);
  return token;
}

if (typeof module !== "undefined" && module.exports) {
  module.exports = { main, exchange };
}
