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

const ENV_KEYS = ["GH_AW_OTLP_OIDC_TOKEN", "GH_AW_OTLP_AZURE_TENANT_ID", "GH_AW_OTLP_AZURE_CLIENT_ID", "GH_AW_OTLP_AZURE_SCOPE", "GH_AW_OTLP_AZURE_CLOUD"];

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

  it("uses the sovereign cloud authority and a custom scope", async () => {
    process.env.GH_AW_OTLP_AZURE_CLOUD = "usgovernment";
    process.env.GH_AW_OTLP_AZURE_SCOPE = "https://monitor.azure.us/.default";
    fetchMock.mockResolvedValueOnce(jsonResponse({ access_token: "gov-token", token_type: "Bearer", expires_in: "3600" }));

    await main();

    const [url, options] = fetchMock.mock.calls[0];
    expect(url).toBe(`https://login.microsoftonline.us/${TENANT}/oauth2/v2.0/token`);
    expect(new URLSearchParams(options.body.toString()).get("scope")).toBe("https://monitor.azure.us/.default");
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
    ["scope", "GH_AW_OTLP_AZURE_SCOPE", "https://monitor.azure.com"],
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
