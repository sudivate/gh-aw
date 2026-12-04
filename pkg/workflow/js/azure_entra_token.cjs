// @ts-check
// @safe-outputs-exempt SEC-004 — "body" references are HTTP transport payloads for OAuth token exchange, not GitHub content
/**
 * Shared Microsoft Entra ID client-credentials exchange using a GitHub Actions
 * OIDC JWT as the client assertion (workload identity federation).
 *
 * Used by the connector credential broker (connector_azure_oidc.cjs) and by the
 * OTLP Azure workload identity exchange (exchange_otlp_azure_workload_identity.cjs).
 * The compiler inlines this file ahead of the OTLP exchange script because that
 * step runs before setup copies the .cjs files onto the runner, so this file must
 * not require() other modules and must keep its exports guarded.
 */

const AZURE_ENTRA_AUTHORITY_HOSTS = Object.freeze({ public: "login.microsoftonline.com", usgovernment: "login.microsoftonline.us", china: "login.chinacloudapi.cn" });
const AZURE_ENTRA_DEFAULT_AUDIENCE = "api://AzureADTokenExchange";
const AZURE_ENTRA_UUID = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/iu;
const AZURE_ENTRA_RESOURCE_SCOPE = /^(?:(?:https|api):\/\/[A-Za-z0-9.-]+(?:\/[A-Za-z0-9._~-]+)*|[0-9a-fA-F-]{36})\/\.default$/u;

/** @param {unknown} value */
function isBoundedAzureEntraValue(value) {
  return typeof value === "string" && value.length <= 2048 && !/[\s\x00-\x1f\x7f]/u.test(value);
}

/** @param {unknown} value */
function isAzureEntraBearerToken(value) {
  return typeof value === "string" && value.length > 0 && value.length <= 64 * 1024 && /^[A-Za-z0-9._~+/-]+=*$/u.test(value);
}

/**
 * Validate the Entra token request parameters and return the authority URL and
 * form body. Returns null when any parameter is invalid; callers must fail
 * closed without echoing the inputs.
 *
 * @param {{ tenant?: string, client?: string, scope?: string, cloud?: string, assertion?: string }} params
 * @returns {{ url: string, body: URLSearchParams } | null}
 */
function buildAzureEntraTokenRequest({ tenant, client, scope, cloud = "public", assertion }) {
  if (typeof tenant !== "string" || !isBoundedAzureEntraValue(tenant) || !AZURE_ENTRA_UUID.test(tenant)) return null;
  if (typeof client !== "string" || !isBoundedAzureEntraValue(client) || !AZURE_ENTRA_UUID.test(client)) return null;
  if (typeof scope !== "string" || !isBoundedAzureEntraValue(scope) || !AZURE_ENTRA_RESOURCE_SCOPE.test(scope)) return null;
  if (!Object.hasOwn(AZURE_ENTRA_AUTHORITY_HOSTS, cloud)) return null;
  const host = AZURE_ENTRA_AUTHORITY_HOSTS[/** @type {keyof typeof AZURE_ENTRA_AUTHORITY_HOSTS} */ cloud];
  /** @type {Record<string, string>} */
  const form = {
    client_id: client,
    scope,
    grant_type: "client_credentials",
    client_assertion_type: "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
  };
  if (assertion !== undefined) form.client_assertion = assertion;
  return { url: `https://${host}/${tenant}/oauth2/v2.0/token`, body: new URLSearchParams(form) };
}

/**
 * Validate an Entra token response. Returns null when the response is not a
 * usable bearer token with a positive integral lifetime.
 *
 * @param {any} result
 * @param {(value: unknown) => boolean} [isValidBearer]
 * @returns {{ accessToken: string, expiresInSeconds: number } | null}
 */
function parseAzureEntraTokenResponse(result, isValidBearer = isAzureEntraBearerToken) {
  if (!result || typeof result !== "object") return null;
  if (!isValidBearer(result.access_token)) return null;
  if (typeof result.token_type !== "string" || result.token_type.toLowerCase() !== "bearer") return null;
  if (!["string", "number"].includes(typeof result.expires_in) || !/^[1-9][0-9]{0,8}$/u.test(String(result.expires_in))) return null;
  return { accessToken: result.access_token, expiresInSeconds: Number(result.expires_in) };
}

if (typeof module !== "undefined" && module.exports) {
  module.exports = {
    AZURE_ENTRA_AUTHORITY_HOSTS,
    AZURE_ENTRA_DEFAULT_AUDIENCE,
    AZURE_ENTRA_UUID,
    AZURE_ENTRA_RESOURCE_SCOPE,
    isBoundedAzureEntraValue,
    isAzureEntraBearerToken,
    buildAzureEntraTokenRequest,
    parseAzureEntraTokenResponse,
  };
}
