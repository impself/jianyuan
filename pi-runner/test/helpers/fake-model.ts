/**
 * Scripted local stand-in for the ModelProxy upstream. It answers both wires
 * Pi can request (chosen by request path) with one scripted step per request.
 */
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";

export interface Step {
  text?: string;
  toolCall?: { name: string; args: object };
  /** Sends `text`, then leaves the response open until the client aborts it. */
  hang?: boolean;
  /** Answers with an HTTP error of this status instead of a message. */
  status?: number;
  /** Body text of that error response; defaults to a rate-limit sounding message. */
  error?: string;
}

export interface ModelRequest {
  path: string;
  headers: Record<string, string | string[] | undefined>;
  body: unknown;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/** Tool names a request declares, for either wire. */
export function toolNames(body: unknown): string[] {
  const tools = isRecord(body) ? body["tools"] : undefined;
  if (!Array.isArray(tools)) return [];
  return tools.flatMap((tool: unknown): string[] => {
    if (!isRecord(tool)) return [];
    const entry = isRecord(tool["function"]) ? tool["function"] : tool;
    const name = entry["name"];
    return typeof name === "string" ? [name] : [];
  });
}

export class FakeModel {
  readonly requests: ModelRequest[] = [];
  /** Responses the client closed before they finished, i.e. aborted requests. */
  aborted = 0;
  url = "";
  private readonly script: Step[];
  private readonly server = createServer((req, res) => {
    void this.respond(req, res).catch((error: unknown) => res.destroy(error instanceof Error ? error : undefined));
  });

  constructor(script: Step[] = []) {
    this.script = script;
  }

  async start(): Promise<void> {
    await new Promise<void>((resolve) => this.server.listen(0, "127.0.0.1", resolve));
    const address = this.server.address();
    if (address === null || typeof address === "string") throw new Error("fake model has no port");
    this.url = `http://127.0.0.1:${address.port}`;
  }

  async close(): Promise<void> {
    this.server.closeAllConnections();
    await new Promise<void>((resolve) => this.server.close(() => resolve()));
  }

  private async respond(req: IncomingMessage, res: ServerResponse): Promise<void> {
    const chunks: Buffer[] = [];
    for await (const chunk of req) chunks.push(Buffer.from(chunk));
    const path = new URL(req.url ?? "/", "http://fake").pathname;
    const index = this.requests.length;
    this.requests.push({ path, headers: req.headers, body: JSON.parse(Buffer.concat(chunks).toString("utf8")) });
    res.on("close", () => {
      if (!res.writableFinished) this.aborted += 1;
    });
    // Past the script every request gets a plain final answer, which ends the agent loop.
    const step = this.script[index] ?? { text: "FINAL" };
    if (step.status !== undefined) {
      res.writeHead(step.status, { "content-type": "application/json" });
      res.end(JSON.stringify({ type: "error", error: { type: "rate_limit_error", message: step.error ?? "rate limited by fake" } }));
      return;
    }
    res.writeHead(200, { "content-type": "text/event-stream" });
    if (path.endsWith("/chat/completions")) this.chatCompletions(res, step);
    else this.anthropic(res, step, index);
  }

  private anthropic(res: ServerResponse, step: Step, index: number): void {
    const send = (type: string, data: object): void => {
      res.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...data })}\n\n`);
    };
    let block = 0;
    const content = (contentBlock: object, delta?: object): void => {
      send("content_block_start", { index: block, content_block: contentBlock });
      if (delta !== undefined) send("content_block_delta", { index: block, delta });
      send("content_block_stop", { index: block });
      block += 1;
    };
    send("message_start", {
      message: {
        id: `msg_${index}`,
        type: "message",
        role: "assistant",
        model: "fake",
        content: [],
        stop_reason: null,
        stop_sequence: null,
        usage: { input_tokens: 3200, output_tokens: 0, cache_read_input_tokens: 1800, cache_creation_input_tokens: 0 },
      },
    });
    if (step.text !== undefined || step.toolCall === undefined) {
      content({ type: "text", text: "" }, step.text === undefined ? undefined : { type: "text_delta", text: step.text });
    }
    if (step.toolCall !== undefined) {
      content(
        { type: "tool_use", id: `toolu_${index}`, name: step.toolCall.name, input: {} },
        { type: "input_json_delta", partial_json: JSON.stringify(step.toolCall.args) },
      );
    }
    if (step.hang) return;
    send("message_delta", {
      delta: { stop_reason: step.toolCall === undefined ? "end_turn" : "tool_use", stop_sequence: null },
      usage: { output_tokens: 640 },
    });
    send("message_stop", {});
    res.end();
  }

  /** The OpenAI wire answers with plain text: the suite exercises it for routing, not tool calls. */
  private chatCompletions(res: ServerResponse, step: Step): void {
    const chunk = (delta: object, finishReason: string | null = null): void => {
      const event = { id: "chatcmpl-fake", object: "chat.completion.chunk", created: 0, model: "fake", choices: [{ index: 0, delta, finish_reason: finishReason }] };
      res.write(`data: ${JSON.stringify(event)}\n\n`);
    };
    chunk({ role: "assistant", content: step.text ?? "" });
    if (step.hang) return;
    chunk({}, "stop");
    res.end("data: [DONE]\n\n");
  }
}
