/**
 * Local fake ModelProxy for pi-runner smoke tests.
 *
 * The runner is pointed at this server via `init.proxy_url` (the runner's
 * `proxy_url` is `server.url + "/v1/test-token"`). It records every model
 * request and answers with the wire format the request URL asks for:
 *
 *   - path ending in `/messages`         -> Anthropic Messages SSE
 *   - path ending in `/chat/completions` -> OpenAI Chat Completions SSE
 *
 * Responses are scripted per request with `new FakeModel({ script: [...] })`
 * or `model.enqueue(step)`. Each step is either an object:
 *
 *   { text: "hello", toolCall: { name, args, id } }  // text and/or one tool call
 *   { hang: true, text: "partial" }                  // stream text then stall (cancel test)
 *
 * or a function `(request, index) => step`. When the script is exhausted a
 * small default answers with a tool call until the request contains a tool
 * result, then answers with a final text.
 */
import http from "node:http";

export const WIRE = Object.freeze({
  ANTHROPIC: "anthropic-messages",
  OPENAI: "openai-completions",
});

export const DEFAULT_USAGE = Object.freeze({
  inputTokens: 3200,
  cachedTokens: 1800,
  outputTokens: 640,
});

export const DEFAULT_TOOL_CALL = Object.freeze({
  name: "read_code_slice",
  args: { path: "src/parser.c", start_line: 1, end_line: 120 },
  id: "toolu_fake_1",
});

export class FakeModel {
  /**
   * @param {{ script?: Array<object | Function> }} [options]
   */
  constructor(options = {}) {
    this.script = [...(options.script ?? [])];
    /** Every model request, in arrival order. */
    this.requests = [];
    this.server = null;
    /** Base URL without a path, e.g. http://127.0.0.1:54321 */
    this.url = null;
    this.port = null;
    this.abortedCount = 0;
    this._cursor = 0;
    this._activeResponses = new Set();
    this._sockets = new Set();
    this._closed = false;
  }

  enqueue(step) {
    this.script.push(step);
    return this;
  }

  async start() {
    if (this.server !== null) return this;
    this.server = http.createServer((req, res) => {
      this._handle(req, res).catch((error) => {
        if (!res.headersSent) {
          res.writeHead(500, { "content-type": "application/json" });
        }
        if (!res.writableEnded) {
          res.end(JSON.stringify({ error: { type: "api_error", message: `fake-model: ${String(error)}` } }));
        }
      });
    });
    this.server.on("connection", (socket) => {
      this._sockets.add(socket);
      socket.on("close", () => this._sockets.delete(socket));
    });
    await new Promise((resolve, reject) => {
      const onError = (error) => reject(error);
      this.server.once("error", onError);
      this.server.listen(0, "127.0.0.1", () => {
        this.server.off("error", onError);
        resolve();
      });
    });
    const address = this.server.address();
    this.port = address.port;
    this.url = `http://127.0.0.1:${this.port}`;
    return this;
  }

  /** Resolves once `count` requests have arrived. */
  async waitForRequests(count, { timeoutMs = 20000 } = {}) {
    const deadline = Date.now() + timeoutMs;
    while (this.requests.length < count) {
      if (Date.now() > deadline) {
        throw new Error(`fake-model: timed out waiting for ${count} request(s); saw ${this.requests.length}`);
      }
      await new Promise((resolve) => setTimeout(resolve, 10));
    }
    return this.requests;
  }

  async close() {
    if (this._closed) return;
    this._closed = true;
    const server = this.server;
    this.server = null;
    if (server === null) return;
    for (const res of this._activeResponses) {
      try {
        res.destroy();
      } catch {
        // already gone
      }
    }
    this._activeResponses.clear();
    server.closeAllConnections?.();
    for (const socket of this._sockets) {
      try {
        socket.destroy();
      } catch {
        // already gone
      }
    }
    this._sockets.clear();
    await new Promise((resolve) => {
      const timer = setTimeout(resolve, 500);
      server.close(() => {
        clearTimeout(timer);
        resolve();
      });
    });
  }

  async _handle(req, res) {
    this._activeResponses.add(res);
    const dropActive = () => this._activeResponses.delete(res);
    res.once("close", dropActive);
    res.once("error", () => {});
    req.on("error", () => {});

    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const raw = Buffer.concat(chunks).toString("utf8");
    let body = null;
    let parseError = null;
    try {
      body = raw.length > 0 ? JSON.parse(raw) : null;
    } catch (error) {
      parseError = error;
    }

    const parsedUrl = new URL(req.url ?? "/", "http://127.0.0.1");
    const wire = detectWire(parsedUrl.pathname, body);
    const record = {
      index: this.requests.length,
      method: req.method,
      url: req.url,
      path: parsedUrl.pathname,
      headers: req.headers,
      body,
      wire,
      aborted: false,
      receivedAt: Date.now(),
    };
    if (parseError !== null) record.rawBody = raw;
    this.requests.push(record);

    if (parseError !== null) {
      this._writeJson(res, 400, {
        error: { type: "invalid_request_error", message: `fake-model: invalid JSON request body: ${parseError.message}` },
      });
      return;
    }
    if (req.method !== "POST") {
      this._writeJson(res, 405, { error: { type: "invalid_request_error", message: "fake-model: POST only" } });
      return;
    }
    if (wire === null) {
      this._writeJson(res, 400, {
        error: { type: "invalid_request_error", message: `fake-model: unrecognized wire path ${parsedUrl.pathname}` },
      });
      return;
    }

    const step = normalizeStep(this._nextStep(record), record);
    if (wire === WIRE.ANTHROPIC) {
      await this._respondAnthropic(res, record, step);
    } else {
      await this._respondOpenAI(res, record, step);
    }
  }

  _nextStep(record) {
    const index = this._cursor;
    this._cursor += 1;
    let step = index < this.script.length ? this.script[index] : undefined;
    if (typeof step === "function") step = step(record, index);
    if (step === undefined || step === null) step = defaultStep(record);
    return step;
  }

  _writeJson(res, status, payload) {
    if (res.headersSent || res.writableEnded || res.destroyed) return;
    res.writeHead(status, { "content-type": "application/json" });
    res.end(JSON.stringify(payload));
  }

  async _respondAnthropic(res, record, step) {
    res.writeHead(200, {
      "content-type": "text/event-stream; charset=utf-8",
      "cache-control": "no-cache",
      connection: "keep-alive",
    });
    res.flushHeaders?.();

    const send = (event, data) => {
      if (res.writableEnded || res.destroyed) return;
      res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    };
    const id = `msg_fake_${record.index + 1}`;

    send("message_start", {
      type: "message_start",
      message: {
        id,
        type: "message",
        role: "assistant",
        model: step.model,
        content: [],
        stop_reason: null,
        stop_sequence: null,
        usage: {
          input_tokens: step.usage.inputTokens,
          output_tokens: 0,
          cache_read_input_tokens: step.usage.cachedTokens,
          cache_creation_input_tokens: 0,
        },
      },
    });

    let blockIndex = 0;
    if (step.text.length > 0 || (step.toolCall === null && !step.hang)) {
      send("content_block_start", {
        type: "content_block_start",
        index: blockIndex,
        content_block: { type: "text", text: "" },
      });
      if (step.text.length > 0) {
        send("content_block_delta", {
          type: "content_block_delta",
          index: blockIndex,
          delta: { type: "text_delta", text: step.text },
        });
      }
      send("content_block_stop", { type: "content_block_stop", index: blockIndex });
      blockIndex += 1;
    }

    if (step.toolCall !== null) {
      const { id: callId, name, args } = step.toolCall;
      send("content_block_start", {
        type: "content_block_start",
        index: blockIndex,
        content_block: { type: "tool_use", id: callId, name, input: {} },
      });
      // Split the JSON in two deltas so the SDK has to concatenate partial_json.
      const json = JSON.stringify(args);
      const mid = Math.ceil(json.length / 2);
      for (const partial of [json.slice(0, mid), json.slice(mid)]) {
        send("content_block_delta", {
          type: "content_block_delta",
          index: blockIndex,
          delta: { type: "input_json_delta", partial_json: partial },
        });
      }
      send("content_block_stop", { type: "content_block_stop", index: blockIndex });
      blockIndex += 1;
    }

    if (step.hang) {
      const outcome = await waitForAbortOrTimeout(res, step.delayMs);
      if (outcome === "aborted" || res.destroyed || res.writableEnded) {
        if (outcome === "aborted") {
          record.aborted = true;
          this.abortedCount += 1;
        }
        return;
      }
    }

    send("message_delta", {
      type: "message_delta",
      delta: {
        stop_reason: step.stopReason ?? (step.toolCall !== null ? "tool_use" : "end_turn"),
        stop_sequence: null,
      },
      usage: { output_tokens: step.usage.outputTokens },
    });
    send("message_stop", { type: "message_stop" });
    if (!res.writableEnded && !res.destroyed) res.end();
  }

  async _respondOpenAI(res, record, step) {
    res.writeHead(200, {
      "content-type": "text/event-stream; charset=utf-8",
      "cache-control": "no-cache",
      connection: "keep-alive",
    });
    res.flushHeaders?.();

    const id = `chatcmpl-fake-${record.index + 1}`;
    const created = Math.floor(Date.now() / 1000);
    const base = { id, object: "chat.completion.chunk", created, model: step.model };
    const send = (chunk) => {
      if (res.writableEnded || res.destroyed) return;
      res.write(`data: ${JSON.stringify(chunk)}\n\n`);
    };

    if (step.text.length > 0 || (step.toolCall === null && !step.hang)) {
      send({
        ...base,
        choices: [{ index: 0, delta: { role: "assistant", content: step.text }, finish_reason: null }],
      });
    }

    if (step.toolCall !== null) {
      const { id: callId, name, args } = step.toolCall;
      const json = JSON.stringify(args);
      const mid = Math.ceil(json.length / 2);
      send({
        ...base,
        choices: [
          {
            index: 0,
            delta: {
              role: "assistant",
              content: null,
              tool_calls: [{ index: 0, id: callId, type: "function", function: { name, arguments: json.slice(0, mid) } }],
            },
            finish_reason: null,
          },
        ],
      });
      send({
        ...base,
        choices: [
          {
            index: 0,
            delta: { tool_calls: [{ index: 0, function: { arguments: json.slice(mid) } }] },
            finish_reason: null,
          },
        ],
      });
    }

    if (step.hang) {
      const outcome = await waitForAbortOrTimeout(res, step.delayMs);
      if (outcome === "aborted" || res.destroyed || res.writableEnded) {
        if (outcome === "aborted") {
          record.aborted = true;
          this.abortedCount += 1;
        }
        return;
      }
    }

    send({
      ...base,
      choices: [
        {
          index: 0,
          delta: {},
          finish_reason: step.stopReason ?? (step.toolCall !== null ? "tool_calls" : "stop"),
        },
      ],
    });
    send({
      ...base,
      choices: [],
      usage: {
        prompt_tokens: step.usage.inputTokens + step.usage.cachedTokens,
        completion_tokens: step.usage.outputTokens,
        total_tokens: step.usage.inputTokens + step.usage.cachedTokens + step.usage.outputTokens,
        prompt_tokens_details: { cached_tokens: step.usage.cachedTokens },
      },
    });
    if (!res.writableEnded && !res.destroyed) {
      res.write("data: [DONE]\n\n");
      res.end();
    }
  }
}

function defaultStep(record) {
  if (hasToolResult(record.body, record.wire)) {
    return { text: "FINAL: tool result received." };
  }
  return { text: "Let me inspect the code.", toolCall: DEFAULT_TOOL_CALL };
}

function normalizeStep(step, record) {
  const usage = { ...DEFAULT_USAGE, ...(step.usage ?? {}) };
  const toolCall =
    step.toolCall === undefined || step.toolCall === null
      ? null
      : {
          id: step.toolCall.id ?? `toolu_fake_${record.index + 1}`,
          name: step.toolCall.name,
          args: step.toolCall.args ?? {},
        };
  const model =
    typeof record.body?.model === "string" && record.body.model.length > 0
      ? record.body.model
      : "claude-sonnet-4";
  return {
    text: typeof step.text === "string" ? step.text : "",
    toolCall,
    hang: step.hang === true,
    delayMs: typeof step.delayMs === "number" ? step.delayMs : 60000,
    stopReason: typeof step.stopReason === "string" ? step.stopReason : undefined,
    usage,
    model,
  };
}

/** Resolves "aborted" when the client closes the response, "timeout" otherwise. */
function waitForAbortOrTimeout(res, ms) {
  return new Promise((resolve) => {
    let settled = false;
    const finish = (outcome) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      res.off("close", onClose);
      res.off("error", onClose);
      resolve(outcome);
    };
    const onClose = () => finish("aborted");
    const timer = setTimeout(() => finish("timeout"), ms);
    timer.unref?.();
    res.once("close", onClose);
    res.once("error", onClose);
  });
}

// ---------------------------------------------------------------------------
// Wire inspection helpers (shared by tests; tolerant of Anthropic vs OpenAI)
// ---------------------------------------------------------------------------

/** Best-effort wire detection from the request path, falling back to body shape. */
export function detectWire(pathname, body) {
  if (pathname.endsWith("/chat/completions")) return WIRE.OPENAI;
  if (pathname.endsWith("/messages")) return WIRE.ANTHROPIC;
  const tools = Array.isArray(body?.tools) ? body.tools : [];
  if (tools.length > 0) {
    if (tools[0]?.input_schema !== undefined || typeof tools[0]?.name === "string") return WIRE.ANTHROPIC;
    if (tools[0]?.function !== undefined) return WIRE.OPENAI;
  }
  if (body?.stream_options !== undefined) return WIRE.OPENAI;
  if (body?.system !== undefined) return WIRE.ANTHROPIC;
  return null;
}

function wireOf(body, wire) {
  return wire ?? detectWire("", body) ?? WIRE.ANTHROPIC;
}

/** Tool names advertised in a model request, in wire order. */
export function getToolNames(body, wire) {
  const tools = Array.isArray(body?.tools) ? body.tools : [];
  const resolved = wireOf(body, wire);
  return tools
    .map((tool) => (resolved === WIRE.OPENAI ? tool?.function?.name ?? tool?.name : tool?.name ?? tool?.function?.name))
    .filter((name) => typeof name === "string" && name.length > 0);
}

function contentText(content) {
  if (typeof content === "string") return content;
  if (Array.isArray(content)) {
    return content
      .map((block) => (typeof block === "string" ? block : typeof block?.text === "string" ? block.text : ""))
      .filter((text) => text.length > 0)
      .join("\n");
  }
  if (content === undefined || content === null) return "";
  return JSON.stringify(content);
}

/** System prompt text carried by a model request (Anthropic `system` or OpenAI system message). */
export function getSystemText(body, wire) {
  const resolved = wireOf(body, wire);
  if (resolved === WIRE.ANTHROPIC) {
    const system = body?.system;
    if (typeof system === "string") return system;
    if (Array.isArray(system)) {
      return system
        .map((block) => (typeof block === "string" ? block : typeof block?.text === "string" ? block.text : ""))
        .filter((text) => text.length > 0)
        .join("\n");
    }
    return "";
  }
  const messages = Array.isArray(body?.messages) ? body.messages : [];
  return messages
    .filter((message) => message?.role === "system" || message?.role === "developer")
    .map((message) => contentText(message.content))
    .filter((text) => text.length > 0)
    .join("\n");
}

/** Whether the request transcript already carries a tool result. */
export function hasToolResult(body, wire) {
  return getToolResults(body, wire).length > 0;
}

/**
 * Tool results present in the request transcript.
 * @returns {Array<{ callId: string | null, contentText: string }>}
 */
export function getToolResults(body, wire) {
  const messages = Array.isArray(body?.messages) ? body.messages : [];
  const resolved = wireOf(body, wire);
  const results = [];
  if (resolved === WIRE.OPENAI) {
    for (const message of messages) {
      if (message?.role === "tool" || typeof message?.tool_call_id === "string") {
        results.push({
          callId: typeof message.tool_call_id === "string" ? message.tool_call_id : null,
          contentText: contentText(message.content),
        });
      }
    }
    return results;
  }
  for (const message of messages) {
    if (!Array.isArray(message?.content)) continue;
    for (const block of message.content) {
      if (block?.type === "tool_result") {
        results.push({
          callId: typeof block.tool_use_id === "string" ? block.tool_use_id : null,
          contentText: contentText(block.content),
        });
      }
    }
  }
  return results;
}

/**
 * Tool calls made by the assistant in the request transcript.
 * @returns {Array<{ id: string | null, name: string | null }>}
 */
export function getAssistantToolCalls(body, wire) {
  const messages = Array.isArray(body?.messages) ? body.messages : [];
  const resolved = wireOf(body, wire);
  const calls = [];
  if (resolved === WIRE.OPENAI) {
    for (const message of messages) {
      if (message?.role !== "assistant" || !Array.isArray(message.tool_calls)) continue;
      for (const call of message.tool_calls) {
        calls.push({
          id: typeof call?.id === "string" ? call.id : null,
          name: call?.function?.name ?? null,
        });
      }
    }
    return calls;
  }
  for (const message of messages) {
    if (message?.role !== "assistant" || !Array.isArray(message.content)) continue;
    for (const block of message.content) {
      if (block?.type === "tool_use") {
        calls.push({
          id: typeof block.id === "string" ? block.id : null,
          name: typeof block.name === "string" ? block.name : null,
        });
      }
    }
  }
  return calls;
}

/** Upper-case auth-relevant headers for placeholder assertions. */
export function getAuthHeaders(headers = {}) {
  const found = {};
  for (const [name, value] of Object.entries(headers)) {
    const lower = name.toLowerCase();
    if (lower === "authorization" || lower === "x-api-key" || lower === "api-key" || lower === "x-goog-api-key") {
      found[lower] = Array.isArray(value) ? value.join(",") : String(value);
    }
  }
  return found;
}
