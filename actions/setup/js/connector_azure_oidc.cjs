// @ts-check
// @safe-outputs-exempt USE-001 — standalone credential transport with no dependency on safe-output handlers.
const { startBroker, runBroker, stopBroker, publishAudit, renewableToken, validBearer, brokerDebug } = require("./connector_credential_broker.cjs");
const { AZURE_ENTRA_DEFAULT_AUDIENCE, isBoundedAzureEntraValue: bounded, buildAzureEntraTokenRequest, parseAzureEntraTokenResponse } = require("./azure_entra_token.cjs");

const failure = () => new Error("Connector Azure credential unavailable; check federation, scope, and job OIDC permission");

async function fetchJSON(fetchImpl, url, init, signal) {
  const response = await fetchImpl(url, { ...init, signal, redirect: "error", credentials: "omit", cache: "no-store" });
  if (!response.ok || response.redirected || !response.body) {
    await response.body?.cancel();
    throw failure();
  }
  const chunks = [];
  let size = 0;
  for await (const chunk of response.body) {
    size += chunk.length;
    if (size > 64 * 1024) throw failure();
    chunks.push(chunk);
  }
  return JSON.parse(Buffer.concat(chunks).toString("utf8"));
}

// Only the job-side broker receives this environment. No socket request may
// specify an audience, tenant, client, scope, or upstream endpoint.
function tokenSource(env, fetchImpl = globalThis.fetch, now = Date.now, debug = brokerDebug) {
  const { GH_AW_AZURE_TENANT_ID: tenant, GH_AW_AZURE_CLIENT_ID: client, GH_AW_AZURE_SCOPE: scope, ACTIONS_ID_TOKEN_REQUEST_TOKEN: requestToken } = env;
  const cloud = env.GH_AW_AZURE_CLOUD || "public";
  const audience = env.GH_AW_AZURE_AUDIENCE || AZURE_ENTRA_DEFAULT_AUDIENCE;
  const request = buildAzureEntraTokenRequest({ tenant, client, scope, cloud });
  if (!request || !validBearer(requestToken) || !bounded(audience)) throw failure();
  let oidc;
  try {
    oidc = new URL(env.ACTIONS_ID_TOKEN_REQUEST_URL);
  } catch {
    throw failure();
  }
  if (oidc.protocol !== "https:" || oidc.username || oidc.password || oidc.hash) throw failure();
  oidc.searchParams.set("audience", audience);
  const authority = request.url;
  return renewableToken(
    async () => {
      const signal = AbortSignal.timeout(10000);
      try {
        debug("azure.assertion.start");
        const { value } = await fetchJSON(fetchImpl, oidc.href, { method: "GET", headers: { authorization: ["Bearer", requestToken].join(" ") } }, signal);
        if (!validBearer(value)) throw failure();
        debug("azure.assertion.success");
        const started = now();
        debug("azure.exchange.start");
        const exchange = buildAzureEntraTokenRequest({ tenant, client, scope, cloud, assertion: value });
        if (!exchange) throw failure();
        const result = await fetchJSON(fetchImpl, authority, { method: "POST", body: exchange.body }, signal);
        const token = parseAzureEntraTokenResponse(result, validBearer);
        if (!token) throw failure();
        debug("azure.exchange.success");
        return { value: token.accessToken, expiresAt: started + token.expiresInSeconds * 1000 };
      } catch {
        debug("azure.exchange.failed");
        // Fetch errors, response text and JSON parse diagnostics can contain credentials.
        throw failure();
      }
    },
    now,
    debug
  );
}

async function start(env) {
  tokenSource(env); // Validate before advertising a socket; do not mint on startup.
  return startBroker(__filename, env, ["ACTIONS_ID_TOKEN_REQUEST_URL", "ACTIONS_ID_TOKEN_REQUEST_TOKEN", "GH_AW_AZURE_TENANT_ID", "GH_AW_AZURE_CLIENT_ID", "GH_AW_AZURE_SCOPE", "GH_AW_AZURE_AUDIENCE", "GH_AW_AZURE_CLOUD"], true);
}

module.exports = { tokenSource, start };
if (require.main === module) {
  (async () => {
    if (process.argv[2] === "start") return start(process.env);
    if (process.argv[2] === "stop") return stopBroker(process.env);
    if (process.argv[2] === "publish") return publishAudit(process.env);
    if (process.argv[2] !== "serve" || !process.send) throw failure();
    runBroker(process.argv[3], tokenSource(process.env), Number(process.argv[4]));
  })().catch(() => {
    process.stderr.write(failure().message + "\n");
    process.exitCode = 1;
  });
}
