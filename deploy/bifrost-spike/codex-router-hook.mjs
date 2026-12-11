import { readFileSync } from "node:fs";
import { homedir } from "node:os";
import path from "node:path";

// Reference per-dispatch quota-router hook for Codex Router (#165).
//
// The transport header names are the embedded Bifrost plugin defaults,
// x-qr-did and x-qr-sid. The gateway reads them from the headers of the
// outbound Bifrost request, so the hook and the gateway use one identity
// contract and neither side needs a per-deployment override.
//
// The names carry no session, token, key or credential word on purpose: the
// Codex Router refuses to forward such a header to a generic provider, so a
// name that carries the session word would be rejected before the gateway
// ever sees it.

export const DECISION_HEADER = "x-qr-did";
export const SESSION_HEADER = "x-qr-sid";

// A provider whose id starts with this prefix belongs to the managed path by
// convention. It is the safety net for a missing managed-provider list: a
// managed provider must never reach its upstream without a Controller
// decision.
const MANAGED_PREFIX = "quota-";

// The deadline of one Controller call. The hook must not wait for a hung
// Controller for as long as the client is willing to wait, and a request
// that arrives without a decision must fail fast and visibly.
const CONTROLLER_TIMEOUT_MS = 5000;

// The largest delay a Node.js timer can hold. A larger delay is not a long
// deadline: the runtime turns it into a delay of one millisecond, so a value
// outside of the range would refuse every managed request almost at once.
const MAX_TIMEOUT_MS = 2147483647;

// The configuration of the hook is one file. Its path is explicit through the
// environment and portable through the home directory of the user that runs
// the router: a path of one machine is not a configuration.
export function hookConfigPath() {
  return process.env.QUOTA_ROUTER_HOOK_FILE || path.join(homedir(), ".codex", "codex-router", "quota-hook.json");
}

// readHookConfig reads the configuration of the hook. A configuration that
// cannot be read or parsed is reported with the reason instead of becoming an
// empty object: an operator has to see why the provider classification of the
// hook failed, not a refusal that names the wrong cause.
function readHookConfig() {
  const file = hookConfigPath();
  let text;
  try {
    text = readFileSync(file, "utf8");
  } catch (error) {
    if (error && error.code === "ENOENT") {
      return { config: {}, error: null, missing: true };
    }
    const reason = error instanceof Error ? error.message : String(error);
    return { config: {}, error: `quota-router hook configuration ${file} could not be read: ${reason}` };
  }
  let parsed;
  try {
    parsed = JSON.parse(text);
  } catch (error) {
    const reason = error instanceof Error ? error.message : String(error);
    return { config: {}, error: `quota-router hook configuration ${file} is not valid JSON: ${reason}` };
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    return { config: {}, error: `quota-router hook configuration ${file} is not a JSON object` };
  }
  return { config: parsed, error: null };
}

// controllerSignal returns the signal of one Controller call: the deadline
// of the hook and the cancellation of the client request, combined. The
// client may stop waiting at any moment, and the hook must stop with it.
function controllerSignal(signal, timeoutMs) {
  const controller = new AbortController();
  const state = { timedOut: false };
  const timer = setTimeout(() => {
    state.timedOut = true;
    controller.abort(new Error("timeout"));
  }, timeoutMs);
  const onAbort = () => controller.abort(signal.reason);
  if (signal) {
    if (signal.aborted) controller.abort(signal.reason);
    else signal.addEventListener("abort", onAbort, { once: true });
  }
  return {
    signal: controller.signal,
    state,
    done: () => {
      clearTimeout(timer);
      if (signal) signal.removeEventListener("abort", onAbort);
    },
  };
}

// controllerTimeoutMs reads the deadline of one Controller call from the
// environment.
//
// The value has to be a delay that means what it says: a finite number, more
// than zero and no larger than the largest delay of a timer. A value outside
// of that range is a configuration mistake, and it is reported as one instead
// of being used: setTimeout turns Infinity and every too large value into a
// delay of one millisecond, which would refuse every managed request before
// the Controller had a chance to answer.
export function controllerTimeoutMs(raw) {
  if (raw === undefined || raw === null || raw === "") {
    return CONTROLLER_TIMEOUT_MS;
  }
  const value = Number(raw);
  if (!Number.isFinite(value)) {
    throw new Error(`quota-router hook timeout ${JSON.stringify(String(raw))} is not a finite number`);
  }
  if (value <= 0) {
    throw new Error(`quota-router hook timeout ${JSON.stringify(String(raw))} is not a positive number of milliseconds`);
  }
  if (value > MAX_TIMEOUT_MS) {
    throw new Error(`quota-router hook timeout ${JSON.stringify(String(raw))} is larger than the largest delay of a timer (${MAX_TIMEOUT_MS} milliseconds)`);
  }
  return value;
}

// providerList reads one explicit list of provider ids from the hook config
// and from the environment. Both sources are explicit: there is no implicit
// "everything else" bucket.
function providerList(fileConfig, key, envName) {
  const fromFile = Array.isArray(fileConfig[key])
    ? fileConfig[key].map((value) => String(value).trim()).filter(Boolean)
    : [];
  const fromEnv = String(process.env[envName] || "")
    .split(",")
    .map((value) => value.trim())
    .filter(Boolean);
  return [...new Set([...fromEnv, ...fromFile])];
}

// managedProviders is the explicit list of provider ids whose dispatch goes
// through the Go Controller.
function managedProviders(fileConfig) {
  return providerList(fileConfig, "managed_providers", "QUOTA_ROUTER_MANAGED_PROVIDERS");
}

// unmanagedProviders is the explicit list of provider ids that keep the
// ordinary Codex Router path. A provider that is in neither list is refused:
// only an explicitly unmanaged provider may reach an upstream without a
// Controller decision.
function unmanagedProviders(fileConfig) {
  return providerList(fileConfig, "unmanaged_providers", "QUOTA_ROUTER_UNMANAGED_PROVIDERS");
}

// sessionID reads the identity of the request itself. There is no static
// fallback: a configured session id would collapse every request into one
// Controller session and break session-scoped routing.
function sessionID(headers, payload) {
  const metadata = headers["x-codex-turn-metadata"];
  if (metadata) {
    try {
      const parsed = JSON.parse(metadata);
      const id = parsed.session_id || parsed.sessionId || parsed.thread_id || parsed.threadId;
      if (id) return String(id);
    } catch {
      // fall through to plain session headers
    }
  }
  // The identity headers of the pinned router: the Codex session and thread
  // headers and the generic session and thread headers.
  for (const name of [
    "x-codex-session-id",
    "x-codex-thread-id",
    "session-id",
    "session_id",
    "thread-id",
    "thread_id",
    "x-thread-id",
  ]) {
    if (headers[name]) return String(headers[name]);
  }
  const fromBody = payload?.client_metadata?.session_id || payload?.client_metadata?.sessionId;
  return fromBody ? String(fromBody) : "";
}

function capabilities(payload) {
  const format = payload?.text?.format?.type || payload?.response_format?.type || "";
  return {
    streaming: payload?.stream === true,
    tool_calling: Array.isArray(payload?.tools) && payload.tools.length > 0,
    structured_output: format === "json_schema" || format === "json_object",
  };
}

function fail(status, message) {
  const error = new Error(message);
  error.status = status;
  throw error;
}

export async function acquireQuotaDecision({ provider, headers, payload, signal }) {
  const { config: fileConfig, error: configError, missing } = readHookConfig();
  if (configError) {
    // A configuration that cannot be read is not an empty configuration: the
    // operator has to see the reason of the refusal.
    fail(500, configError);
  }
  const managed = managedProviders(fileConfig);
  const unmanaged = unmanagedProviders(fileConfig);
  const providerID = String(provider?.id || "");
  if (!providerID) {
    fail(503, "quota-router hook could not determine the outbound provider id");
  }
  if (!managed.includes(providerID)) {
    if (providerID.startsWith(MANAGED_PREFIX)) {
      fail(503, `managed provider ${providerID} is not in the quota-router managed list`);
    }
    if (!unmanaged.includes(providerID)) {
      if (missing && managed.length === 0 && unmanaged.length === 0) {
        fail(
          503,
          `quota-router hook configuration ${hookConfigPath()} is missing and no provider list is set in the environment`,
        );
      }
      fail(503, `provider ${providerID} is neither managed nor explicitly unmanaged for quota-router`);
    }
    // A genuinely unmanaged provider keeps the ordinary Codex Router path.
    return { headers: {}, managed: false };
  }

  const base = process.env.QUOTA_ROUTER_URL || fileConfig.url;
  const token = process.env.QUOTA_ROUTER_TOKEN || fileConfig.token;
  const alias = process.env.QUOTA_ROUTER_ALIAS || fileConfig.alias;
  if (!base || !token || !alias) {
    fail(503, "quota-router hook is missing QUOTA_ROUTER_URL/TOKEN/ALIAS");
  }
  const session = sessionID(headers, payload);
  if (!session) {
    fail(400, "quota-router hook could not determine the session");
  }
  let timeoutMs;
  try {
    timeoutMs = controllerTimeoutMs(process.env.QUOTA_ROUTER_TIMEOUT_MS);
  } catch (error) {
    // A deadline that cannot be meant is a configuration error, not a
    // request that failed: the operator has to see the reason of the refusal
    // instead of a mysterious instant failure of every managed request.
    fail(500, error instanceof Error ? error.message : String(error));
  }
  const deadline = controllerSignal(signal, timeoutMs);
  let select;
  let selected;
  try {
    select = await fetch(`${base.replace(/\/$/, "")}/v1/routing/select`, {
      method: "POST",
      headers: { "content-type": "application/json", authorization: `Bearer ${token}` },
      body: JSON.stringify({ version: 1, session_id: session, capabilities: capabilities(payload), override: { model_alias: alias } }),
      signal: deadline.signal,
    });
    // The body of the answer is read under the same deadline as the headers.
    // A Controller that sends the headers and then hangs on the body must not
    // hold the dispatch for as long as the client is willing to wait: the
    // deadline of the hook covers the whole answer of the Controller, not
    // only the moment its headers arrive.
    selected = await select.json().catch((error) => {
      if (deadline.signal.aborted) {
        // An abort is not a broken answer: it is the deadline of the hook or
        // the client that stopped the call, and it has to be reported as
        // such instead of as a decision that could not be read.
        throw error;
      }
      // A body that is not JSON is not a decision. The check of the decision
      // below refuses the request with the status of the answer.
      return {};
    });
  } catch (error) {
    if (deadline.signal.aborted) {
      if (deadline.state.timedOut) {
        fail(504, `quota-router hook did not get a routing decision within ${timeoutMs}ms`);
      }
      fail(503, "quota-router hook was cancelled with the request");
    }
    fail(503, `quota-router hook could not reach the Controller: ${error instanceof Error ? error.message : String(error)}`);
  } finally {
    deadline.done();
  }
  const decision = selected.decision || selected;
  if (!select.ok || !decision.decision_id || !decision.selected_alias) {
    fail(503, `quota-router routing/select failed with status ${select.status}`);
  }
  // The decision has to be the decision of this request: a decision for
  // another alias would bind the dispatch to a route nobody asked for.
  if (decision.selected_alias !== alias) {
    fail(503, `quota-router returned a decision for alias ${decision.selected_alias}, the request asked for ${alias}`);
  }
  // The identity of the decision has to be the identity of the request. The
  // gateway verifies the same pair again before it uses the decision, so a
  // mismatch here is a refusal, not a warning.
  const decidedSession = decision.request?.session_id || decision.session_id;
  if (decidedSession && decidedSession !== session) {
    fail(503, `quota-router returned a decision for another session than the request`);
  }
  // The deployment of the decision is not read here. The gateway reads the
  // decision document of the Controller itself, validates it and binds the
  // request to the deployment the decision selected. A second lookup of the
  // same document would ask the Controller for something the gateway already
  // has to ask for, and it would be a second place where the deployment of a
  // decision could be read differently.
  return {
    headers: {
      [DECISION_HEADER]: decision.decision_id,
      [SESSION_HEADER]: session,
    },
    managed: true,
  };
}

// refuseUnsupportedManagedTransport refuses a transport that a managed
// provider may not use.
//
// The identity of the decision travels in the headers of the HTTP request of
// the dispatch, and the websocket handshake of the router has no place for
// them yet. A managed provider over the websocket transport is therefore
// refused before the connection to the upstream is opened: a managed request
// must never reach an upstream without the decision of the Controller, and a
// decision that cannot be handed over is not a decision.
//
// The refusal happens after the decision was acquired, so the managed request
// is known to the Controller, and before any connection to an upstream is
// opened, so no upstream ever sees it.
export function refuseUnsupportedManagedTransport(provider, decision) {
  if (!decision || decision.managed !== true) {
    // An unmanaged provider keeps the ordinary path of the router.
    return;
  }
  if (String(provider?.transport || "") !== "websocket") {
    return;
  }
  fail(503, "quota-router hook does not support the websocket transport for a managed provider");
}
