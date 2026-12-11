import assert from "node:assert/strict";
import { mkdtemp, readFile, writeFile } from "node:fs/promises";
import http from "node:http";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import { acquireQuotaDecision, DECISION_HEADER, SESSION_HEADER } from "./codex-router-hook.mjs";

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
  process.env.QUOTA_ROUTER_HOOK_FILE = configPath;
  t.after(() => { delete process.env.QUOTA_ROUTER_HOOK_FILE; });
  return configPath;
}

test("managed provider gets a decision and the Bifrost request carries both headers", async (t) => {
  let selectBody;
  let lookupSession;
  const controller = await listen((req, res) => {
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
    lookupSession = new URL(req.url, "http://localhost").searchParams.get("session_id");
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
  assert.equal(result.model, "stub-account-a/anything");
  assert.equal(result.headers[DECISION_HEADER], "dec-a");
  assert.equal(result.headers[SESSION_HEADER], "sess-a");
  assert.deepEqual(Object.keys(result.headers).sort(), [DECISION_HEADER, SESSION_HEADER].sort());
  assert.equal(selectBody.session_id, "sess-a");
  assert.equal(selectBody.capabilities.streaming, true);
  assert.equal(selectBody.capabilities.tool_calling, true);
  assert.equal(lookupSession, "sess-a");

  // The headers survive an HTTP hop into the gateway: the plugin reads them
  // from the request headers of the outbound Bifrost request.
  await fetch(`http://127.0.0.1:${bifrost.address().port}/v1/chat/completions`, {
    method: "POST",
    headers: { "content-type": "application/json", ...result.headers },
    body: JSON.stringify({ model: result.model }),
  });
  assert.equal(received.headers[DECISION_HEADER], "dec-a");
  assert.equal(received.headers[SESSION_HEADER], "sess-a");
  assert.equal(received.body.model, "stub-account-a/anything");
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
  assert.equal(first.model, "stub-account-sess-1/anything");
  assert.equal(second.model, "stub-account-sess-2/anything");
  assert.deepEqual(seen.sort(), ["sess-1", "sess-2"]);
});

test("an explicitly unmanaged provider passes through without a Controller call", async (t) => {
  await hookConfig(t, { unmanaged_providers: ["openai"] });
  const result = await acquireQuotaDecision({ provider: { id: "openai" }, headers: {}, payload: {} });
  assert.deepEqual(result, { headers: {}, model: "" });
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
  assert.deepEqual(result, { headers: {}, model: "" });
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

  const dir = await mkdtemp(path.join(tmpdir(), "quota-patch-"));
  await mkdir(path.join(dir, "src"), { recursive: true });
  await copyFile(path.join(src, "src", "api-forwarder.mjs"), path.join(dir, "src", "api-forwarder.mjs"));
  const patchText = await readFile(new URL("./codex-router-dynamic-hook.patch", import.meta.url), "utf8");

  const applied = spawnSync("patch", ["-p1", "-d", dir], { input: patchText, encoding: "utf8" });
  if (applied.status !== 0) {
    t.Fatalf("the reference patch does not apply to the pinned revision: %s", applied.stderr || applied.stdout);
  }

  const patched = await readFile(path.join(dir, "src", "api-forwarder.mjs"), "utf8");
  const hookAt = patched.indexOf("await acquireQuotaDecision(");
  if (hookAt < 0) {
    t.Fatal("the patched dispatch does not ask the hook");
  }
  const upstreamAt = patched.indexOf("requestGenericProvider(", hookAt);
  if (upstreamAt < 0) {
    t.Fatal("the patched dispatch does not call the provider");
  }
  if (hookAt > upstreamAt) {
    t.Fatal("the patched dispatch calls the provider before it asks the hook");
  }
  // The refusal of the hook has to reach the client: the dispatch may not
  // swallow the error of the hook between the hook and the provider.
  const between = patched.slice(hookAt, upstreamAt);
  if (/catch\s*\(/.test(between)) {
    t.Fatal("the patched dispatch swallows the refusal of the hook");
  }
  if (!/quotaDecision\.headers/.test(patched)) {
    t.Fatal("the patched dispatch does not hand the decision headers to the upstream request");
  }

  // The patched file has to be valid JavaScript.
  const check = spawnSync(process.execPath, ["--check", path.join(dir, "src", "api-forwarder.mjs")], { encoding: "utf8" });
  if (check.status !== 0) {
    t.Fatalf("the patched dispatch does not parse: %s", check.stderr);
  }
});
