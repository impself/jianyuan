/**
 * Spawns the built runner (`node dist/index.js`) and speaks the v=1 JSONL
 * protocol with it: the one test helper the whole suite shares.
 */
import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import type { ServerFrame } from "../../src/protocol.ts";

type FrameOf<T extends ServerFrame["type"]> = Extract<ServerFrame, { type: T }>;

interface Exit {
  code: number | null;
  signal: string | null;
}

export interface RunnerOptions {
  /** Extra node arguments, e.g. an `--import` preload. */
  nodeArgs?: string[];
  env?: Record<string, string>;
  /** Share one directory between runners to exercise session resume. */
  sessionDir?: string;
}

export const ENTRY = fileURLToPath(new URL("../../dist/index.js", import.meta.url));

function isFrame(value: unknown): value is ServerFrame {
  return (
    typeof value === "object" &&
    value !== null &&
    "v" in value &&
    value.v === 1 &&
    "type" in value &&
    typeof value.type === "string"
  );
}

export class Runner {
  readonly frames: ServerFrame[] = [];
  /** stdout lines that are not v=1 frames; must stay empty because stdout is protocol-only. */
  readonly noise: string[] = [];
  readonly sessionDir: string;
  readonly sessionFile: string;
  stderr = "";
  exited: Exit | null = null;
  private readonly ownDir: boolean;
  private readonly child: ChildProcessWithoutNullStreams;
  private readonly listeners = new Set<() => void>();
  private consumed = 0;
  private unfinished = "";

  constructor(options: RunnerOptions = {}) {
    this.ownDir = options.sessionDir === undefined;
    this.sessionDir = options.sessionDir ?? mkdtempSync(join(tmpdir(), "yj-runner-"));
    this.sessionFile = join(this.sessionDir, "sess_01.jsonl");
    this.child = spawn(process.execPath, [...(options.nodeArgs ?? []), ENTRY], {
      // The S1-05 whitelist: no provider keys, no inherited YUANJIAN_*/PI_* variables.
      env: {
        PATH: process.env.PATH ?? "",
        SYSTEMROOT: process.env.SYSTEMROOT ?? "",
        YUANJIAN_SESSION_DIR: this.sessionDir,
        ...options.env,
      },
      stdio: "pipe",
      windowsHide: true,
    });
    this.child.stdout.setEncoding("utf8");
    this.child.stdout.on("data", (chunk: string) => this.onStdout(chunk));
    this.child.stderr.setEncoding("utf8");
    this.child.stderr.on("data", (chunk: string) => {
      this.stderr += chunk;
    });
    this.child.stdin.on("error", (error) => {
      this.stderr += `stdin: ${error.message}\n`; // e.g. writing after an early exit
    });
    this.child.on("close", (code, signal) => {
      this.exited = { code, signal };
      this.notify();
    });
  }

  send(message: object): void {
    this.child.stdin.write(`${JSON.stringify(message)}\n`);
  }

  /** Writes exactly `text`; a trailing newline is the caller's decision. */
  sendRaw(text: string): void {
    this.child.stdin.write(text);
  }

  /** Closes stdin without a shutdown frame: the parent-pipe-EOF case. */
  end(): void {
    this.child.stdin.end();
  }

  /** First frame of `type` not returned yet; rejects on an error frame coming first, stdout noise, exit or timeout. */
  next<T extends ServerFrame["type"]>(type: T, timeoutMs = 8000): Promise<FrameOf<T>> {
    return new Promise<FrameOf<T>>((resolve, reject) => {
      const fail = (problem: string): void => done(new Error(`${problem}\n${this.debug()}`));
      const done = (error?: Error): void => {
        clearTimeout(timer);
        this.listeners.delete(check);
        if (error !== undefined) reject(error);
      };
      const check = (): void => {
        if (this.noise.length > 0) return fail(`stdout noise: ${this.noise[0]}`);
        const seen = this.frames.slice(this.consumed);
        const failed = seen.find((frame) => frame.type === "error");
        if (type !== "error" && failed !== undefined) return fail(`unexpected error frame ${JSON.stringify(failed)}`);
        const hit = seen.find((frame): frame is FrameOf<T> => frame.type === type);
        if (hit !== undefined) {
          this.consumed = this.frames.indexOf(hit) + 1;
          done();
          resolve(hit);
        } else if (this.exited !== null) {
          fail(`exited with code ${this.exited.code} before ${type}`);
        }
      };
      const timer = setTimeout(() => fail(`timed out waiting for ${type}`), timeoutMs);
      this.listeners.add(check);
      check();
    });
  }

  /** Resolves true once the child has closed, false if it is still running after `timeoutMs`. */
  waitExit(timeoutMs = 1000): Promise<boolean> {
    return new Promise<boolean>((resolve) => {
      const check = (): void => {
        if (this.exited === null) return;
        clearTimeout(timer);
        this.listeners.delete(check);
        resolve(true);
      };
      const timer = setTimeout(() => {
        this.listeners.delete(check);
        resolve(false);
      }, timeoutMs);
      this.listeners.add(check);
      check();
    });
  }

  debug(): string {
    return `frames=${JSON.stringify(this.frames)}\nstderr=${this.stderr.slice(-2000)}`;
  }

  /** Kills the child if it is still alive and removes the session dir this runner created. */
  async dispose(): Promise<void> {
    if (this.exited === null) this.child.kill();
    await this.waitExit(2000);
    if (this.ownDir) rmSync(this.sessionDir, { recursive: true, force: true });
  }

  private notify(): void {
    for (const listener of [...this.listeners]) listener();
  }

  private onStdout(chunk: string): void {
    this.unfinished += chunk;
    for (let newline = this.unfinished.indexOf("\n"); newline !== -1; newline = this.unfinished.indexOf("\n")) {
      const line = this.unfinished.slice(0, newline);
      this.unfinished = this.unfinished.slice(newline + 1);
      this.onLine(line);
    }
  }

  private onLine(line: string): void {
    let frame: unknown;
    try {
      frame = JSON.parse(line);
    } catch {
      frame = null;
    }
    if (isFrame(frame)) this.frames.push(frame);
    else this.noise.push(line);
    this.notify();
  }
}
