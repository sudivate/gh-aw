// @ts-check
// @safe-outputs-exempt SEC-004 — "body" references are HTTP transport payloads for OAuth token exchange, not GitHub content
/**
 * Exchanges a GitHub OIDC token for a Microsoft Entra ID access token using
 * workload identity federation (client-credentials grant with the GitHub JWT
 * as client assertion). The resulting token authenticates OTLP export to
 * Azure Monitor's native OTLP ingestion endpoint.
 *
 * Environment variables:
 * - GH_AW_OTLP_OIDC_TOKEN: the GitHub OIDC token minted for the federated credential audience
 * - GH_AW_OTLP_AZURE_TENANT_ID: Entra tenant ID (GUID)
 * - GH_AW_OTLP_AZURE_CLIENT_ID: app registration or user-assigned managed identity client ID (GUID)
 * - GH_AW_OTLP_AZURE_CLOUD: public (default), usgovernment, or china; selects the
 *   authority and the Azure Monitor scope (for example https://monitor.azure.com/.default)
 * - HTTPS_PROXY / ALL_PROXY (optional): when set, the request is sent through curl,
 *   which honors the proxy and NO_PROXY variables; Node fetch does not
 *
 * Sets the resulting access token as the step output "token" (masked) and the
 * absolute expiry in epoch seconds as "expires-at". Tokens, assertions and raw
 * response bodies are never logged.
 */

const AZURE_MONITOR_DOMAINS = Object.freeze({ public: "monitor.azure.com", usgovernment: "monitor.azure.us", china: "monitor.azure.cn" });
const AZURE_HOST_LABEL = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/u;
const TOKEN_REQUEST_TIMEOUT_SECONDS = 30;
const MAX_TOKEN_RESPONSE_BYTES = 64 * 1024;

function hasHTTPSProxyConfigured() {
  return Boolean(process.env.HTTPS_PROXY || process.env.https_proxy || process.env.ALL_PROXY || process.env.all_proxy);
}

/**
 * Posts the token request through curl so standard proxy variables apply.
 * The body travels over stdin so the assertion never appears in argv, curl
 * ignores any curlrc, never follows redirects, and only speaks https.
 * @param {{ url: string, body: string | URLSearchParams }} request
 * @returns {{ ok: boolean, status: number, statusText: string, json: () => Promise<any> }}
 */
function postTokenRequestViaCurl(request) {
  const result = require("child_process").spawnSync(
    "curl",
    [
      "--disable",
      "--silent",
      "--proto",
      "=https",
      "--max-time",
      String(TOKEN_REQUEST_TIMEOUT_SECONDS),
      "--max-filesize",
      String(MAX_TOKEN_RESPONSE_BYTES),
      "--write-out",
      "\n%{http_code}",
      "--request",
      "POST",
      "--header",
      "content-type: application/x-www-form-urlencoded",
      "--data-binary",
      "@-",
      request.url,
    ],
    {
      input: String(request.body),
      stdio: ["pipe", "pipe", "pipe"],
      maxBuffer: MAX_TOKEN_RESPONSE_BYTES + 64,
      timeout: (TOKEN_REQUEST_TIMEOUT_SECONDS + 5) * 1000,
    }
  );
  // curl's stderr and Node's error can describe the request; never surface them.
  if (result.error || result.status !== 0) {
    throw new Error("curl token request failed");
  }
  const output = String(result.stdout || "");
  const split = output.lastIndexOf("\n");
  const status = Number(output.slice(split + 1).trim());
  if (split < 0 || !Number.isInteger(status) || status < 100) {
    throw new Error("curl returned no HTTP status");
  }
  const text = output.slice(0, split);
  return {
    ok: status >= 200 && status < 300,
    status,
    statusText: "",
    json: async () => JSON.parse(text),
  };
}

/** @param {string} host */
function isLoopbackHost(host) {
  return ["localhost", "127.0.0.1", "[::1]", "::1"].includes(host.toLowerCase());
}

/**
 * Reports whether a URL may receive the Azure Monitor token: https to an Azure
 * Monitor ingestion host for the cloud, or a loopback collector.
 * @param {unknown} raw
 * @param {string} domain
 */
function isAllowedTokenTarget(raw, domain) {
  if (typeof raw !== "string" || !raw.trim()) return true;
  let url;
  try {
    url = new URL(raw.trim());
  } catch {
    return false;
  }
  if (url.username || url.password) return false;
  const host = url.hostname.toLowerCase();
  if (isLoopbackHost(host)) return url.protocol === "https:" || url.protocol === "http:";
  // WHATWG URL drops the default :443, so any remaining port is non-standard.
  return url.protocol === "https:" && url.port === "" && host.endsWith(`.${domain}`) && host.split(".").every(label => AZURE_HOST_LABEL.test(label));
}

/**
 * Validates every configured OTLP endpoint before a token is issued for it.
 * @param {string} domain
 */
function assertEndpointsAcceptToken(domain) {
  const raw = process.env.GH_AW_OTLP_ENDPOINTS || "";
  if (!raw) return;
  /** @type {any} */
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch {
    parsed = undefined;
  }
  // Fail closed: endpoints that cannot be inspected must not receive a token.
  if (!Array.isArray(parsed)) {
    throw new Error("Refusing Azure workload identity token exchange: GH_AW_OTLP_ENDPOINTS is not a JSON array of OTLP endpoints, so its destinations cannot be validated");
  }
  for (const [index, entry] of parsed.entries()) {
    if (!entry || typeof entry !== "object") continue;
    for (const field of ["url", "metrics_url"]) {
      if (!isAllowedTokenTarget(entry[field], domain)) {
        throw new Error(
          `Refusing Azure workload identity token exchange: OTLP endpoint ${index + 1} ${field.replace("_", "-")} must be an https:// Azure Monitor ingestion URL on the default port ending in .${domain} (or a localhost collector)`
        );
      }
    }
  }
}

/**
 * The compiler inlines azure_entra_token.cjs ahead of this script and publishes
 * its helpers on globalThis because the step runs before setup copies files.
 */
function loadAzureEntraHelpers() {
  /** @type {any} */
  const inline = /** @type {any} */ globalThis.__ghAwAzureEntraToken;
  return inline || require("./azure_entra_token.cjs");
}

/** @param {unknown} value */
function maskSecret(value) {
  core.setSecret(String(value));
}

async function main() {
  const entra = loadAzureEntraHelpers();
  const oidcToken = process.env.GH_AW_OTLP_OIDC_TOKEN;
  if (!oidcToken) {
    throw new Error("Missing GitHub OIDC token for Azure workload identity token exchange");
  }
  maskSecret(oidcToken);

  const cloud = (process.env.GH_AW_OTLP_AZURE_CLOUD || "public").trim().toLowerCase();
  const domain = Object.hasOwn(AZURE_MONITOR_DOMAINS, cloud) ? AZURE_MONITOR_DOMAINS[/** @type {keyof typeof AZURE_MONITOR_DOMAINS} */ cloud] : "";
  if (!domain) {
    throw new Error("Invalid Azure workload identity configuration. azure-cloud must be public, usgovernment, or china");
  }
  const scope = `https://${domain}/.default`;
  assertEndpointsAcceptToken(domain);

  const request = entra.buildAzureEntraTokenRequest({
    tenant: (process.env.GH_AW_OTLP_AZURE_TENANT_ID || "").trim(),
    client: (process.env.GH_AW_OTLP_AZURE_CLIENT_ID || "").trim(),
    scope,
    cloud,
    assertion: oidcToken,
  });
  if (!request) {
    throw new Error("Invalid Azure workload identity configuration. Verify observability.otlp.workload-identity.azure-tenant-id and azure-client-id are GUIDs and azure-cloud is public, usgovernment, or china");
  }

  const started = Date.now();
  let response;
  try {
    response = hasHTTPSProxyConfigured()
      ? postTokenRequestViaCurl(request)
      : await fetch(request.url, {
          method: "POST",
          headers: { "content-type": "application/x-www-form-urlencoded" },
          body: request.body,
          redirect: "error",
          credentials: "omit",
          cache: "no-store",
          signal: AbortSignal.timeout(TOKEN_REQUEST_TIMEOUT_SECONDS * 1000),
        });
  } catch {
    // Fetch diagnostics can echo request data; never chain them.
    throw new Error("Azure workload identity token exchange request failed");
  }
  if (response.redirected) {
    throw new Error("Azure workload identity token exchange refused a redirected response");
  }
  if (!response.ok) {
    throw new Error(
      `Azure workload identity token exchange failed with HTTP ${response.status}${response.statusText ? ` ${response.statusText}` : ""}. Verify the federated credential on observability.otlp.workload-identity.azure-client-id trusts this repository's OIDC subject and audience`
    );
  }

  /** @type {any} */
  let payload;
  try {
    payload = await response.json();
  } catch {
    throw new Error("Failed to parse Azure workload identity token exchange response");
  }
  const token = entra.parseAzureEntraTokenResponse(payload);
  if (!token) {
    throw new Error("Azure workload identity token exchange returned no usable access token");
  }
  maskSecret(token.accessToken);

  const expiresAt = Math.floor(started / 1000) + token.expiresInSeconds;
  core.info(`Acquired Azure workload identity token for OTLP export (expires in ${Math.floor(token.expiresInSeconds / 60)} minutes)`);
  core.setOutput("token", token.accessToken);
  core.setOutput("expires-at", String(expiresAt));
  return token.accessToken;
}

if (typeof module !== "undefined" && module.exports) {
  module.exports = { main };
}
