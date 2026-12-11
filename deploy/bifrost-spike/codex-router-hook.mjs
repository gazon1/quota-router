import { readFileSync } from "node:fs";

// Reference per-dispatch quota-router hook for Codex Router (#165).
//
// The transport header names are the embedded Bifrost plugin defaults,
// x-quota-decision-id and x-quota-session-id. The gateway reads them from the
// headers of the outbound Bifrost request, so the hook and the gateway use one
// identity contract and neither side needs a per-deployment override.

export const DECISION_HEADER = "x-quota-decision-id";
export const SESSION_HEADER = "x-quota-session-id";

// A provider whose id starts with this prefix belongs to the managed path by
// convention. It is the safety net for a missing managed-provider list: a
// managed provider must never reach its upstream without a Controller
// decision.
const MANAGED_PREFIX = "quota-";

function readHookConfig() {
  try {
    const path = process.env.QUOTA_ROUTER_HOOK_FILE || "/home/max/.codex/codex-router/quota-hook.json";
    const parsed = JSON.parse(readFileSync(path, "utf8"));
    return parsed && typeof parsed === "object" ? parsed : {};
  } catch {
    return {};
  }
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
  const fileConfig = readHookConfig();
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
      fail(503, `provider ${providerID} is neither managed nor explicitly unmanaged for quota-router`);
    }
    // A genuinely unmanaged provider keeps the ordinary Codex Router path.
    return { headers: {}, model: "" };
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
  const select = await fetch(`${base.replace(/\/$/, "")}/v1/routing/select`, {
    method: "POST",
    headers: { "content-type": "application/json", authorization: `Bearer ${token}` },
    body: JSON.stringify({ version: 1, session_id: session, capabilities: capabilities(payload), override: { model_alias: alias } }),
    signal,
  });
  const selected = await select.json().catch(() => ({}));
  const decision = selected.decision || selected;
  if (!select.ok || !decision.decision_id || !decision.selected_alias) {
    fail(503, `quota-router routing/select failed with status ${select.status}`);
  }
  const lookup = await fetch(
    `${base.replace(/\/$/, "")}/v1/alias/decisions/${encodeURIComponent(decision.decision_id)}?session_id=${encodeURIComponent(session)}`,
    { headers: { authorization: `Bearer ${token}` }, signal },
  );
  const doc = await lookup.json().catch(() => ({}));
  if (!lookup.ok || !doc.chosen_deployment || doc.chosen_deployment === "__no_route__") {
    fail(503, `quota-router decision lookup failed with status ${lookup.status}`);
  }
  return {
    headers: {
      [DECISION_HEADER]: decision.decision_id,
      [SESSION_HEADER]: session,
    },
    model: doc.chosen_deployment,
  };
}
