// @ts-check
"use strict";

/**
 * Microsoft Agent 365 direct OpenTelemetry support.
 *
 * Agent 365 accepts OTLP/HTTP+JSON traces only, with every attribute value
 * string-encoded and every span carrying an Agent 365 operation name and
 * run-wide attributes. Spans are shaped here, only for the copy that is sent
 * to an Agent 365 route, so other collectors keep the standard gh-aw spans.
 * https://learn.microsoft.com/microsoft-agent-365/developer/direct-open-telemetry-integration
 */

/** Agent 365 traces route (S2S and delegated). Paths are matched without the query string. */
const AGENT365_TRACES_ROUTE = /^https:\/\/agent365\.svc\.cloud\.microsoft(?::443)?\/observability(?:Service)?\/tenants\/([^/]+)\/otlp\/agents\/([^/]+)\/traces$/i;

/** Agent 365 rejects request bodies over 1 MB. */
const AGENT365_MAX_BODY_BYTES = 1024 * 1024;

const AGENT365_CHANNEL = "github-actions";

/**
 * Agent 365 requires a caller IP; workflow runs have none, so use the
 * documented stable placeholder for autonomous triggers.
 */
const AGENT365_CLIENT_ADDRESS = "0.0.0.0";

const UUID = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i;

const AGENT365_AGENT_OUTPUT_PATH = "/tmp/gh-aw/agent_output.json";

/** Keeps the output_messages span well under the 1 MB request limit. */
const AGENT365_OUTPUT_ITEM_MAX_CHARS = 32 * 1024;
const AGENT365_OUTPUT_TOTAL_MAX_CHARS = 256 * 1024;

/**
 * @returns {unknown[]}
 */
function readAgentOutputItems() {
  try {
    const parsed = JSON.parse(require("fs").readFileSync(AGENT365_AGENT_OUTPUT_PATH, "utf8"));
    return Array.isArray(parsed?.items) ? parsed.items : [];
  } catch {
    return [];
  }
}

/**
 * Render safe-output items as Agent 365 assistant messages: one message per
 * item, with its type on the first line and each field on its own line.
 * @param {unknown[]} items
 * @returns {string} JSON-encoded gen_ai.output.messages value, or "" when there is nothing to send.
 */
function agent365OutputMessages(items) {
  /** @type {{ role: string, content: string }[]} */
  const messages = [];
  let total = 0;
  for (const item of items) {
    if (!item || typeof item !== "object" || Array.isArray(item)) continue;
    const { type, ...fields } = /** @type {Record<string, unknown>} */ item;
    const lines = [String(type || "output")];
    for (const [key, value] of Object.entries(fields)) {
      if (value === undefined || value === null || value === "") continue;
      lines.push(`${key}: ${typeof value === "string" ? value : JSON.stringify(value)}`);
    }
    let content = lines.join("\n");
    if (content.length > AGENT365_OUTPUT_ITEM_MAX_CHARS) content = content.slice(0, AGENT365_OUTPUT_ITEM_MAX_CHARS) + "…[truncated]";
    if (total + content.length > AGENT365_OUTPUT_TOTAL_MAX_CHARS) break;
    total += content.length;
    messages.push({ role: "assistant", content });
  }
  return messages.length ? JSON.stringify(messages) : "";
}

/**
 * @param {string} base - Endpoint without query string or fragment.
 * @returns {{ tenantId: string, agentId: string } | null}
 */
function parseAgent365Route(base) {
  const match = AGENT365_TRACES_ROUTE.exec(base);
  if (!match) return null;
  try {
    return { tenantId: decodeURIComponent(match[1]), agentId: decodeURIComponent(match[2]) };
  } catch {
    return null;
  }
}

/**
 * Agent 365 requires `api-version=1`.
 * @param {string} endpoint
 * @returns {string}
 */
function withAgent365APIVersion(endpoint) {
  const url = new URL(endpoint);
  url.hash = "";
  url.searchParams.set("api-version", "1");
  return url.toString();
}

/**
 * Convert an OTLP AnyValue to the string Agent 365 expects.
 * @param {any} value
 * @returns {string | undefined}
 */
function anyValueToString(value) {
  if (!value || typeof value !== "object") return undefined;
  if (typeof value.stringValue === "string") return value.stringValue;
  if (value.intValue !== undefined) return String(value.intValue);
  if (value.doubleValue !== undefined) return String(value.doubleValue);
  if (value.boolValue !== undefined) return String(value.boolValue);
  if (value.arrayValue && Array.isArray(value.arrayValue.values)) return JSON.stringify(value.arrayValue.values.map(anyValueToString).filter(v => v !== undefined));
  if (value.kvlistValue && Array.isArray(value.kvlistValue.values)) {
    return JSON.stringify(Object.fromEntries(value.kvlistValue.values.filter(kv => kv && typeof kv.key === "string").map(kv => [kv.key, anyValueToString(kv.value) ?? ""])));
  }
  return undefined;
}

/**
 * @param {any[] | undefined} attributes
 * @returns {Map<string, string>}
 */
function toStringAttributes(attributes) {
  /** @type {Map<string, string>} */
  const result = new Map();
  for (const attr of Array.isArray(attributes) ? attributes : []) {
    if (!attr || typeof attr.key !== "string") continue;
    const value = anyValueToString(attr.value);
    if (value !== undefined) result.set(attr.key, value);
  }
  return result;
}

/**
 * @param {Map<string, string>} attrs
 * @returns {{ key: string, value: { stringValue: string } }[]}
 */
function fromStringAttributes(attrs) {
  return [...attrs].map(([key, value]) => ({ key, value: { stringValue: value } }));
}

/**
 * Map a gh-aw span to an Agent 365 operation. The run's root span (the first
 * job's setup span) is the single `invoke_agent`; LLM and agent spans become
 * `chat`; tool spans become `execute_tool`. Other spans are not accepted by
 * Agent 365 and are omitted.
 *
 * gh-aw stamps the model on every job's spans, so a gh-aw span is an inference
 * call only when it is the agent job's own span, not a job conclusion span;
 * otherwise each job would add a duplicate Agent 365 inference record.
 * @param {any} span
 * @param {Map<string, string>} attrs
 * @returns {"invoke_agent" | "chat" | "execute_tool" | null}
 */
function agent365Operation(span, attrs) {
  if (!span.parentSpanId) return "invoke_agent";
  const op = (attrs.get("gen_ai.operation.name") || "").toLowerCase();
  if (op === "execute_tool" || attrs.has("gen_ai.tool.name")) return "execute_tool";
  if (op !== "chat" && op !== "invoke_agent" && !attrs.has("gen_ai.request.model")) return null;
  const job = attrs.get("gh-aw.job.name");
  if (job !== undefined && (job !== "agent" || String(span.name || "").endsWith(".conclusion"))) return null;
  return "chat";
}

/**
 * @param {NodeJS.ProcessEnv} env
 * @returns {string}
 */
function agent365ServerAddress(env) {
  try {
    return new URL(env.GITHUB_SERVER_URL || "https://github.com").hostname || "github.com";
  } catch {
    return "github.com";
  }
}

/**
 * @param {{ tenantId: string, agentId: string }} route
 * @param {NodeJS.ProcessEnv} env
 * @returns {Map<string, string>}
 */
function agent365RunAttributes(route, env) {
  /** @type {Map<string, string>} */
  const attrs = new Map();
  const set = (/** @type {string} */ key, /** @type {string | undefined} */ value) => {
    if (typeof value === "string" && value.trim()) attrs.set(key, value.trim());
  };
  set("microsoft.tenant.id", route.tenantId);
  set("gen_ai.agent.id", route.agentId);
  set("gen_ai.agent.name", env.GH_AW_INFO_WORKFLOW_NAME || env.GITHUB_WORKFLOW);
  set("microsoft.a365.agent.blueprint.id", env.GH_AW_OTLP_AGENT365_BLUEPRINT_ID);
  set("gen_ai.conversation.id", env.GITHUB_RUN_ID);
  set("microsoft.session.id", env.GITHUB_RUN_ID ? `${env.GITHUB_RUN_ID}-${env.GITHUB_RUN_ATTEMPT || "1"}` : undefined);
  set("microsoft.channel.name", AGENT365_CHANNEL);
  set("microsoft.channel.link", env.GITHUB_REPOSITORY && env.GITHUB_RUN_ID ? `${env.GITHUB_SERVER_URL || "https://github.com"}/${env.GITHUB_REPOSITORY}/actions/runs/${env.GITHUB_RUN_ID}` : undefined);
  const userId = (env.GH_AW_OTLP_AGENT365_USER_ID || "").trim();
  set("user.id", UUID.test(userId) ? userId : undefined);
  set("client.address", AGENT365_CLIENT_ADDRESS);
  return attrs;
}

/**
 * Shape an OTLP trace payload for Agent 365: keep only spans that map to an
 * Agent 365 operation, stamp the run-wide attributes (route tenant and agent
 * are authoritative), string-encode every attribute and split the request so
 * each body stays within 1 MB.
 * @param {any} payload - Sanitized OTLP JSON trace payload.
 * @param {{ tenantId: string, agentId: string }} route
 * @param {NodeJS.ProcessEnv} [env]
 * @param {() => unknown[]} [readOutputItems] - Safe-output items; read only when GH_AW_OTLP_AGENT365_OUTPUT_MESSAGES is "true".
 * @returns {{ bodies: string[], dropped: number, oversized: number, operations: Record<string, number> }}
 */
function shapeAgent365Payload(payload, route, env = process.env, readOutputItems = readAgentOutputItems) {
  const runAttrs = agent365RunAttributes(route, env);
  const serverAddress = agent365ServerAddress(env);
  let outputMessagesPending = env.GH_AW_OTLP_AGENT365_OUTPUT_MESSAGES === "true";
  /** @type {{ resource: any, scope: any, span: any }[]} */
  const kept = [];
  let dropped = 0;
  for (const rs of Array.isArray(payload?.resourceSpans) ? payload.resourceSpans : []) {
    const resource = { attributes: fromStringAttributes(toStringAttributes(rs?.resource?.attributes)) };
    for (const ss of Array.isArray(rs?.scopeSpans) ? rs.scopeSpans : []) {
      const scope = ss?.scope && typeof ss.scope === "object" ? { name: String(ss.scope.name || "gh-aw"), ...(ss.scope.version ? { version: String(ss.scope.version) } : {}) } : { name: "gh-aw" };
      for (const span of Array.isArray(ss?.spans) ? ss.spans : []) {
        if (!span || typeof span !== "object") continue;
        const attrs = toStringAttributes(span.attributes);
        const op = agent365Operation(span, attrs);
        if (!op) {
          dropped++;
          continue;
        }
        for (const [key, value] of runAttrs) attrs.set(key, value);
        attrs.set("gen_ai.operation.name", op);
        if (!attrs.has("server.address")) attrs.set("server.address", serverAddress);
        if (!attrs.has("server.port")) attrs.set("server.port", "443");
        /** @type {any} */
        const shaped = {
          traceId: String(span.traceId || "").toLowerCase(),
          spanId: String(span.spanId || "").toLowerCase(),
          ...(span.parentSpanId ? { parentSpanId: String(span.parentSpanId).toLowerCase() } : {}),
          name: String(span.name || op),
          kind: Number.isInteger(span.kind) ? span.kind : 1,
          startTimeUnixNano: String(span.startTimeUnixNano ?? "0"),
          endTimeUnixNano: String(span.endTimeUnixNano ?? span.startTimeUnixNano ?? "0"),
          attributes: fromStringAttributes(attrs),
          ...(span.status && typeof span.status === "object"
            ? { status: { code: Number.isInteger(span.status.code) ? span.status.code : 0, ...(typeof span.status.message === "string" && span.status.message ? { message: span.status.message } : {}) } }
            : {}),
        };
        kept.push({ resource, scope, span: shaped });
        // The agent job's chat span marks the end of the agent's work; its
        // safe outputs become one output_messages span under the same parent.
        if (op === "chat" && outputMessagesPending && shaped.parentSpanId) {
          outputMessagesPending = false;
          const messages = agent365OutputMessages(readOutputItems());
          if (messages) {
            const outAttrs = new Map(runAttrs);
            outAttrs.set("gen_ai.operation.name", "output_messages");
            outAttrs.set("gen_ai.output.messages", messages);
            outAttrs.set("server.address", attrs.get("server.address") || serverAddress);
            outAttrs.set("server.port", attrs.get("server.port") || "443");
            kept.push({
              resource,
              scope,
              span: {
                traceId: shaped.traceId,
                spanId: require("crypto").createHash("sha256").update(`${shaped.spanId}:output_messages`).digest("hex").slice(0, 16),
                parentSpanId: shaped.parentSpanId,
                name: "output_messages",
                kind: 1,
                startTimeUnixNano: shaped.endTimeUnixNano,
                endTimeUnixNano: shaped.endTimeUnixNano,
                attributes: fromStringAttributes(outAttrs),
                status: { code: 1 },
              },
            });
          }
        }
      }
    }
  }

  /** @type {string[]} */
  const bodies = [];
  let oversized = 0;
  /** @type {typeof kept} */
  let batch = [];
  const encode = (/** @type {typeof kept} */ items) =>
    JSON.stringify({
      resourceSpans: items.map(item => ({ resource: item.resource, scopeSpans: [{ scope: item.scope, spans: [item.span] }] })),
    });
  for (const item of kept) {
    if (Buffer.byteLength(encode([item])) > AGENT365_MAX_BODY_BYTES) {
      oversized++;
      continue;
    }
    if (batch.length && Buffer.byteLength(encode([...batch, item])) > AGENT365_MAX_BODY_BYTES) {
      bodies.push(encode(batch));
      batch = [];
    }
    batch.push(item);
  }
  if (batch.length) bodies.push(encode(batch));
  /** @type {Record<string, number>} */
  const operations = {};
  for (const item of kept) {
    const op = item.span.attributes.find((/** @type {any} */ a) => a.key === "gen_ai.operation.name")?.value.stringValue;
    operations[op] = (operations[op] || 0) + 1;
  }
  return { bodies, dropped, oversized, operations };
}

const SAFE_REASON = /^[A-Za-z0-9_.-]{1,64}$/;

/**
 * Inspect the Agent 365 `results[]` routing report. A 200 OK is not proof of
 * ingestion: every span must be `sent` to at least one destination and none
 * may be `rejected`. Only service-defined reason codes are echoed.
 * @param {Buffer} bytes
 * @returns {{ reason: string, error: boolean }}
 */
function inspectAgent365Results(bytes) {
  let response;
  try {
    response = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
  } catch {
    return { reason: "Agent 365 response could not be parsed; ingestion unknown.", error: true };
  }
  const results = response && typeof response === "object" && Array.isArray(response.results) ? response.results : null;
  if (!results) return { reason: "Agent 365 response has no results; ingestion unknown.", error: true };
  /** @type {Set<string>} */
  const reasons = new Set();
  let rejected = 0;
  let unrouted = 0;
  for (const result of results) {
    const sinks = result && typeof result.sinks === "object" && result.sinks ? Object.values(result.sinks) : [];
    let sent = false;
    for (const sink of sinks) {
      if (!sink || typeof sink !== "object") continue;
      if (sink.status === "sent") sent = true;
      else if (sink.status === "rejected") {
        rejected++;
        reasons.add(typeof sink.reason === "string" && SAFE_REASON.test(sink.reason) ? sink.reason : "withheld");
      }
    }
    if (!sent) unrouted++;
  }
  if (rejected || unrouted) {
    const why = reasons.size ? ` reason=${[...reasons].sort().join(",")}` : "";
    return { reason: `Agent 365 did not route all spans: rejected=${rejected} unrouted_spans=${unrouted}${why}. Check the tenant's Agent 365 license and agent registration.`, error: true };
  }
  return { reason: "", error: false };
}

module.exports = { AGENT365_TRACES_ROUTE, AGENT365_MAX_BODY_BYTES, parseAgent365Route, withAgent365APIVersion, shapeAgent365Payload, inspectAgent365Results };
