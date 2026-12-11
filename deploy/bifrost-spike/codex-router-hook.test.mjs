import assert from "node:assert/strict";
import { mkdtemp, readFile, writeFile } from "node:fs/promises";
import http from "node:http";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import {
  acquireQuotaDecision,
  controllerTimeoutMs,
  DECISION_HEADER,
  refuseUnsupportedManagedTransport,
  SESSION_HEADER,
} from "./codex-router-hook.mjs";

function listen(handler) {
  return new Promise((resolve) => {
    const server = http.createServer(handler);
    server.listen(0, "127.0.0.1", () => resolve(server));
  });
}

async function hookConfig(t, extra = {}) {
  const dir = await mkdtemp(path.join(tmpdir(), "quota-hook-"));
  const configPath = path.join(dir, "quota-hook.json");
  await writeFile(configPath, JSON.stringify(extra));
  // The environment of the test run must not leak into the hook: the hook
  // reads the URL, the token, the alias and the provider lists from the
  // environment as well as from the file. Every test starts from the same
  // environment and gets it back afterwards.
  const names = [
    "QUOTA_ROUTER_HOOK_FILE",
    "QUOTA_ROUTER_URL",
    "QUOTA_ROUTER_TOKEN",
    "QUOTA_ROUTER_ALIAS",
    "QUOTA_ROUTER_MANAGED_PROVIDERS",
    "QUOTA_ROUTER_UNMANAGED_PROVIDERS",
    "QUOTA_ROUTER_SESSION_ID",
    "QUOTA_ROUTER_TIMEOUT_MS",
  ];
  const saved = new Map(names.map((name) => [name, process.env[name]]));
  for (const name of names) {
    if (name !== "QUOTA_ROUTER_HOOK_FILE") delete process.env[name];
  }
  process.env.QUOTA_ROUTER_HOOK_FILE = configPath;
  t.after(() => {
    for (const [name, value] of saved) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
  });
  return configPath;
}

test("managed provider gets a decision and the Bifrost request carries both headers", async (t) => {
  let selectBody;
  let lookupCalls = 0;
  const controllerPaths = [];
  const controller = await listen((req, res) => {
    controllerPaths.push(req.url);
    if (req.url === "/v1/routing/select") {
      let body = "";
      req.on("data", (chunk) => { body += chunk; });
      req.on("end", () => {
        selectBody = JSON.parse(body);
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ decision: { decision_id: "dec-a", selected_alias: "free-coding" } }));
      });
      return;
    }
    lookupCalls += 1;
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ decision_id: "dec-a", session_id: "sess-a", chosen_deployment: "stub-account-a/anything" }));
  });
  t.after(() => controller.close());

  let received;
  const bifrost = await listen((req, res) => {
    let body = "";
    req.on("data", (chunk) => { body += chunk; });
    req.on("end", () => {
      received = { headers: req.headers, body: JSON.parse(body) };
      res.setHeader("content-type", "application/json");
      res.end(JSON.stringify({ ok: true }));
    });
  });
  t.after(() => bifrost.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  const result = await acquireQuotaDecision({
    provider: { id: "quota-bifrost-dyn" },
    headers: { "session-id": "sess-a" },
    payload: { stream: true, tools: [{ type: "function" }] },
    signal: undefined,
  });
  assert.equal(result.headers[DECISION_HEADER], "dec-a");
  assert.equal(result.headers[SESSION_HEADER], "sess-a");
  assert.deepEqual(Object.keys(result.headers).sort(), [DECISION_HEADER, SESSION_HEADER].sort());
  assert.equal(selectBody.session_id, "sess-a");
  assert.equal(selectBody.capabilities.streaming, true);
  assert.equal(selectBody.capabilities.tool_calling, true);
  // The hook asks the Controller once: the decision document itself is read
  // by the gateway, which needs it anyway to bind the request to the
  // deployment the decision selected.
  assert.deepEqual(controllerPaths, ["/v1/routing/select"]);
  assert.equal(lookupCalls, 0);

  // The headers survive an HTTP hop into the gateway: the plugin reads them
  // from the request headers of the outbound Bifrost request.
  await fetch(`http://127.0.0.1:${bifrost.address().port}/v1/chat/completions`, {
    method: "POST",
    headers: { "content-type": "application/json", ...result.headers },
    body: JSON.stringify({ model: "alias-name" }),
  });
  assert.equal(received.headers[DECISION_HEADER], "dec-a");
  assert.equal(received.headers[SESSION_HEADER], "sess-a");
  // The hook does not rewrite the model of the request: the gateway decides
  // the deployment from the decision document.
  assert.equal(received.body.model, "alias-name");
});

test("two parallel sessions keep their own Controller decisions", async (t) => {
  const seen = [];
  const controller = await listen((req, res) => {
    const url = new URL(req.url, "http://localhost");
    if (url.pathname === "/v1/routing/select") {
      let body = "";
      req.on("data", (chunk) => { body += chunk; });
      req.on("end", () => {
        const session = JSON.parse(body).session_id;
        seen.push(session);
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ decision: { decision_id: `dec-${session}`, selected_alias: "free-coding" } }));
      });
      return;
    }
    const session = url.searchParams.get("session_id");
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ decision_id: `dec-${session}`, session_id: session, chosen_deployment: `stub-account-${session}/anything` }));
  });
  t.after(() => controller.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  const [first, second] = await Promise.all([
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "sess-1" }, payload: {} }),
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "sess-2" }, payload: {} }),
  ]);
  assert.equal(first.headers[SESSION_HEADER], "sess-1");
  assert.equal(second.headers[SESSION_HEADER], "sess-2");
  assert.notEqual(first.headers[DECISION_HEADER], second.headers[DECISION_HEADER]);
  assert.deepEqual(seen.sort(), ["sess-1", "sess-2"]);
});

// The Codex thread header is an identity source of the pinned router: a
// request that carries only that header still gets a decision, and the
// identity is the one of the request itself.
test("a request with only the Codex thread header gets its own decision", async (t) => {
  const seen = [];
  const controller = await listen((req, res) => {
    const url = new URL(req.url, "http://localhost");
    if (url.pathname === "/v1/routing/select") {
      let body = "";
      req.on("data", (chunk) => { body += chunk; });
      req.on("end", () => {
        const session = JSON.parse(body).session_id;
        seen.push(session);
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ decision: { decision_id: `dec-${session}`, selected_alias: "free-coding" } }));
      });
      return;
    }
    const session = url.searchParams.get("session_id");
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ decision_id: `dec-${session}`, session_id: session, chosen_deployment: `stub-account-${session}/anything` }));
  });
  t.after(() => controller.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  const [first, second] = await Promise.all([
    acquireQuotaDecision({
      provider: { id: "quota-bifrost-dyn" },
      headers: { "x-codex-thread-id": "thread-1" },
      payload: {},
      signal: undefined,
    }),
    acquireQuotaDecision({
      provider: { id: "quota-bifrost-dyn" },
      headers: { "x-codex-thread-id": "thread-2" },
      payload: {},
      signal: undefined,
    }),
  ]);

  assert.equal(first.headers[SESSION_HEADER], "thread-1");
  assert.equal(second.headers[SESSION_HEADER], "thread-2");
  assert.equal(first.headers[DECISION_HEADER], "dec-thread-1");
  assert.equal(second.headers[DECISION_HEADER], "dec-thread-2");
  assert.deepEqual(seen.sort(), ["thread-1", "thread-2"]);
});

// The identity sources have one fixed order: the turn metadata of the request
// wins over the identity headers, and malformed metadata falls through to the
// next identity source instead of failing the request.
test("the turn metadata wins over the identity headers", async (t) => {
  let selected = null;
  const controller = await listen((req, res) => {
    const url = new URL(req.url, "http://localhost");
    if (url.pathname === "/v1/routing/select") {
      let body = "";
      req.on("data", (chunk) => { body += chunk; });
      req.on("end", () => {
        selected = JSON.parse(body).session_id;
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ decision: { decision_id: "dec-a", selected_alias: "free-coding" } }));
      });
      return;
    }
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ decision_id: "dec-a", session_id: selected, chosen_deployment: "stub-account-a/anything" }));
  });
  t.after(() => controller.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  const result = await acquireQuotaDecision({
    provider: { id: "quota-bifrost-dyn" },
    headers: {
      "x-codex-turn-metadata": JSON.stringify({ session_id: "session-from-metadata" }),
      "x-codex-thread-id": "thread-from-header",
      "session-id": "session-from-header",
    },
    payload: {},
    signal: undefined,
  });
  assert.equal(selected, "session-from-metadata");
  assert.equal(result.headers[SESSION_HEADER], "session-from-metadata");

  // Malformed metadata falls through to the next identity source.
  const fallback = await acquireQuotaDecision({
    provider: { id: "quota-bifrost-dyn" },
    headers: {
      "x-codex-turn-metadata": "{not json",
      "x-codex-thread-id": "thread-from-header",
    },
    payload: {},
    signal: undefined,
  });
  assert.equal(fallback.headers[SESSION_HEADER], "thread-from-header");
});

test("an explicitly unmanaged provider passes through without a Controller call", async (t) => {
  await hookConfig(t, { unmanaged_providers: ["openai"] });
  const result = await acquireQuotaDecision({ provider: { id: "openai" }, headers: {}, payload: {} });
  assert.deepEqual(result, { headers: {}, managed: false });
});

test("a provider that is in neither list fails closed", async (t) => {
  await hookConfig(t, {
    url: "http://127.0.0.1:1",
    token: "t",
    alias: "a",
    managed_providers: ["quota-bifrost-dyn"],
  });
  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "openai" }, headers: { "session-id": "s" }, payload: {} }),
    /neither managed nor explicitly unmanaged/,
  );
});

test("an unmanaged provider never reaches the Controller", async (t) => {
  let calls = 0;
  const controller = await listen((req, res) => {
    calls += 1;
    res.end("{}");
  });
  t.after(() => controller.close());
  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "t",
    alias: "a",
    managed_providers: ["quota-bifrost-dyn"],
    unmanaged_providers: ["openai"],
  });
  const result = await acquireQuotaDecision({ provider: { id: "openai" }, headers: {}, payload: {} });
  assert.deepEqual(result, { headers: {}, managed: false });
  assert.equal(calls, 0);
});

test("managed-looking provider without a managed list fails closed", async (t) => {
  await hookConfig(t, { url: "http://127.0.0.1:1", token: "t", alias: "a" });
  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "s" }, payload: {} }),
    /not in the quota-router managed list/,
  );
});

test("a provider id that is not in the managed list fails closed", async (t) => {
  await hookConfig(t, {
    url: "http://127.0.0.1:1",
    token: "t",
    alias: "a",
    managed_providers: ["quota-bifrost-dyn"],
  });
  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-other" }, headers: { "session-id": "s" }, payload: {} }),
    /not in the quota-router managed list/,
  );
});

test("a missing provider id fails closed", async (t) => {
  await hookConfig(t, {
    url: "http://127.0.0.1:1",
    token: "t",
    alias: "a",
    managed_providers: ["quota-bifrost-dyn"],
  });
  await assert.rejects(
    acquireQuotaDecision({ provider: {}, headers: { "session-id": "s" }, payload: {} }),
    /could not determine the outbound provider id/,
  );
});

test("managed provider without a session fails closed", async (t) => {
  await hookConfig(t, {
    url: "http://127.0.0.1:1",
    token: "t",
    alias: "a",
    managed_providers: ["quota-bifrost-dyn"],
  });
  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: {}, payload: {} }),
    /could not determine the session/,
  );
});

test("managed provider without Controller config fails closed", async (t) => {
  await hookConfig(t, { managed_providers: ["quota-bifrost-dyn"] });
  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "s" }, payload: {} }),
    /missing QUOTA_ROUTER_URL\/TOKEN\/ALIAS/,
  );
});

test("the production hook has no static session fallback", async () => {
  const source = await readFile(new URL("./codex-router-hook.mjs", import.meta.url), "utf8");
  assert.equal(source.includes("QUOTA_ROUTER_SESSION_ID"), false);
  assert.equal(/fileConfig\.session_id/.test(source), false);
});

// The hook asks the Controller for the routing decision and nothing else. The
// decision document is read by the gateway, which validates it and binds the
// request to the deployment the decision selected.
test("the production hook does not read the decision document itself", async () => {
  const source = await readFile(new URL("./codex-router-hook.mjs", import.meta.url), "utf8");
  assert.equal(source.includes("/v1/alias/decisions/"), false);
});

// A decision for another alias binds the dispatch to a route nobody asked
// for. The hook asks for one alias and refuses a decision of another one.
test("a decision for another alias fails closed", async (t) => {
  const controller = await listen((req, res) => {
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ decision: { decision_id: "dec-a", selected_alias: "other-alias" } }));
  });
  t.after(() => controller.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "sess-a" }, payload: {} }),
    /decision for alias other-alias/,
  );
});

// A decision of another session is not the decision of this request.
test("a decision for another session fails closed", async (t) => {
  const controller = await listen((req, res) => {
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({
      decision: { decision_id: "dec-a", selected_alias: "free-coding", request: { session_id: "other-session" } },
    }));
  });
  t.after(() => controller.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "sess-a" }, payload: {} }),
    /another session/,
  );
});

// The hook must not wait for a hung Controller for as long as the client is
// willing to wait: the call to the Controller has a deadline of its own.
// The deadline of the hook is a delay that has to mean what it says. Node.js
// turns Infinity and every value above the largest delay of a timer into a
// delay of one millisecond, so a value outside of the range would refuse
// every managed request almost at once. The value is checked before the timer
// is created and a value that cannot be meant is a configuration error.
test("a timeout that cannot be meant is refused instead of being used", () => {
  assert.equal(controllerTimeoutMs(undefined), 5000);
  assert.equal(controllerTimeoutMs(""), 5000);
  assert.equal(controllerTimeoutMs("200"), 200);
  assert.equal(controllerTimeoutMs(200), 200);
  for (const value of ["Infinity", "-Infinity", "NaN", "abc", "0", "-1", 0, -1, Number.NaN, Number.POSITIVE_INFINITY, 2147483648, "2147483648"]) {
    assert.throws(() => controllerTimeoutMs(value), /quota-router hook timeout/);
  }
});

test("a managed request with an unusable timeout fails as a configuration error", async (t) => {
  let controllerCalls = 0;
  const controller = await listen((req, res) => {
    controllerCalls += 1;
    res.writeHead(200, { "content-type": "application/json" });
    res.end('{"decision":{"decision_id":"dec-a","selected_alias":"free-coding"}}');
  });
  t.after(() => controller.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });
  process.env.QUOTA_ROUTER_TIMEOUT_MS = "Infinity";

  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "sess-a" }, payload: {} }),
    (error) => {
      assert.equal(error.status, 500);
      assert.match(error.message, /quota-router hook timeout/);
      return true;
    },
  );
  assert.equal(controllerCalls, 0);
});

test("a hung Controller does not hold the dispatch", async (t) => {
  const sockets = [];
  const controller = await listen((req, res) => {
    // The request is received and never answered.
    sockets.push(req.socket);
  });
  t.after(() => {
    controller.close();
    for (const socket of sockets) socket.destroy();
  });

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });
  process.env.QUOTA_ROUTER_TIMEOUT_MS = "200";

  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "sess-a" }, payload: {} }),
    /did not get a routing decision within 200ms/,
  );
});

// The deadline of the hook covers the whole answer of the Controller, not
// only the moment its headers arrive. A Controller that sends the headers and
// then hangs on the body must not hold the dispatch for as long as the client
// is willing to wait.
test("a Controller that hangs on the body does not hold the dispatch", async (t) => {
  const sockets = [];
  const controller = await listen((req, res) => {
    sockets.push(req.socket);
    // The headers of the answer arrive, the body never ends.
    res.writeHead(200, { "content-type": "application/json" });
    res.write('{"decision":{"decision_id":"dec-a"');
  });
  t.after(() => {
    controller.close();
    for (const socket of sockets) socket.destroy();
  });

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });
  process.env.QUOTA_ROUTER_TIMEOUT_MS = "200";

  const started = Date.now();
  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "sess-a" }, payload: {} }),
    /did not get a routing decision within 200ms/,
  );
  // The hook waited for the deadline and not for the body of the answer.
  const elapsed = Date.now() - started;
  if (elapsed > 3000) {
    assert.fail(`the hook waited ${elapsed}ms for the body of the answer`);
  }
});

// The cancellation of the client stops the call to the Controller as well.
test("the cancellation of the client stops the call to the Controller", async (t) => {
  let calls = 0;
  const controller = await listen((req, res) => {
    calls += 1;
  });
  t.after(() => controller.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  const abort = new AbortController();
  const pending = acquireQuotaDecision({
    provider: { id: "quota-bifrost-dyn" },
    headers: { "session-id": "sess-a" },
    payload: {},
    signal: abort.signal,
  });
  // The call to the Controller is in flight when the client goes away.
  await new Promise((resolve) => setTimeout(resolve, 50));
  abort.abort();
  await assert.rejects(pending, /cancelled with the request/);
  assert.equal(calls, 1);
});

// A configuration that cannot be read is reported with its reason instead of
// becoming an empty configuration.
test("a broken configuration file is reported", async (t) => {
  const dir = await mkdtemp(path.join(tmpdir(), "quota-hook-"));
  const configPath = path.join(dir, "quota-hook.json");
  await writeFile(configPath, "{not json");
  const saved = process.env.QUOTA_ROUTER_HOOK_FILE;
  process.env.QUOTA_ROUTER_HOOK_FILE = configPath;
  t.after(() => {
    if (saved === undefined) delete process.env.QUOTA_ROUTER_HOOK_FILE;
    else process.env.QUOTA_ROUTER_HOOK_FILE = saved;
  });

  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "quota-bifrost-dyn" }, headers: { "session-id": "sess-a" }, payload: {} }),
    /is not valid JSON/,
  );
});

test("a missing configuration file is reported", async (t) => {
  const dir = await mkdtemp(path.join(tmpdir(), "quota-hook-"));
  const saved = process.env.QUOTA_ROUTER_HOOK_FILE;
  process.env.QUOTA_ROUTER_HOOK_FILE = path.join(dir, "absent.json");
  t.after(() => {
    if (saved === undefined) delete process.env.QUOTA_ROUTER_HOOK_FILE;
    else process.env.QUOTA_ROUTER_HOOK_FILE = saved;
  });

  await assert.rejects(
    acquireQuotaDecision({ provider: { id: "openai" }, headers: { "session-id": "sess-a" }, payload: {} }),
    /is missing and no provider list is set/,
  );
});

// The hook is only useful if Codex Router puts the headers on the wire. The
// pinned router forwards them as the extra headers of upstreamHeaders; the
// check runs against a checkout of that pinned revision when one is available.
test("the pinned Codex Router applies the extra headers it is handed", async (t) => {
  const src = process.env.CODEX_ROUTER_SRC;
  if (!src) {
    t.skip("CODEX_ROUTER_SRC does not point at a Codex Router checkout");
    return;
  }
  const forwarder = await readFile(path.join(src, "src", "api-forwarder.mjs"), "utf8");
  assert.match(forwarder, /function upstreamHeaders\([^)]*extraHeaders/);
  assert.match(forwarder, /Object\.assign\(headers, extraHeaders\)/);
});

// A refused request must not reach the Controller and must not reach any
// upstream: the refusal happens before the dispatch.
test("a refused request never reaches the Controller or an upstream", async (t) => {
  let calls = 0;
  const controller = await listen((req, res) => {
    calls += 1;
    res.end("{}");
  });
  t.after(() => controller.close());

  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "t",
    alias: "a",
    managed_providers: ["quota-bifrost-dyn"],
  });

  const refused = [
    ["a provider in neither list", { id: "openai" }, { "session-id": "s" }, /neither managed nor explicitly unmanaged/],
    ["a managed-looking provider that is not listed", { id: "quota-bifrost-other" }, { "session-id": "s" }, /not in the quota-router managed list/],
    ["a missing provider id", {}, { "session-id": "s" }, /could not determine the outbound provider id/],
    ["a managed provider without a session", { id: "quota-bifrost-dyn" }, {}, /could not determine the session/],
  ];
  for (const [name, provider, headers, expected] of refused) {
    await assert.rejects(
      acquireQuotaDecision({ provider, headers, payload: {} }),
      expected,
      name,
    );
  }
  assert.equal(calls, 0);
});

// The reference patch is the seam of the dispatch: it asks the hook before
// the router calls the provider and hands the decision headers to the
// upstream request. The patch is applied to the pinned upstream revision, so
// the assertion is about the real dispatch path and not about a copy of it.
test("the reference patch asks the hook before the upstream call of the pinned router", async (t) => {
  const src = process.env.CODEX_ROUTER_SRC;
  if (!src) {
    t.skip("CODEX_ROUTER_SRC does not point at a Codex Router checkout");
    return;
  }
  const { spawnSync } = await import("node:child_process");
  const { mkdtemp, mkdir, copyFile, readFile } = await import("node:fs/promises");

  const patchTool = spawnSync("patch", ["--version"], { encoding: "utf8" });
  if (patchTool.error) {
    t.skip("patch is not installed");
    return;
  }

  const dir = await applyPinnedPatch(src);

  const patched = await readFile(path.join(dir, "src", "api-forwarder.mjs"), "utf8");
  const hookAt = patched.indexOf("await acquireQuotaDecision(");
  if (hookAt < 0) {
    assert.fail("the patched dispatch does not ask the hook");
  }
  const upstreamAt = patched.indexOf("requestGenericProvider(", hookAt);
  if (upstreamAt < 0) {
    assert.fail("the patched dispatch does not call the provider");
  }
  if (hookAt > upstreamAt) {
    assert.fail("the patched dispatch calls the provider before it asks the hook");
  }
  // The refusal of the hook has to reach the client: the dispatch may not
  // swallow the error of the hook between the hook and the provider.
  const between = patched.slice(hookAt, upstreamAt);
  if (/catch\s*\(/.test(between)) {
    assert.fail("the patched dispatch swallows the refusal of the hook");
  }
  // The decision headers have to reach the request that is actually sent
  // upstream, not just some place in the file: the header argument of the
  // upstreamHeaders() call of the provider request has to be the headers of
  // the decision.
  const headersAt = patched.indexOf("upstreamHeaders(", upstreamAt);
  if (headersAt < 0) {
    assert.fail("the patched dispatch does not build the headers of the upstream request");
  }
  const headerArgs = patched.slice(headersAt, patched.indexOf(")", headersAt) + 1);
  if (!/quotaDecision\.headers/.test(headerArgs)) {
    assert.fail(`the upstream request headers do not carry the decision headers: ${headerArgs}`);
  }

  // The patched file has to be valid JavaScript.
  const check = spawnSync(process.execPath, ["--check", path.join(dir, "src", "api-forwarder.mjs")], { encoding: "utf8" });
  if (check.status !== 0) {
    assert.fail(`the patched dispatch does not parse: ${check.stderr}`);
  }
});

// The patched dispatch is executed with the reference hook: the dispatch code
// of the pinned router runs, the refusal of the hook is not swallowed and the
// decision headers reach the upstream request.
async function patchedDispatchSource(t) {
  const src = process.env.CODEX_ROUTER_SRC;
  if (!src) {
    t.skip("CODEX_ROUTER_SRC does not point at a Codex Router checkout");
    return null;
  }
  const { spawnSync } = await import("node:child_process");
  const { mkdtemp, mkdir, copyFile, readFile } = await import("node:fs/promises");
  if (spawnSync("patch", ["--version"], { encoding: "utf8" }).error) {
    t.skip("patch is not installed");
    return null;
  }

  const dir = await applyPinnedPatch(src);
  return await readFile(path.join(dir, "src", "api-forwarder.mjs"), "utf8");
}

// The patch is applied to a copy of the pinned revision. The copy holds every
// file the patch touches, so the patch applies the way it applies to the
// checkout itself.
async function applyPinnedPatch(src) {
  const { spawnSync } = await import("node:child_process");
  const { mkdtemp, mkdir, copyFile, readFile } = await import("node:fs/promises");
  const dir = await mkdtemp(path.join(tmpdir(), "quota-patch-"));
  await mkdir(path.join(dir, "src"), { recursive: true });
  for (const file of ["api-forwarder.mjs", "router.mjs"]) {
    await copyFile(path.join(src, "src", file), path.join(dir, "src", file));
  }
  const patchText = await readFile(new URL("./codex-router-dynamic-hook.patch", import.meta.url), "utf8");
  const applied = spawnSync("patch", ["-p1", "-d", dir], { input: patchText, encoding: "utf8" });
  if (applied.status !== 0) {
    assert.fail(`the reference patch does not apply to the pinned revision: ${applied.stderr || applied.stdout}`);
  }
  return dir;
}

// The real header construction of the pinned router: the function source is
// taken from the patched file and bound to the real modules of the pinned
// checkout, so the outbound headers of the test are built by the router code
// and not by a mock of it.
async function pinnedUpstreamHeaders(src, patched) {
  const { pathToFileURL } = await import("node:url");
  const start = patched.indexOf("function upstreamHeaders(");
  if (start < 0) {
    throw new Error("the pinned router has no upstreamHeaders()");
  }
  // The parameter list carries a default object, so the body starts after the
  // closing parenthesis of the parameters.
  const paramsEnd = patched.indexOf(")", start);
  const bodyStart = patched.indexOf("{", paramsEnd);
  let depth = 0;
  let end = -1;
  for (let i = bodyStart; i < patched.length; i += 1) {
    if (patched[i] === "{") depth += 1;
    if (patched[i] === "}") {
      depth -= 1;
      if (depth === 0) {
        end = i + 1;
        break;
      }
    }
  }
  if (end < 0) {
    throw new Error("the upstreamHeaders() of the pinned router is not closed");
  }
  const source = patched.slice(start, end);
  const module = (name) => import(pathToFileURL(path.join(src, "src", name)).href);
  const [{ VERSION }, { HOP_BY_HOP_HEADERS }, { applyOpenCodeSessionHeaders }, { applyOpenCodeFreeLaneHeaders }] = await Promise.all([
    module("version.mjs"),
    module("http-utils.mjs"),
    module("opencode-session.mjs"),
    module("opencode-free-lane.mjs"),
  ]);
  const build = new Function(
    "HOP_BY_HOP_HEADERS",
    "VERSION",
    "applyOpenCodeSessionHeaders",
    "applyOpenCodeFreeLaneHeaders",
    `${source}; return upstreamHeaders;`,
  );
  return build(HOP_BY_HOP_HEADERS, VERSION, applyOpenCodeSessionHeaders, applyOpenCodeFreeLaneHeaders);
}

// The dispatch block of the patched router: the hook call and the provider
// call that follows it.
function dispatchBlock(patched) {
  const start = patched.indexOf("const quotaDecision = await acquireQuotaDecision(");
  if (start < 0) {
    throw new Error("the patched dispatch does not ask the hook");
  }
  const callAt = patched.indexOf("await requestGenericProvider(", start);
  if (callAt < 0) {
    throw new Error("the patched dispatch does not call the provider");
  }
  let depth = 0;
  let end = -1;
  for (let i = patched.indexOf("(", callAt); i < patched.length; i += 1) {
    if (patched[i] === "(") depth += 1;
    if (patched[i] === ")") {
      depth -= 1;
      if (depth === 0) {
        end = i + 1;
        break;
      }
    }
  }
  if (end < 0) {
    throw new Error("the provider call of the patched dispatch is not closed");
  }
  return patched.slice(start, end) + ";";
}

// The header filter of the patched router: the session and the thread of the
// caller stay in the router, the gateway gets the identity of the decision in
// the transport headers of the hook.
function managedGenericHeadersSource(patched) {
  const start = patched.indexOf("function managedGenericHeaders(");
  if (start < 0) {
    throw new Error("the patched router has no managedGenericHeaders()");
  }
  const bodyStart = patched.indexOf("{", patched.indexOf(")", start));
  let depth = 0;
  let end = -1;
  for (let i = bodyStart; i < patched.length; i += 1) {
    if (patched[i] === "{") depth += 1;
    if (patched[i] === "}") {
      depth -= 1;
      if (depth === 0) {
        end = i + 1;
        break;
      }
    }
  }
  if (end < 0) {
    throw new Error("the managedGenericHeaders() of the patched router is not closed");
  }
  return patched.slice(start, end);
}

// The dispatch of the patched router, executed with the reference hook. The
// state of the run is published, so a test can see what the dispatch reached:
// the upstream request, the websocket connection or nothing at all.
async function patchedDispatch(patched) {
  const upstreamHeaders = await pinnedUpstreamHeaders(process.env.CODEX_ROUTER_SRC, patched);
  const block = dispatchBlock(patched);
  const state = {
    upstreamCalls: 0,
    upstreamHeaders: null,
    upstreamBody: null,
    wsCalls: 0,
    relayed: 0,
  };
  const dispatch = new Function(
    "acquireQuotaDecision",
    "refuseUnsupportedManagedTransport",
    "acquireGenericWebSocketResponses",
    "relayUpstreamResponse",
    "normalized",
    "request",
    "response",
    "controller",
    "requestGenericProvider",
    "upstreamHeaders",
    "route",
    "requestUrl",
    "startedAt",
    "Buffer",
    `${managedGenericHeadersSource(patched)}\nreturn (async () => { ${block} })();`,
  );
  const hook = await import("./codex-router-hook.mjs");
  const call = ({
    provider = { id: "quota-bifrost-dyn" },
    headers = { "session-id": "sess-a" },
    route = "/chat/completions",
  } = {}) => {
    // The state belongs to one dispatch: a refused dispatch is counted on its
    // own, not on the dispatch that ran before it.
    state.upstreamCalls = 0;
    state.upstreamHeaders = null;
    state.upstreamBody = null;
    state.wsCalls = 0;
    state.relayed = 0;
    return dispatch(
      hook.acquireQuotaDecision,
      hook.refuseUnsupportedManagedTransport,
      async () => {
        state.wsCalls += 1;
        return { result: {} };
      },
      async () => {
        state.relayed += 1;
      },
      { provider, body: Buffer.from(JSON.stringify({ model: "alias-name" })), payload: {} },
      { headers, method: "POST" },
      {},
      { signal: undefined },
      async (_id, _url, init) => {
        state.upstreamCalls += 1;
        state.upstreamHeaders = init.headers;
        state.upstreamBody = init.body;
        return { response: {}, dispatcher: null };
      },
      upstreamHeaders,
      route,
      new URL(`http://upstream/v1${route}`),
      Date.now(),
      Buffer,
    );
  };
  return { call, state };
}

test("the patched dispatch hands the decision headers to the upstream request", async (t) => {
  const patched = await patchedDispatchSource(t);
  if (!patched) return;

  let controllerCalls = 0;
  const controller = await listen((req, res) => {
    controllerCalls += 1;
    const url = new URL(req.url, "http://localhost");
    if (url.pathname === "/v1/routing/select") {
      res.setHeader("content-type", "application/json");
      res.end(JSON.stringify({ decision: { decision_id: "dec-a", selected_alias: "free-coding" } }));
      return;
    }
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ decision_id: "dec-a", session_id: "sess-a", chosen_deployment: "stub-account-a/anything" }));
  });
  t.after(() => controller.close());
  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  const { call, state } = await patchedDispatch(patched);

  // A managed provider: the decision headers reach the upstream request and the
  // model of the request is left to the gateway, which reads the decision
  // document of the Controller itself.
  await call();
  if (state.upstreamCalls !== 1) {
    assert.fail(`the upstream was called ${state.upstreamCalls} times, want 1`);
  }
  if (state.upstreamHeaders[DECISION_HEADER] !== "dec-a" || state.upstreamHeaders[SESSION_HEADER] !== "sess-a") {
    assert.fail(`the upstream request headers are ${JSON.stringify(state.upstreamHeaders)}`);
  }
  // The session of the caller stays in the router: the generic provider
  // boundary refuses it, and the gateway gets the identity of the decision
  // in the transport headers of the hook.
  if (state.upstreamHeaders["session-id"] !== undefined) {
    assert.fail(`the session of the caller reached the upstream request: ${JSON.stringify(state.upstreamHeaders)}`);
  }
  if (JSON.parse(state.upstreamBody.toString("utf8")).model !== "alias-name") {
    assert.fail(`the upstream request body is ${state.upstreamBody.toString("utf8")}`);
  }
  // One Controller call per dispatch: the routing decision. The decision
  // document is not fetched twice.
  if (controllerCalls !== 1) {
    assert.fail(`the Controller was asked ${controllerCalls} times, want 1`);
  }

  // Every refused request stops the dispatch before the provider is called:
  // the upstream count of the refused dispatch is zero on its own, and the
  // Controller is not asked either.
  const controllerCallsBefore = controllerCalls;
  const refused = [
    ["a provider in neither list", "openai", { "session-id": "sess-a" }, /neither managed nor explicitly unmanaged/],
    ["a managed-looking provider that is not listed", "quota-bifrost-other", { "session-id": "sess-a" }, /not in the quota-router managed list/],
    ["a managed provider without a session", "quota-bifrost-dyn", {}, /could not determine the session/],
  ];
  for (const [name, providerID, headers, expected] of refused) {
    await assert.rejects(call({ provider: { id: providerID }, headers }), expected, name);
    if (state.upstreamCalls !== 0) {
      assert.fail(`${name} reached the upstream ${state.upstreamCalls} times`);
    }
  }
  if (controllerCalls !== controllerCallsBefore) {
    assert.fail(`a refused request asked the Controller ${controllerCalls - controllerCallsBefore} times`);
  }
});

// The patch changes the dispatch of a managed provider only. An unmanaged
// provider keeps the ordinary passthrough of the router: the headers of the
// caller stay on the upstream request, and the Controller is not asked at
// all, because no decision governs the request.
test("an unmanaged provider keeps its own headers and asks no Controller", async (t) => {
  const patched = await patchedDispatchSource(t);
  if (!patched) return;

  let controllerCalls = 0;
  const controller = await listen((req, res) => {
    controllerCalls += 1;
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ decision: { decision_id: "dec-a", selected_alias: "free-coding" } }));
  });
  t.after(() => controller.close());
  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
    unmanaged_providers: ["openai-unmanaged"],
  });

  const { call, state } = await patchedDispatch(patched);
  await call({
    provider: { id: "openai-unmanaged", generic: true },
    headers: { "session-id": "sess-a", "thread-id": "thread-a" },
  });
  if (state.upstreamCalls !== 1) {
    assert.fail(`the upstream was called ${state.upstreamCalls} times, want 1`);
  }
  // The headers of the caller stay on the upstream request: the patch does
  // not change the dispatch of a provider that no decision governs.
  if (state.upstreamHeaders["session-id"] !== "sess-a" || state.upstreamHeaders["thread-id"] !== "thread-a") {
    assert.fail(`the upstream request headers are ${JSON.stringify(state.upstreamHeaders)}`);
  }
  // No decision governs the request, so no identity of a decision is sent
  // upstream and the Controller is not asked.
  if (state.upstreamHeaders[DECISION_HEADER] !== undefined || state.upstreamHeaders[SESSION_HEADER] !== undefined) {
    assert.fail(`the upstream request headers carry a decision identity: ${JSON.stringify(state.upstreamHeaders)}`);
  }
  if (controllerCalls !== 0) {
    assert.fail(`the Controller was asked ${controllerCalls} times for an unmanaged provider, want 0`);
  }
});

// The websocket transport of a managed provider is refused before the
// connection to the upstream is opened. The identity of the decision travels
// in the headers of an HTTP request, and a websocket handshake has no place
// for it yet, so a managed websocket request may not reach an upstream.
test("a managed websocket provider is refused before the upstream is opened", async (t) => {
  const patched = await patchedDispatchSource(t);
  if (!patched) return;

  let controllerCalls = 0;
  const controller = await listen((req, res) => {
    controllerCalls += 1;
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ decision: { decision_id: "dec-a", selected_alias: "free-coding" } }));
  });
  t.after(() => controller.close());
  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });

  const { call, state } = await patchedDispatch(patched);
  await assert.rejects(
    call({
      provider: { id: "quota-bifrost-dyn", transport: "websocket", protocol: "openai-responses" },
      route: "/responses",
    }),
    /does not support the websocket transport/,
  );
  // No websocket connection and no HTTP request: the refusal happens before
  // the dispatch reaches an upstream.
  assert.equal(state.wsCalls, 0);
  assert.equal(state.upstreamCalls, 0);
  // The decision of the Controller was acquired before the refusal, so the
  // managed request is known to the Controller even though it never reaches
  // an upstream.
  assert.equal(controllerCalls, 1);
});

// An unmanaged provider keeps the ordinary path of the router: its websocket
// transport works as it did before the hook.
test("an unmanaged websocket provider keeps the ordinary path", async (t) => {
  const patched = await patchedDispatchSource(t);
  if (!patched) return;

  let controllerCalls = 0;
  const controller = await listen((req, res) => {
    controllerCalls += 1;
    res.end("{}");
  });
  t.after(() => controller.close());
  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
    unmanaged_providers: ["openai"],
  });

  const { call, state } = await patchedDispatch(patched);
  await call({
    provider: { id: "openai", transport: "websocket", protocol: "openai-responses" },
    route: "/responses",
  });
  // The websocket connection was opened and its answer was relayed, and the
  // Controller was not asked: an unmanaged provider needs no decision.
  assert.equal(state.wsCalls, 1);
  assert.equal(state.relayed, 1);
  assert.equal(state.upstreamCalls, 0);
  assert.equal(controllerCalls, 0);
});

// No managed websocket request reaches an upstream without a decision: both
// the refusal of the hook and the refusal of the transport happen before the
// connection to an upstream is opened.
test("no managed websocket request reaches an upstream without a decision", async (t) => {
  const patched = await patchedDispatchSource(t);
  if (!patched) return;

  const sockets = [];
  const controller = await listen((req, res) => {
    sockets.push(req.socket);
    // The request is received and never answered.
  });
  t.after(() => {
    controller.close();
    for (const socket of sockets) socket.destroy();
  });
  await hookConfig(t, {
    url: `http://127.0.0.1:${controller.address().port}`,
    token: "token",
    alias: "free-coding",
    managed_providers: ["quota-bifrost-dyn"],
  });
  process.env.QUOTA_ROUTER_TIMEOUT_MS = "200";

  const { call, state } = await patchedDispatch(patched);
  // A managed provider whose decision the Controller does not give: the
  // dispatch is refused and no websocket connection is opened.
  await assert.rejects(
    call({
      provider: { id: "quota-bifrost-dyn", transport: "websocket", protocol: "openai-responses" },
      route: "/responses",
    }),
    /did not get a routing decision within 200ms/,
  );
  assert.equal(state.wsCalls, 0);
  assert.equal(state.upstreamCalls, 0);

  // A managed-looking provider that is not in the managed list: the refusal of
  // the hook happens before the decision and before the connection.
  await assert.rejects(
    call({
      provider: { id: "quota-bifrost-other", transport: "websocket", protocol: "openai-responses" },
      route: "/responses",
    }),
    /not in the quota-router managed list/,
  );
  assert.equal(state.wsCalls, 0);
  assert.equal(state.upstreamCalls, 0);
});
