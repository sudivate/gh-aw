// Keeps the azure_monitor_node_script.cjs argv layout and working-directory module resolution.
process.argv.splice(1, 1);
require = require("node:module").createRequire(require("node:path").join(process.cwd(), "inline.cjs"));

const assert = require("node:assert/strict");
const { decodePlan, executeConnector } = require(process.argv[1]);
const fixture = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
const writer = decodePlan(fixture.plan).connection.credentials["job-runner"].secret;
const env = { ["GH_AW_CONNECTOR_SECRET_" + writer]: "synthetic-token" };
const valid = { "workspace-id": fixture.workspace, "item-id": fixture.item, "job-type": "Pipeline" };
(async () => {
  let forbiddenSecrets = 0,
    forbiddenHTTP = 0;
  const noSecrets = new Proxy(
    {},
    {
      get() {
        forbiddenSecrets++;
        throw Error("unexpected secret access");
      },
    }
  );
  const noHTTP = async () => {
    forbiddenHTTP++;
    throw Error("unexpected HTTP");
  };
  const forbidden = { env: noSecrets, fetchImpl: noHTTP };
  for (const invalid of [
    {},
    { ...valid, "job-type": "Refresh" },
    { ...valid, "workspace-id": fixture.workspace.toUpperCase() },
    { ...valid, "item-id": fixture.item.toUpperCase() },
    { ...valid, "item-id": fixture.other },
    { ...valid, "workspace-id": fixture.other },
    { ...valid, executionData: {} },
  ]) {
    await assert.rejects(executeConnector(fixture.plan, "safe-output", "run-item-job", invalid, forbidden));
    await assert.rejects(executeConnector(fixture.plan, "safe-output", "run-item-job", invalid, { ...forbidden, staged: true }));
  }
  await assert.rejects(executeConnector(fixture.plan, "mcp", "run-item-job", valid, forbidden));
  const intent = await executeConnector(fixture.plan, "safe-output", "run-item-job", valid, { ...forbidden, staged: true });
  assert.equal(intent.staged, true);
  assert.equal(intent.request.operation, "run-item-job");
  assert.equal(forbiddenSecrets, 0);
  assert.equal(forbiddenHTTP, 0);

  async function execute(status, body = "") {
    let calls = 0;
    try {
      return await executeConnector(fixture.plan, "safe-output", "run-item-job", valid, {
        env,
        fetchImpl: async (target, init) => {
          calls++;
          const url = new URL(target);
          assert.equal(url.origin, fixture.origin);
          assert.equal(url.pathname, `/v1/workspaces/${fixture.workspace}/items/${fixture.item}/jobs/Pipeline/instances`);
          assert.equal(url.search, "");
          assert.equal(init.method, "POST");
          assert.equal(init.redirect, "manual");
          assert.equal(new Headers(init.headers).get("Authorization"), "Bearer synthetic-token");
          assert.ok(init.body === undefined || init.body === null || init.body === "", "run-item-job sends no body");
          return new Response(body || null, { status });
        },
      });
    } finally {
      assert.equal(calls, 1, "run-on-demand is a non-idempotent POST and is never retried");
    }
  }
  await execute(202);
  const rejectsWithoutAssertionFailure = error => !(error instanceof assert.AssertionError);
  for (const status of [400, 403, 429, 503]) await assert.rejects(execute(status, '{"errorCode":"X"}'), rejectsWithoutAssertionFailure);
  assert.equal(forbiddenSecrets, 0);
  assert.equal(forbiddenHTTP, 0);
})();
