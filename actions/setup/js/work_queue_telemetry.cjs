// @ts-check
"use strict";

const { AsyncLocalStorage } = require("node:async_hooks");
const { createHash } = require("node:crypto");
const { queueControlErrorCode } = require("./work_queue_logging.cjs");

/** @typedef {Record<string, string | number | boolean>} Attributes */
/** @type {AsyncLocalStorage<{attributes: Attributes, snapshot?: {state: object}, commits?: any[]}>} */
const activeOperation = new AsyncLocalStorage();
const PREFIX = "gh-aw.work_queue.";
const OUTCOMES = new Set(["started", "launch_failed", "bound", "released", "settled", "blocked"]);
const REASONS = new Set(["no_work", "no_eligible_work", "capacity_blocked", "claim_budget_reached", "prefix_complete"]);
const REQUESTS = new Set(["submit", "dispatch_next", "launch", "bind", "finish", "release", "cancel_work", "checkpoint", "tracker_link", "migrate"]);
const TRANSITIONS = new Set(["Work", "Claim", "Dispatch", "Bound", "Completion", "ClaimCancellation", "WorkCancellation", "Release"]);
const QUEUE_ERRORS = new Set(["ledger_invalid", "checkpoint_invalid", "resource_limit", "ledger_limit", "repository_unavailable", "branch_invalid", "unsupported_protocol", "cas_exhausted"]);

/** Counts of the committed projection; never a decision input. */
function snapshotAttributes(state) {
  /** @type {Record<string, number>} */
  const attributes = {
    "work.total": state.works.size,
    "work.available": 0,
    "work.claimed": 0,
    "work.completed": 0,
    "work.cancelled": 0,
    "claims.open": 0,
    "dispatches.reserved": 0,
    "dispatches.started": 0,
    "dispatches.bound": 0,
  };
  for (const work of state.works.values()) if (Object.hasOwn(attributes, `work.${work.state}`)) attributes[`work.${work.state}`]++;
  for (const claim of state.claims.values()) if (claim.state === "open") attributes["claims.open"]++;
  for (const dispatch of state.dispatches.values()) if (Object.hasOwn(attributes, `dispatches.${dispatch.state}`)) attributes[`dispatches.${dispatch.state}`]++;
  return attributes;
}

const METRIC = "gh_aw.work_queue.";
const WORK_STATES = ["available", "claimed", "completed", "cancelled"];
const BUSY_DISPATCH_STATES = ["reserved", "started", "bound"];
const SETTLEMENTS = { Completion: "completed", ClaimCancellation: "cancelled", Release: "released" };
// Seconds; queue waits and worker runs span seconds to hours.
const DURATION_BUCKETS = [5, 15, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400];
const REASON_RE = /^[a-z][a-z0-9_]{0,63}$/;

/** Commit times retained since the last checkpoint; earlier history has no time. */
function commitTimes(state) {
  const base = state.commits - state.transactions.length;
  const byOrdinal = new Map(state.transactions.map((commit, index) => [base + index, commit.at]));
  const byId = new Map(state.transactions.map(commit => [commit.id, commit.at]));
  return { workAt: work => byOrdinal.get(work.position?.commit), commitAt: id => byId.get(id) };
}

/** The Work, Claim, and Dispatch a committed operation touches, resolved from the projection. */
function resolveOperation(state, operation) {
  const claim = operation.claim_id ? state.claims.get(operation.claim_id) : undefined;
  const dispatch = operation.dispatch_id ? state.dispatches.get(operation.dispatch_id) : undefined;
  const work = state.works.get(operation.work_id ?? claim?.work_id ?? (dispatch ? state.claims.get(dispatch.claims[0])?.work_id : undefined));
  return { claim, dispatch, work };
}

const SPAN_TRANSITIONS_LIMIT = 24;

/**
 * Per-Work identity for spans only (never metric attributes, to keep metric cardinality bounded):
 * a bounded JSON list of the committed transitions, plus scalar IDs when exactly one Work is touched.
 * ttempts is the ledger's count of the Work's failed (cancelled) Claims after the operation.
 * @param {any} state
 * @param {any[]} commits
 * @returns {Attributes}
 */
function transitionAttributes(state, commits) {
  const entries = [];
  for (const commit of commits) {
    for (const operation of commit.operations || []) {
      if (!TRANSITIONS.has(operation.kind)) continue;
      const { claim, dispatch, work } = resolveOperation(state, operation);
      entries.push({
        kind: operation.kind,
        work_id: work?.work_id ?? operation.work_id ?? "",
        dispatch_id: operation.dispatch_id ?? claim?.dispatch_id ?? "",
        attempts: work?.attempts ?? 0,
        pool: operation.pool ?? work?.pool ?? dispatch?.pool ?? "unknown",
        at: Number.isFinite(commit.at) ? new Date(commit.at).toISOString() : "",
      });
    }
  }
  if (!entries.length) return {};
  /** @type {Attributes} */
  const attributes = {
    [`${PREFIX}transitions`]: JSON.stringify(entries.slice(0, SPAN_TRANSITIONS_LIMIT)),
    [`${PREFIX}transitions.count`]: entries.length,
    [`${PREFIX}transitions.truncated`]: entries.length > SPAN_TRANSITIONS_LIMIT,
  };
  const workIds = new Set(entries.map(entry => entry.work_id).filter(Boolean));
  if (workIds.size === 1) {
    const last = entries.filter(entry => entry.work_id).at(-1);
    attributes[`${PREFIX}work.id`] = last.work_id;
    attributes[`${PREFIX}work.attempts`] = last.attempts;
    if (last.dispatch_id) attributes[`${PREFIX}dispatch.id`] = last.dispatch_id;
  }
  return attributes;
}

/**
 * Bounded-cardinality queue health metrics derived from a committed projection and the
 * commits this operation published. `at` is informational only; it never drives a decision.
 * @param {any} state
 * @param {any[]} commits Commits newly published by this operation (not recovered).
 * @param {{pools: Record<string, {concurrency: number}>} | null} policy
 * @param {number} now
 * @returns {Array<{name: string, value: number, options: {type: "gauge" | "counter" | "histogram", unit: string, attributes: Record<string, string>, buckets?: number[]}}>}
 */
function queueMetrics(state, commits, policy, now) {
  const metrics = [];
  const gauge = (name, value, unit, attributes) => metrics.push({ name: METRIC + name, value, options: { type: "gauge", unit, attributes } });
  const { workAt, commitAt } = commitTimes(state);
  const first = state.transactions?.[0];
  const checkpointAt = first?.operations?.some(operation => operation.kind === "Checkpoint") ? first.at : undefined;
  const pools = new Set(Object.keys(policy?.pools || {}));
  for (const work of state.works.values()) pools.add(work.pool);
  for (const pool of pools) {
    const works = [...state.works.values()].filter(work => work.pool === pool);
    for (const workState of WORK_STATES) gauge("work", works.filter(work => work.state === workState).length, "{work}", { pool, state: workState });
    const dispatches = [...state.dispatches.values()].filter(dispatch => dispatch.pool === pool);
    for (const dispatchState of BUSY_DISPATCH_STATES) gauge("dispatches", dispatches.filter(dispatch => dispatch.state === dispatchState).length, "{dispatch}", { pool, state: dispatchState });
    const concurrency = policy?.pools?.[pool]?.concurrency;
    if (Number.isSafeInteger(concurrency)) gauge("capacity", concurrency, "{dispatch}", { pool });
    const available = works.filter(work => work.state === "available");
    const timed = available.map(workAt).filter(Number.isFinite);
    // Work admitted before the last checkpoint has no retained time; the checkpoint's own
    // time is a lower bound on its age, flagged so dashboards do not read it as exact.
    const untimed = available.length > timed.length && Number.isFinite(checkpointAt);
    const oldest = Math.min(...timed, ...(untimed ? [checkpointAt] : []));
    gauge("oldest_available.age", Number.isFinite(oldest) ? Math.max(0, (now - oldest) / 1000) : 0, "s", { pool, "age.lower_bound": String(untimed && oldest === checkpointAt) });
  }
  for (const commit of commits) {
    for (const operation of commit.operations || []) {
      if (!TRANSITIONS.has(operation.kind)) continue;
      const { claim, dispatch, work } = resolveOperation(state, operation);
      const pool = operation.pool ?? work?.pool ?? dispatch?.pool ?? "unknown";
      const reason = typeof operation.reason === "string" && REASON_RE.test(operation.reason) ? operation.reason : "none";
      metrics.push({ name: `${METRIC}transitions`, value: 1, options: { type: "counter", unit: "{transition}", attributes: { kind: operation.kind, pool, reason } } });
      if (operation.kind === "Claim" && work && Number.isFinite(workAt(work))) {
        metrics.push({ name: `${METRIC}wait.duration`, value: Math.max(0, (commit.at - workAt(work)) / 1000), options: { type: "histogram", unit: "s", attributes: { pool }, buckets: DURATION_BUCKETS } });
      }
      const settled = operation.kind === "Release" ? (dispatch ? state.claims.get(dispatch.claims[0]) : undefined) : claim;
      const claimedAt = settled ? commitAt(settled.commit_id) : undefined;
      if (Object.hasOwn(SETTLEMENTS, operation.kind) && Number.isFinite(claimedAt)) {
        metrics.push({
          name: `${METRIC}service.duration`,
          value: Math.max(0, (commit.at - claimedAt) / 1000),
          options: { type: "histogram", unit: "s", attributes: { pool, outcome: SETTLEMENTS[operation.kind] }, buckets: DURATION_BUCKETS },
        });
      }
    }
  }
  return metrics;
}

function readPolicy() {
  try {
    return require("./work_queue_policy.cjs").readWorkQueuePolicyEnv();
  } catch {
    return null;
  }
}

function increment(current, key, amount = 1) {
  const name = `${PREFIX}${key}`;
  current.attributes[name] = Number(current.attributes[name] || 0) + amount;
}

function publicationAttempt() {
  const current = activeOperation.getStore();
  if (current) increment(current, "publication.attempts");
}

/** @param {"conflict" | "ambiguous"} kind */
function publicationRecovery(kind) {
  const current = activeOperation.getStore();
  if (current) increment(current, `publication.${kind}`);
}

function captureResult(current, result) {
  if (result?.state?.works instanceof Map) current.snapshot = { state: result.state };
  if (result?.committed === true && result.recovered !== true) {
    increment(current, "publication.commits");
    if (result.commit) current.commits = [...(current.commits || []), result.commit];
    for (const operation of result.commit?.operations || []) {
      if (TRANSITIONS.has(operation.kind)) increment(current, `committed.${operation.kind}`);
    }
  }
  if (result?.recovered === true) increment(current, "publication.recovered");
  if (REQUESTS.has(result?.commit?.request?.kind)) current.attributes[`${PREFIX}request.kind`] = result.commit.request.kind;
  const pool = result?.commit?.request?.parameters?.pool;
  if (typeof pool === "string" && pool.length <= 64) current.attributes[`${PREFIX}pool`] = pool;
  if (REASONS.has(result?.reason)) current.attributes[`${PREFIX}reason`] = result.reason;
}

function captureOutcome(current, result) {
  let isError = false;
  const outcome = result?.state;
  if (OUTCOMES.has(outcome)) {
    current.attributes[`${PREFIX}outcome`] = outcome;
    isError = outcome === "blocked";
  }
  return isError;
}

/** @param {unknown} error */
function telemetryErrorType(error) {
  const code = error !== null && typeof error === "object" ? Object.getOwnPropertyDescriptor(error, "code")?.value : undefined;
  if (typeof code === "string" && QUEUE_ERRORS.has(code)) return code;
  return queueControlErrorCode(error);
}

/**
 * Nested ledger reads/publications contribute to one outer operation span.
 * Only verified results are observed; candidate operations never become telemetry state.
 * @template T
 * @param {string} operation Developer-authored operation name.
 * @param options
 * @param {() => Promise<T>} execute
 * @returns {Promise<T>}
 */
async function observeQueueOperation(operation, options, execute) {
  if (!/^[a-f0-9]{32}$/.test(process.env.GITHUB_AW_OTEL_TRACE_ID || "") || /^0{32}$/.test(process.env.GITHUB_AW_OTEL_TRACE_ID || "")) return execute();
  const parent = activeOperation.getStore();
  if (parent) {
    const result = await execute();
    captureResult(parent, result);
    return result;
  }
  const startMs = Date.now();
  /** @type {{attributes: Attributes, snapshot?: {state: object}, commits?: any[]}} */
  const current = {
    attributes: {
      [`${PREFIX}operation`]: operation,
      [`${PREFIX}publication.attempts`]: 0,
      [`${PREFIX}publication.conflict`]: 0,
      [`${PREFIX}publication.ambiguous`]: 0,
      [`${PREFIX}publication.commits`]: 0,
      [`${PREFIX}publication.recovered`]: 0,
    },
  };
  return activeOperation.run(current, async () => {
    let isError = false;
    try {
      const result = await execute();
      captureResult(current, result);
      isError = captureOutcome(current, result);
      return result;
    } catch (error) {
      isError = true;
      current.attributes[`${PREFIX}error.type`] = telemetryErrorType(error);
      throw error;
    } finally {
      const endMs = Date.now();
      try {
        const owner = options.owner ?? options.context?.repo?.owner ?? "";
        const repo = options.repo ?? options.context?.repo?.repo ?? "";
        current.attributes[`${PREFIX}queue.id`] = createHash("sha256")
          .update(JSON.stringify([owner.toLowerCase(), repo.toLowerCase(), options.branch ?? "work-queue"]))
          .digest("hex");
        current.attributes[`${PREFIX}snapshot.present`] = !!current.snapshot;
        if (current.snapshot) {
          for (const [key, value] of Object.entries(snapshotAttributes(current.snapshot.state))) current.attributes[`${PREFIX}${key}`] = value;
          Object.assign(current.attributes, transitionAttributes(current.snapshot.state, current.commits || []));
        }
        await require("./otlp.cjs").logSpan(`work_queue.${operation}`, current.attributes, { startMs, endMs, isError });
        if (current.snapshot) {
          const { logMetric } = require("./otlp.cjs");
          for (const metric of queueMetrics(current.snapshot.state, current.commits || [], readPolicy(), endMs)) await logMetric(metric.name, metric.value, metric.options);
        }
      } catch {
        // Do not expose exporter errors, which can include credentials or URLs.
        console.warn("[work-queue] Telemetry emission failed; queue state and publication are unchanged.");
      }
    }
  });
}

module.exports = { observeQueueOperation, publicationAttempt, publicationRecovery, queueMetrics, snapshotAttributes };
