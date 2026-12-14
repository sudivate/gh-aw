// @ts-check
import { describe, it, expect } from "vitest";
import { createRequire } from "module";

const require = createRequire(import.meta.url);
const { parseAgent365Route, withAgent365APIVersion, shapeAgent365Payload, inspectAgent365Results, AGENT365_MAX_BODY_BYTES } = require("./otlp_agent365.cjs");

const route = { tenantId: "tenant-a", agentId: "agent-a" };
const env = { GITHUB_RUN_ID: "42", GITHUB_RUN_ATTEMPT: "2", GITHUB_REPOSITORY: "o/r", GH_AW_INFO_WORKFLOW_NAME: "Daily", GH_AW_OTLP_AGENT365_BLUEPRINT_ID: "bp" };

/** @param {any[]} spans */
const payload = spans => ({ resourceSpans: [{ resource: { attributes: [{ key: "service.name", value: { stringValue: "gh-aw" } }] }, scopeSpans: [{ scope: { name: "gh-aw" }, spans }] }] });
/** @param {string} id @param {string} [parent] @param {any[]} [attributes] */
const span = (id, parent, attributes = []) => ({ traceId: "A".repeat(32), spanId: id, ...(parent ? { parentSpanId: parent } : {}), name: id, kind: 1, startTimeUnixNano: 1, endTimeUnixNano: "2", status: { code: 1 }, attributes });
/** @param {string} body */
const spansOf = body => JSON.parse(body).resourceSpans.flatMap(/** @param {any} rs */ rs => rs.scopeSpans.flatMap(/** @param {any} ss */ ss => ss.spans));
/** @param {any} s */
const attrsOf = s => Object.fromEntries(s.attributes.map(/** @param {any} a */ a => [a.key, a.value]));

describe("parseAgent365Route", () => {
  it("extracts tenant and agent from S2S and delegated routes only", () => {
    expect(parseAgent365Route("https://agent365.svc.cloud.microsoft/observabilityService/tenants/t1/otlp/agents/a1/traces")).toEqual({ tenantId: "t1", agentId: "a1" });
    expect(parseAgent365Route("https://agent365.svc.cloud.microsoft/observability/tenants/t1/otlp/agents/a1/traces")).toEqual({ tenantId: "t1", agentId: "a1" });
    expect(parseAgent365Route("https://agent365.svc.cloud.microsoft.example/observabilityService/tenants/t1/otlp/agents/a1/traces")).toBeNull();
  });

  it("forces api-version=1", () => {
    expect(withAgent365APIVersion("https://agent365.svc.cloud.microsoft/x/traces?api-version=2#f")).toBe("https://agent365.svc.cloud.microsoft/x/traces?api-version=1");
  });
});

describe("shapeAgent365Payload", () => {
  it("maps operations, drops unsupported spans and stamps authoritative run attributes", () => {
    const input = payload([
      span("1111111111111111", undefined, [
        { key: "microsoft.tenant.id", value: { stringValue: "spoofed" } },
        { key: "gh-aw.count", value: { intValue: 3 } },
      ]),
      span("2222222222222222", "1111111111111111", [
        { key: "gen_ai.operation.name", value: { stringValue: "invoke_agent" } },
        { key: "gen_ai.request.model", value: { stringValue: "m" } },
      ]),
      span("3333333333333333", "1111111111111111", [
        { key: "gen_ai.tool.name", value: { stringValue: "t" } },
        { key: "ok", value: { boolValue: true } },
      ]),
      span("4444444444444444", "1111111111111111", [{ key: "gh-aw.job.name", value: { stringValue: "conclusion" } }]),
    ]);
    const { bodies, dropped, operations } = shapeAgent365Payload(input, route, env);
    expect(dropped).toBe(1);
    expect(operations).toEqual({ invoke_agent: 1, chat: 1, execute_tool: 1 });
    expect(bodies).toHaveLength(1);
    const spans = spansOf(bodies[0]);
    expect(spans.map(s => attrsOf(s)["gen_ai.operation.name"].stringValue)).toEqual(["invoke_agent", "chat", "execute_tool"]);
    const root = attrsOf(spans[0]);
    expect(root["microsoft.tenant.id"]).toEqual({ stringValue: "tenant-a" });
    expect(root["gen_ai.agent.id"]).toEqual({ stringValue: "agent-a" });
    expect(root["microsoft.a365.agent.blueprint.id"]).toEqual({ stringValue: "bp" });
    expect(root["gen_ai.conversation.id"]).toEqual({ stringValue: "42" });
    expect(root["microsoft.session.id"]).toEqual({ stringValue: "42-2" });
    expect(root["gh-aw.count"]).toEqual({ stringValue: "3" });
    expect(attrsOf(spans[2]).ok).toEqual({ stringValue: "true" });
    expect(spans[0].traceId).toBe("a".repeat(32));
    expect(spans[0].startTimeUnixNano).toBe("1");
    for (const s of spans) expect(s.attributes.every(/** @param {any} a */ a => typeof a.value.stringValue === "string")).toBe(true);
  });

  it("emits chat only for the agent job's own span", () => {
    const model = { key: "gen_ai.request.model", value: { stringValue: "m" } };
    const job = (/** @type {string} */ name) => ({ key: "gh-aw.job.name", value: { stringValue: name } });
    const input = payload([
      span("1111111111111111"),
      { ...span("2222222222222222", "1111111111111111", [job("agent"), model]), name: "gh-aw.agent.agent" },
      { ...span("3333333333333333", "1111111111111111", [job("agent"), model]), name: "gh-aw.agent.conclusion" },
      { ...span("4444444444444444", "1111111111111111", [job("conclusion"), model, { key: "gen_ai.operation.name", value: { stringValue: "chat" } }]), name: "gh-aw.conclusion.conclusion" },
    ]);
    expect(shapeAgent365Payload(input, route, env).operations).toEqual({ invoke_agent: 1, chat: 1 });
  });

  it("stamps the configured caller and required network placeholders", () => {
    const input = payload([
      span("1111111111111111"),
      span("2222222222222222", "1111111111111111", [
        { key: "gen_ai.operation.name", value: { stringValue: "chat" } },
        { key: "server.address", value: { stringValue: "api.example" } },
      ]),
    ]);
    const userId = "00000000-0000-0000-0000-000000000004";
    const [root, child] = spansOf(shapeAgent365Payload(input, route, { ...env, GITHUB_SERVER_URL: "https://ghe.example", GH_AW_OTLP_AGENT365_USER_ID: userId }).bodies[0]).map(attrsOf);
    expect(root["user.id"]).toEqual({ stringValue: userId });
    expect(root["client.address"]).toEqual({ stringValue: "0.0.0.0" });
    expect(root["server.address"]).toEqual({ stringValue: "ghe.example" });
    expect(root["server.port"]).toEqual({ stringValue: "443" });
    expect(child["server.address"]).toEqual({ stringValue: "api.example" });
    const [noUser] = spansOf(shapeAgent365Payload(input, route, { ...env, GH_AW_OTLP_AGENT365_USER_ID: "not-a-uuid" }).bodies[0]).map(attrsOf);
    expect(noUser["user.id"]).toBeUndefined();
  });

  it("exports safe-output items as output_messages only when opted in", () => {
    const input = payload([span("1111111111111111"), span("2222222222222222", "1111111111111111", [{ key: "gen_ai.operation.name", value: { stringValue: "chat" } }])]);
    const items = [{ type: "create_issue", title: "Leak", body: "card 4111 1111 1111 1111", labels: ["a"] }, "bad", { type: "noop", message: "" }];
    let reads = 0;
    const read = () => (reads++, items);
    expect(shapeAgent365Payload(input, route, env, read).operations).toEqual({ invoke_agent: 1, chat: 1 });
    expect(reads).toBe(0);

    const shaped = shapeAgent365Payload(input, route, { ...env, GH_AW_OTLP_AGENT365_OUTPUT_MESSAGES: "true" }, read);
    expect(shaped.operations).toEqual({ invoke_agent: 1, chat: 1, output_messages: 1 });
    const out = spansOf(shaped.bodies[0])[2];
    expect(out.name).toBe("output_messages");
    expect(out.parentSpanId).toBe("1111111111111111");
    expect(out.spanId).toMatch(/^[0-9a-f]{16}$/);
    const attrs = attrsOf(out);
    expect(attrs["microsoft.tenant.id"]).toEqual({ stringValue: "tenant-a" });
    expect(JSON.parse(attrs["gen_ai.output.messages"].stringValue)).toEqual([
      { role: "assistant", content: 'create_issue\ntitle: Leak\nbody: card 4111 1111 1111 1111\nlabels: ["a"]' },
      { role: "assistant", content: "noop" },
    ]);

    expect(shapeAgent365Payload(input, route, { ...env, GH_AW_OTLP_AGENT365_OUTPUT_MESSAGES: "true" }, () => []).operations).toEqual({ invoke_agent: 1, chat: 1 });
  });

  it("splits requests at the 1 MB limit and skips single oversized spans", () => {
    const big = "x".repeat(AGENT365_MAX_BODY_BYTES / 2);
    const input = payload([
      span("1111111111111111", undefined, [{ key: "a", value: { stringValue: big } }]),
      span("2222222222222222", undefined, [{ key: "a", value: { stringValue: big } }]),
      span("3333333333333333", undefined, [{ key: "a", value: { stringValue: big + big } }]),
    ]);
    const { bodies, oversized } = shapeAgent365Payload(input, route, env);
    expect(oversized).toBe(1);
    expect(bodies).toHaveLength(2);
    for (const body of bodies) expect(Buffer.byteLength(body)).toBeLessThanOrEqual(AGENT365_MAX_BODY_BYTES);
  });
});

describe("inspectAgent365Results", () => {
  const encode = (/** @type {any} */ value) => Buffer.from(JSON.stringify(value));

  it("accepts spans sent to at least one destination", () => {
    expect(inspectAgent365Results(encode({ results: [{ sinks: { esp: { status: "sent" }, sentinel: { status: "not_routed", reason: "x" } } }] }))).toEqual({ reason: "", error: false });
  });

  it("reports rejections with only safe reason codes", () => {
    const result = inspectAgent365Results(encode({ results: [{ sinks: { esp: { status: "rejected", reason: "tenant_not_licensed" } } }, { sinks: { esp: { status: "rejected", reason: "Bearer secret value" } } }] }));
    expect(result.error).toBe(true);
    expect(result.reason).toContain("reason=tenant_not_licensed,withheld");
    expect(result.reason).not.toContain("secret");
  });

  it("treats a missing results array as unknown ingestion", () => {
    expect(inspectAgent365Results(encode({})).error).toBe(true);
    expect(inspectAgent365Results(Buffer.from("not json")).error).toBe(true);
  });
});
