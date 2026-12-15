// The Codex Router side of the managed path (issue #166).
//
// The client is the part of the router that the upstream release owns: it
// asks the hook for the decision of one dispatch and sends the request with
// the identity of that decision. The hook itself is the reference
// implementation of the upstream extension point
// (deploy/bifrost-spike/codex-router-hook.mjs), so the proof exercises the
// code that the release will carry and not a re-implementation of it.
//
// The client reads the turns to send from a file of one JSON array and
// writes one JSON object per request to the standard output. An entry is
// either the session id itself or an object {"session": ..., "turn": ...}:
// two turns of one session are two entries with the same session, and the
// turn is only a label that lets the proof tell the turns of one session
// apart. It never prints a prompt, an answer or a credential: only the
// identity of the decision and the status of the dispatch.
//
// An entry may carry "cancel": true. Such a dispatch asks for its own
// decision like every other one, reads the first event of the answer and
// then leaves: the caller of a managed request is allowed to walk away, and
// the proof measures what the walk away does to the other dispatches and to
// the upstream of the cancelled one.
import { readFileSync } from "node:fs";

import { acquireQuotaDecision } from "../bifrost-spike/codex-router-hook.mjs";

const GATEWAY = process.env.GATEWAY_URL || "";
const MODEL = process.env.GATEWAY_MODEL || "";
const VIRTUAL_KEY = process.env.BIFROST_VIRTUAL_KEY || "";
const PROVIDER_ID = process.env.GATEWAY_PROVIDER_ID || "quota-bifrost";
const SESSIONS_FILE = process.argv[2] || "";

if (!GATEWAY || !MODEL || !SESSIONS_FILE) {
  console.error("the hook client needs GATEWAY_URL, GATEWAY_MODEL and a file of sessions");
  process.exit(2);
}

const entries = JSON.parse(readFileSync(SESSIONS_FILE, "utf8"));

// The turn of an entry: the session it belongs to and the label that tells
// it apart from the other turns of the same session.
function turnOf(entry) {
  if (entry && typeof entry === "object") {
    return {
      session: String(entry.session || ""),
      turn: String(entry.turn ?? ""),
      cancel: entry.cancel === true,
      stream: entry.stream === true,
      continuation: entry.continuation === true,
      responses: entry.responses === true,
    };
  }
  return { session: String(entry || ""), turn: "", cancel: false, stream: false, continuation: false, responses: false };
}

// One dispatch: the decision of the controller first, the request after it.
// The decision is never reused and never shared: every dispatch asks for its
// own decision of its own session.
async function dispatch(entry) {
  const { session, turn, cancel, stream, continuation, responses } = turnOf(entry);
  let decision;
  try {
    decision = await acquireQuotaDecision({
      provider: { id: PROVIDER_ID },
      headers: { "x-codex-session-id": session },
      payload: { client_metadata: { session_id: session } },
    });
  } catch (error) {
    return { session, status: 0, decision_id: "", error: String(error && error.message ? error.message : error) };
  }
  if (cancel) {
    return dispatchAndLeave(session, turn, decision);
  }
  if (stream) {
    return dispatchStreaming(session, turn, decision);
  }
  if (continuation) {
    return dispatchContinuation(session, turn, decision);
  }
  if (responses) {
    return dispatchResponses(session, turn, decision);
  }
  const response = await fetch(`${GATEWAY.replace(/\/$/, "")}/v1/chat/completions`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-bf-vk": VIRTUAL_KEY,
      ...decision.headers,
    },
    body: JSON.stringify({
      model: MODEL,
      messages: [{ role: "user", content: "ping" }],
      max_tokens: 8,
    }),
  });
  // The body of a refusal is the reason of the refusal and no secret of the
  // request: it names the error of the gateway and nothing else.
  const body = await response.text();
  let reason = "";
  if (response.status !== 200) {
    try {
      const parsed = JSON.parse(body);
      reason = (parsed.error && (parsed.error.message || parsed.error.type)) || body.slice(0, 200);
    } catch {
      reason = body.slice(0, 200);
    }
  }
  return {
    session,
    turn,
    status: response.status,
    decision_id: decision.headers["x-qr-did"] || "",
    managed: decision.managed === true,
    reason,
  };
}

// One dispatch that reads the whole stream of the answer: the client stays
// and the events of the stream arrive one by one.
async function dispatchStreaming(session, turn, decision) {
  const response = await fetch(`${GATEWAY.replace(/\/$/, "")}/v1/chat/completions`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-bf-vk": VIRTUAL_KEY,
      ...decision.headers,
    },
    body: JSON.stringify({
      model: MODEL,
      messages: [{ role: "user", content: "ping" }],
      max_tokens: 8,
      stream: true,
    }),
  });
  if (response.status !== 200) {
    const body = await response.text();
    return { session, turn, status: response.status, decision_id: decision.headers["x-qr-did"] || "", reason: body.slice(0, 200) };
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  let events = 0;
  let terminal = false;
  for (;;) {
    const chunk = await reader.read();
    if (chunk.done) {
      break;
    }
    buffer += decoder.decode(chunk.value, { stream: true });
    let index = buffer.indexOf("\n\n");
    while (index >= 0) {
      const block = buffer.slice(0, index);
      buffer = buffer.slice(index + 2);
      if (block.startsWith("data:")) {
        events += 1;
        if (block.includes("[DONE]")) {
          terminal = true;
        }
      }
      index = buffer.indexOf("\n\n");
    }
  }
  return { session, turn, status: response.status, decision_id: decision.headers["x-qr-did"] || "", streamed: true, events, terminal };
}

// One dispatch that leaves in the middle of the answer: the first event of
// the stream is read and the request is aborted. The abort is the walk away
// of the caller, and the gateway has to close the upstream request it owns.
async function dispatchAndLeave(session, turn, decision) {
  const controller = new AbortController();
  let response;
  try {
    response = await fetch(`${GATEWAY.replace(/\/$/, "")}/v1/chat/completions`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-bf-vk": VIRTUAL_KEY,
        ...decision.headers,
      },
      body: JSON.stringify({
        model: MODEL,
        messages: [{ role: "user", content: "ping" }],
        max_tokens: 8,
        stream: true,
      }),
      signal: controller.signal,
    });
  } catch (error) {
    return { session, turn, status: 0, decision_id: decision.headers["x-qr-did"] || "", error: String(error && error.message ? error.message : error) };
  }
  if (response.status !== 200) {
    const body = await response.text();
    return { session, turn, status: response.status, decision_id: decision.headers["x-qr-did"] || "", cancelled: false, reason: body.slice(0, 200) };
  }
  const reader = response.body.getReader();
  let events = 0;
  try {
    const first = await reader.read();
    if (!first.done) {
      events = 1;
    }
  } catch (error) {
    return { session, turn, status: response.status, decision_id: decision.headers["x-qr-did"] || "", cancelled: false, events, error: String(error && error.message ? error.message : error) };
  }
  // The caller leaves: the request is aborted and the body is closed.
  controller.abort();
  try {
    await reader.cancel();
  } catch {
    // The body is already closed by the abort: nothing is left to close.
  }
  return { session, turn, status: response.status, decision_id: decision.headers["x-qr-did"] || "", cancelled: true, events };
}

const results = await Promise.all(entries.map((entry) => dispatch(entry)));
for (const result of results) {
  console.log(JSON.stringify(result));
}

// One continuation cycle: the first turn asks for a tool, the answer
// carries the tool call, and the second turn sends the history of the
// conversation - the tool call and the result of the tool - back to the
// gateway. The identity of the tool call has to survive the round trip.
async function dispatchContinuation(session, turn, decision) {
  const tools = [{ type: "function", function: { name: "read_file", parameters: {} } }];
  const first = await fetch(`${GATEWAY.replace(/\/$/, "")}/v1/chat/completions`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-bf-vk": VIRTUAL_KEY,
      ...decision.headers,
    },
    body: JSON.stringify({
      model: MODEL,
      messages: [{ role: "user", content: "ping" }],
      max_tokens: 8,
      tools,
    }),
  });
  let tool = null;
  try {
    const body = await first.json();
    const message = body && body.choices && body.choices[0] ? body.choices[0].message : null;
    const calls = message && message.tool_calls ? message.tool_calls : [];
    if (calls.length > 0) {
      tool = {
        id: String(calls[0].id || ""),
        name: String(calls[0].function ? calls[0].function.name : ""),
        arguments: String(calls[0].function ? calls[0].function.arguments : ""),
      };
    }
  } catch (error) {
    return { session, turn, status: first.status, decision_id: decision.headers["x-qr-did"] || "", error: String(error && error.message ? error.message : error) };
  }
  if (!tool) {
    return { session, turn, status: first.status, decision_id: decision.headers["x-qr-did"] || "", tool: null };
  }
  // The second turn of the cycle asks for its own decision: every dispatch
  // of the run is its own.
  let second;
  try {
    second = await acquireQuotaDecision({
      provider: { id: PROVIDER_ID },
      headers: { "x-codex-session-id": session },
      payload: { client_metadata: { session_id: session } },
    });
  } catch (error) {
    return { session, turn, status: first.status, decision_id: decision.headers["x-qr-did"] || "", tool, error: String(error && error.message ? error.message : error) };
  }
  const response = await fetch(`${GATEWAY.replace(/\/$/, "")}/v1/chat/completions`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-bf-vk": VIRTUAL_KEY,
      ...second.headers,
    },
    body: JSON.stringify({
      model: MODEL,
      messages: [
        { role: "user", content: "ping" },
        { role: "assistant", content: null, tool_calls: [{ id: tool.id, type: "function", function: { name: tool.name, arguments: tool.arguments } }] },
        { role: "tool", tool_call_id: tool.id, content: "ok" },
      ],
      max_tokens: 8,
      tools,
    }),
  });
  return {
    session,
    turn,
    status: response.status,
    first_status: first.status,
    decision_id: decision.headers["x-qr-did"] || "",
    continuation_decision_id: second.headers["x-qr-did"] || "",
    tool,
  };
}

// One dispatch over the Responses surface of the gateway: the surface the
// Codex Router speaks natively. The decision of the dispatch is the same
// one as the decision of every other dispatch.
async function dispatchResponses(session, turn, decision) {
  const response = await fetch(`${GATEWAY.replace(/\/$/, "")}/v1/responses`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-bf-vk": VIRTUAL_KEY,
      ...decision.headers,
    },
    body: JSON.stringify({
      model: MODEL,
      input: "ping",
      max_output_tokens: 8,
    }),
  });
  const body = await response.text();
  let reason = "";
  let answer = "";
  try {
    const parsed = JSON.parse(body);
    answer = String(parsed.id || "");
    if (response.status !== 200) {
      reason = (parsed.error && (parsed.error.message || parsed.error.type)) || body.slice(0, 200);
    }
  } catch {
    reason = body.slice(0, 200);
  }
  return {
    session,
    turn,
    status: response.status,
    decision_id: decision.headers["x-qr-did"] || "",
    responses_id: answer,
    reason,
  };
}
