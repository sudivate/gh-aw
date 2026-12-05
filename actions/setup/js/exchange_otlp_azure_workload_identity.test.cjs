// @ts-check
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { createRequire } from "module";

const req = createRequire(import.meta.url);

const mockCore = {
  setSecret: vi.fn(),
  setOutput: vi.fn(),
  info: vi.fn(),
};
global.core = mockCore;

const { main } = req("./exchange_otlp_azure_workload_identity.cjs");

const TENANT = "00000000-0000-0000-0000-000000000001";
const CLIENT = "00000000-0000-0000-0000-000000000002";

/** @param {any} body @param {{ok?: boolean, status?: number, statusText?: string}} [init] */
function jsonResponse(body, init = {}) {
  return {
    ok: init.ok !== false,
    status: init.status ?? 200,
    statusText: init.statusText ?? "OK",
    json: async () => body,
  };
}

const ENV_KEYS = ["GH_AW_OTLP_OIDC_TOKEN", "GH_AW_OTLP_AZURE_TENANT_ID", "GH_AW_OTLP_AZURE_CLIENT_ID", "GH_AW_OTLP_AZURE_CLOUD", "GH_AW_OTLP_ENDPOINTS", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"];

describe("exchange_otlp_azure_workload_identity", () => {
  /** @type {any} */
  let fetchMock;

  beforeEach(() => {
    vi.clearAllMocks();
    for (const key of ENV_KEYS) delete process.env[key];
    process.env.GH_AW_OTLP_OIDC_TOKEN = "github-oidc-token";
    process.env.GH_AW_OTLP_AZURE_TENANT_ID = TENANT;
    process.env.GH_AW_OTLP_AZURE_CLIENT_ID = CLIENT;
    fetchMock = vi.fn();
    global.fetch = fetchMock;
  });

  afterEach(() => {
    for (const key of ENV_KEYS) delete process.env[key];
    delete (/** @type {any} */ globalThis.__ghAwAzureEntraToken);
  });

  it("exchanges the OIDC token for an Entra token with the Azure Monitor scope", async () => {
    vi.spyOn(Date, "now").mockReturnValue(1_700_000_000_000);
    fetchMock.mockResolvedValueOnce(jsonResponse({ access_token: "entra.token", token_type: "Bearer", expires_in: 3599 }));

    const token = await main();

    expect(token).toBe("entra.token");
    const [url, options] = fetchMock.mock.calls[0];
    expect(url).toBe(`https://login.microsoftonline.com/${TENANT}/oauth2/v2.0/token`);
    expect(options.method).toBe("POST");
    expect(options.redirect).toBe("error");
    expect(options.credentials).toBe("omit");
    expect(options.cache).toBe("no-store");
    const params = new URLSearchParams(options.body.toString());
    expect(params.get("client_id")).toBe(CLIENT);
    expect(params.get("scope")).toBe("https://monitor.azure.com/.default");
    expect(params.get("grant_type")).toBe("client_credentials");
    expect(params.get("client_assertion_type")).toBe("urn:ietf:params:oauth:client-assertion-type:jwt-bearer");
    expect(params.get("client_assertion")).toBe("github-oidc-token");
    expect(mockCore.setSecret).toHaveBeenCalledWith("github-oidc-token");
    expect(mockCore.setSecret).toHaveBeenCalledWith("entra.token");
    expect(mockCore.setSecret.mock.invocationCallOrder[1]).toBeLessThan(mockCore.setOutput.mock.invocationCallOrder[0]);
    expect(mockCore.setOutput).toHaveBeenCalledWith("token", "entra.token");
    expect(mockCore.setOutput).toHaveBeenCalledWith("expires-at", String(1_700_000_000 + 3599));
    for (const call of mockCore.info.mock.calls) {
      expect(call[0]).not.toContain("entra.token");
      expect(call[0]).not.toContain("github-oidc-token");
    }
    vi.restoreAllMocks();
  });

  it("uses the sovereign cloud authority and scope", async () => {
    process.env.GH_AW_OTLP_AZURE_CLOUD = "usgovernment";
    fetchMock.mockResolvedValueOnce(jsonResponse({ access_token: "gov-token", token_type: "Bearer", expires_in: "3600" }));

    await main();

    const [url, options] = fetchMock.mock.calls[0];
    expect(url).toBe(`https://login.microsoftonline.us/${TENANT}/oauth2/v2.0/token`);
    expect(new URLSearchParams(options.body.toString()).get("scope")).toBe("https://monitor.azure.us/.default");
  });

  it("defaults to the Azure Monitor scope of the selected cloud", async () => {
    process.env.GH_AW_OTLP_AZURE_CLOUD = "china";
    fetchMock.mockResolvedValueOnce(jsonResponse({ access_token: "cn-token", token_type: "Bearer", expires_in: 3600 }));

    await main();

    const [url, options] = fetchMock.mock.calls[0];
    expect(url).toBe(`https://login.chinacloudapi.cn/${TENANT}/oauth2/v2.0/token`);
    expect(new URLSearchParams(options.body.toString()).get("scope")).toBe("https://monitor.azure.cn/.default");
  });

  it("accepts Azure Monitor ingestion and loopback endpoints", async () => {
    process.env.GH_AW_OTLP_ENDPOINTS = JSON.stringify([
      {
        url: "https://dce.example.ingest.monitor.azure.com/dataCollectionRules/dcr-placeholder/streams/Microsoft-OTLP-Traces/otlp",
        metrics_url: "https://dce.example.metrics.ingest.monitor.azure.com/dataCollectionRules/dcr-placeholder/streams/Microsoft-OTLP-Metrics/otlp",
      },
      { url: "http://localhost:4318" },
      { url: "http://127.0.0.1:4318", metrics_url: "http://[::1]:4318" },
    ]);
    fetchMock.mockResolvedValueOnce(jsonResponse({ access_token: "t", token_type: "Bearer", expires_in: 60 }));

    await expect(main()).resolves.toBe("t");
  });

  it.each([
    ["plain http", { url: "http://dce.example.ingest.monitor.azure.com/otlp" }],
    ["non-Monitor host", { url: "https://collector.example.com/v1/traces" }],
    ["lookalike host", { url: "https://evilmonitor.azure.com.example.net/otlp" }],
    ["userinfo", { url: "https://user:pass@dce.example.ingest.monitor.azure.com/otlp" }],
    ["other-cloud host", { url: "https://dce.example.ingest.monitor.azure.us/otlp" }],
    ["non-Monitor metrics URL", { url: "https://dce.example.ingest.monitor.azure.com/otlp", metrics_url: "https://metrics.example.com/v1/metrics" }],
    ["non-default port", { url: "https://dce.example.ingest.monitor.azure.com:8443/otlp" }],
    ["malformed host label", { url: "https://-dce.example.ingest.monitor.azure.com/otlp" }],
  ])("refuses to issue a token for an endpoint with %s", async (_name, entry) => {
    process.env.GH_AW_OTLP_ENDPOINTS = JSON.stringify([entry]);

    await expect(main()).rejects.toThrow("Refusing Azure workload identity token exchange");
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it.each([
    ["invalid JSON", "{not json"],
    ["non-array JSON", '{"url":"https://collector.example.com"}'],
  ])("fails closed when GH_AW_OTLP_ENDPOINTS is %s", async (_name, raw) => {
    process.env.GH_AW_OTLP_ENDPOINTS = raw;

    await expect(main()).rejects.toThrow("cannot be validated");
    expect(fetchMock).not.toHaveBeenCalled();
  });
  it("prefers the inlined helpers published on globalThis", async () => {
    const helpers = req("./azure_entra_token.cjs");
    const build = vi.fn(helpers.buildAzureEntraTokenRequest);
    /** @type {any} */ globalThis.__ghAwAzureEntraToken = { ...helpers, buildAzureEntraTokenRequest: build };
    fetchMock.mockResolvedValueOnce(jsonResponse({ access_token: "t", token_type: "Bearer", expires_in: 60 }));

    await main();

    expect(build).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["tenant", "GH_AW_OTLP_AZURE_TENANT_ID", "not-a-guid"],
    ["client", "GH_AW_OTLP_AZURE_CLIENT_ID", ""],
    ["cloud", "GH_AW_OTLP_AZURE_CLOUD", "germany"],
  ])("fails closed on an invalid %s without calling fetch", async (_name, key, value) => {
    process.env[key] = value;

    await expect(main()).rejects.toThrow("Invalid Azure workload identity configuration");
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("throws when the GitHub OIDC token is missing", async () => {
    delete process.env.GH_AW_OTLP_OIDC_TOKEN;

    await expect(main()).rejects.toThrow("Missing GitHub OIDC token");
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("reports the HTTP status when Entra rejects the exchange", async () => {
    fetchMock.mockResolvedValueOnce(jsonResponse({ error: "invalid_client" }, { ok: false, status: 401, statusText: "Unauthorized" }));

    await expect(main()).rejects.toThrow("failed with HTTP 401 Unauthorized");
    expect(mockCore.setOutput).not.toHaveBeenCalled();
  });

  it("does not chain fetch errors that could echo request data", async () => {
    fetchMock.mockRejectedValueOnce(new Error("connect failed for github-oidc-token"));

    const error = await main().catch(e => e);
    expect(error.message).toBe("Azure workload identity token exchange request failed");
    expect(error.cause).toBeUndefined();
  });

  it("refuses a redirected token response", async () => {
    fetchMock.mockResolvedValueOnce({ ...jsonResponse({ access_token: "redirected", token_type: "Bearer", expires_in: 3600 }), redirected: true });

    await expect(main()).rejects.toThrow("refused a redirected response");
    expect(mockCore.setOutput).not.toHaveBeenCalled();
  });

  it.each(["https_proxy", "ALL_PROXY", "all_proxy"])("routes the request through curl when %s is set", async key => {
    process.env[key] = "http://proxy.example:3128";
    const spawnSync = vi.spyOn(req("child_process"), "spawnSync").mockReturnValueOnce({ status: 0, stdout: Buffer.from('{"access_token":"proxied","token_type":"Bearer","expires_in":3600}\n200') });
    try {
      await expect(main()).resolves.toBe("proxied");
      expect(fetchMock).not.toHaveBeenCalled();
      expect(spawnSync.mock.calls[0][0]).toBe("curl");
    } finally {
      spawnSync.mockRestore();
    }
  });

  describe("through a proxy", () => {
    /** @type {any} */
    let spawnSync;

    beforeEach(() => {
      process.env.HTTPS_PROXY = "http://proxy.example:3128";
      spawnSync = vi.spyOn(req("child_process"), "spawnSync");
    });

    afterEach(() => {
      spawnSync.mockRestore();
    });

    it("sends the request with curl, keeping the assertion out of argv", async () => {
      spawnSync.mockReturnValueOnce({ status: 0, stdout: Buffer.from('{"access_token":"proxied","token_type":"Bearer","expires_in":3600}\n200') });

      await expect(main()).resolves.toBe("proxied");

      expect(fetchMock).not.toHaveBeenCalled();
      const [command, args, options] = spawnSync.mock.calls[0];
      expect(command).toBe("curl");
      expect(args[0]).toBe("--disable");
      expect(args).toEqual(expect.arrayContaining(["--proto", "=https", "--data-binary", "@-"]));
      expect(args).not.toContain("--location");
      expect(args.at(-1)).toBe(`https://login.microsoftonline.com/${TENANT}/oauth2/v2.0/token`);
      expect(args.join(" ")).not.toContain("github-oidc-token");
      expect(new URLSearchParams(options.input).get("client_assertion")).toBe("github-oidc-token");
    });

    it("reports the HTTP status from curl", async () => {
      spawnSync.mockReturnValueOnce({ status: 0, stdout: Buffer.from('{"error":"invalid_client"}\n401') });

      await expect(main()).rejects.toThrow("failed with HTTP 401. Verify");
      expect(mockCore.setOutput).not.toHaveBeenCalled();
    });

    it("does not surface curl failures that could echo request data", async () => {
      spawnSync.mockReturnValueOnce({ status: 7, stdout: Buffer.from(""), stderr: Buffer.from("github-oidc-token") });

      const error = await main().catch(e => e);
      expect(error.message).toBe("Azure workload identity token exchange request failed");
    });
  });

  it.each([
    ["missing token_type", { access_token: "t", expires_in: 60 }],
    ["missing expires_in", { access_token: "t", token_type: "Bearer" }],
    ["non-bearer token type", { access_token: "t", token_type: "pop", expires_in: 60 }],
    ["missing access_token", { token_type: "Bearer", expires_in: 60 }],
  ])("rejects a response with %s", async (_name, body) => {
    fetchMock.mockResolvedValueOnce(jsonResponse(body));

    await expect(main()).rejects.toThrow("returned no usable access token");
    expect(mockCore.setOutput).not.toHaveBeenCalled();
  });

  it("reports unparseable responses", async () => {
    fetchMock.mockResolvedValueOnce({
      ok: true,
      status: 200,
      statusText: "OK",
      json: async () => {
        throw new SyntaxError("bad json");
      },
    });

    await expect(main()).rejects.toThrow("Failed to parse Azure workload identity token exchange response");
  });
});
