/**
 * Driver for spawning `node dist/index.js` and speaking the v=1 JSONL protocol
 * with it in tests.
 *
 * Responsibilities:
 *  - spawn the runner with `process.execPath` and a hermetic env (no ambient
 *    provider keys, fresh temp session dir);
 *  - serialize frames to stdin and read stdout line-by-line as protocol frames;
 *    any non-protocol stdout line rejects pending waits (stdout must be frames
 *    only);
 *  - wait for frame/state predicates, process exit with timing, and clean up
 *    child processes reliably even when assertions fail.
 */
import { spawn } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));

/** pi-runner/ directory (this file lives in pi-runner/test/helpers/). */
export const RUNNER_DIR = path.resolve(HERE, "..", "..");
/** Compiled runner entry point the tests exercise. */
export const RUNNER_ENTRY = path.join(RUNNER_DIR, "dist", "index.js");

/**
 * Ambient env that must not leak into the runner: provider credentials,
 * Pi/OpenCode agent dirs, and any inherited Yuanjian variables. The runner
 * under test gets a fresh YUANJIAN_SESSION_DIR and (in specific tests) fake
 * "real" keys to prove it ignores them.
 */
const HERMETIC_ENV = /^(ANTHROPIC_|OPENAI_|AZURE_OPENAI_|GEMINI_|GOOGLE_|OPENROUTER_|DEEPSEEK_|MISTRAL_|GROQ_|XAI_|PI_|OPENCODE_|YUANJIAN_)/i;

export function sanitizedEnv(extra = {}) {
  const env = {};
  for (const [key, value] of Object.entries(process.env)) {
    if (value === undefined) continue;
    if (HERMETIC_ENV.test(key)) continue;
    env[key] = value;
  }
  return { ...env, ...extra };
}

export function assertRunnerBuilt(entry = RUNNER_ENTRY) {
  if (!fs.existsSync(entry)) {
    throw new Error(
      `pi-runner is not built: ${entry} does not exist. Run "npm run build" in ${RUNNER_DIR} first.`,
    );
  }
}

/**
 * Create a unique temp session directory under os.tmpdir().
 * @param {string} [prefix]
 */
export function createTestSession(prefix = "pi-runner-test-") {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  const sessionDir = path.join(root, "session");
  fs.mkdirSync(sessionDir, { recursive: true });
  const sessionFile = path.join(sessionDir, "sess_01.jsonl");
  const cleanup = () => {
    try {
      fs.rmSync(root, { recursive: true, force: true, maxRetries: 3, retryDelay: 50 });
    } catch {
      // best-effort temp cleanup
    }
  };
  return { root, sessionDir, sessionFile, cleanup };
}

/** Poll until `filePath` exists and is non-empty; resolves its stat or null. */
export async function waitForFile(filePath, { timeoutMs = 3000, pollMs = 25 } = {}) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    try {
      const stat = fs.statSync(filePath);
      if (stat.isFile() && stat.size > 0) return stat;
    } catch {
      // not created yet
    }
    if (Date.now() > deadline) return null;
    await new Promise((resolve) => setTimeout(resolve, pollMs));
  }
}

/**
 * @param {{ env?: Record<string, string>, cwd?: string, entry?: string }} [options]
 */
export function startRunner(options = {}) {
  const entry = options.entry ?? RUNNER_ENTRY;
  assertRunnerBuilt(entry);
  const child = spawn(process.execPath, [entry], {
    cwd: options.cwd ?? RUNNER_DIR,
    env: sanitizedEnv(options.env ?? {}),
    stdio: ["pipe", "pipe", "pipe"],
    windowsHide: true,
  });
  return new RunnerProcess(child);
}

export class RunnerProcess {
  constructor(child) {
    this.child = child;
    this.childPid = child.pid;
    /** Parsed protocol frames in arrival order. */
    this.frames = [];
    /** Non-protocol stdout lines: stdout must carry protocol frames only. */
    this.noise = [];
    /** Collected stderr (tail kept bounded). */
    this.stderr = "";
    /** @type {{ code: number | null, signal: string | null, exitedAt: number } | null} */
    this.exitInfo = null;
    this.closed = false;
    this.spawnError = null;
    this.disposed = false;
    this.stdinClosed = false;
    this._stdoutBuffer = "";
    this._waiters = new Set();
    this._inputChunks = [];

    this.child.stdout.setEncoding("utf8");
    this.child.stdout.on("data", (chunk) => this._onStdout(chunk));
    this.child.stdout.on("error", () => {});
    this.child.stdout.on("end", () => this._flushStdoutBuffer());

    this.child.stderr.setEncoding("utf8");
    this.child.stderr.on("data", (chunk) => {
      this.stderr += chunk;
      if (this.stderr.length > 65536) this.stderr = this.stderr.slice(-65536);
    });
    this.child.stderr.on("error", () => {});

    this.child.stdin.on("error", () => {});

    this.child.on("error", (error) => {
      this.spawnError = error;
      this.closed = true;
      if (this.exitInfo === null) {
        this.exitInfo = { code: null, signal: null, exitedAt: performance.now() };
      }
      this._notify();
    });
    this.child.on("exit", (code, signal) => {
      if (this.exitInfo === null) {
        this.exitInfo = { code, signal, exitedAt: performance.now() };
      }
      this._notify();
    });
    this.child.on("close", (code, signal) => {
      if (this.exitInfo === null) {
        this.exitInfo = { code, signal, exitedAt: performance.now() };
      }
      this.closed = true;
      this._notify();
    });
  }

  // -- stdin ---------------------------------------------------------------

  async send(frame) {
    return this.sendRaw(JSON.stringify(frame));
  }

  /** Write a raw line (JSONL: one trailing newline is appended if missing). */
  async sendRaw(line) {
    if (this.closed || this.exitInfo !== null) {
      throw new Error(
        `cannot write to runner: process already exited (${this.describeProcess()})\n--- stderr (tail) ---\n${this.stderrTail()}`,
      );
    }
    const payload = line.endsWith("\n") ? line : `${line}\n`;
    const ok = this.child.stdin.write(payload);
    if (ok) return;
    await new Promise((resolve) => {
      const done = () => {
        this.child.stdin.off("drain", done);
        this.child.off("exit", done);
        this.child.off("close", done);
        resolve();
      };
      this.child.stdin.once("drain", done);
      this.child.once("exit", done);
      this.child.once("close", done);
    });
  }

  /** Close stdin (simulates parent pipe EOF) without sending shutdown. */
  closeStdin() {
    if (this.stdinClosed) return;
    this.stdinClosed = true;
    try {
      this.child.stdin.end();
    } catch {
      // already closed
    }
  }

  // -- stdout --------------------------------------------------------------

  _onStdout(chunk) {
    this._stdoutBuffer += chunk;
    for (;;) {
      const newline = this._stdoutBuffer.indexOf("\n");
      if (newline === -1) break;
      let line = this._stdoutBuffer.slice(0, newline);
      this._stdoutBuffer = this._stdoutBuffer.slice(newline + 1);
      if (line.endsWith("\r")) line = line.slice(0, -1);
      this._handleStdoutLine(line);
    }
  }

  _flushStdoutBuffer() {
    if (this._stdoutBuffer.length === 0) return;
    const line = this._stdoutBuffer;
    this._stdoutBuffer = "";
    this._handleStdoutLine(line);
  }

  _handleStdoutLine(line) {
    if (line.trim().length === 0) {
      this._recordNoise("empty stdout line", line);
      return;
    }
    let parsed;
    try {
      parsed = JSON.parse(line);
    } catch (error) {
      this._recordNoise(`stdout line is not valid JSON (${error.message})`, line);
      return;
    }
    if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
      this._recordNoise("stdout line is not a JSON object", line);
      return;
    }
    if (parsed.v !== 1 || typeof parsed.type !== "string") {
      this._recordNoise("stdout line is not a v=1 protocol frame", line);
      return;
    }
    this.frames.push(parsed);
    this._notify();
  }

  _recordNoise(reason, line) {
    this.noise.push({ reason, line: line.length > 4000 ? `${line.slice(0, 4000)}...` : line, at: performance.now() });
    this._notify();
  }

  // -- waiting -------------------------------------------------------------

  snapshot() {
    return {
      frames: this.frames,
      noise: this.noise,
      exit: this.exitInfo,
      closed: this.closed,
      stderr: this.stderr,
    };
  }

  /**
   * Wait until `predicate(snapshot)` returns a truthy value; resolves with that
   * value. Rejects on protocol violations (noise), process exit before the
   * predicate matched, or timeout.
   *
   * @param {(state: { frames: any[], noise: any[], exit: any, closed: boolean, stderr: string }) => any} predicate
   * @param {{ timeoutMs?: number, label?: string, rejectOnExit?: boolean }} [options]
   */
  waitFor(predicate, { timeoutMs = 20000, label = "condition", rejectOnExit = true } = {}) {
    return new Promise((resolve, reject) => {
      let timer = null;
      let settled = false;
      const waiter = { rejectOnExit };
      const cleanup = () => {
        if (timer !== null) clearTimeout(timer);
        this._waiters.delete(waiter);
      };
      const finish = (fn, value) => {
        if (settled) return;
        settled = true;
        cleanup();
        fn(value);
      };
      waiter.reject = (error) => finish(reject, error);
      waiter.check = () => {
        if (settled) return;
        if (this.noise.length > 0) {
          finish(reject, this._noiseError());
          return;
        }
        if (this.spawnError !== null && rejectOnExit) {
          finish(reject, this._exitError(label));
          return;
        }
        let result;
        try {
          result = predicate(this.snapshot());
        } catch (error) {
          finish(reject, error);
          return;
        }
        if (result) {
          finish(resolve, result);
        } else if (this.closed && rejectOnExit) {
          finish(reject, this._exitError(label));
        }
      };
      this._waiters.add(waiter);
      timer = setTimeout(() => {
        finish(
          reject,
          new Error(
            `timed out after ${timeoutMs}ms waiting for ${label}\n--- process ---\n${this.describeProcess()}\n--- frames ---\n${this.describeFrames()}\n--- stderr (tail) ---\n${this.stderrTail()}`,
          ),
        );
      }, timeoutMs);
      waiter.check();
    });
  }

  /** Wait for the first frame matching `predicate(frame, index)`. */
  waitForFrame(predicate, { timeoutMs = 20000, label = "frame" } = {}) {
    return this.waitFor(
      ({ frames }) => {
        for (let index = 0; index < frames.length; index += 1) {
          if (predicate(frames[index], index)) return { frame: frames[index], index };
        }
        return null;
      },
      { timeoutMs, label },
    ).then((match) => match.frame);
  }

  /** Wait for the `ready` frame (first stdout line under normal startup). */
  waitForReady({ timeoutMs = 20000 } = {}) {
    return this.waitForFrame((frame) => frame.type === "ready", { timeoutMs, label: "ready frame" });
  }

  /**
   * Wait for the process to exit and its stdout/stderr to drain.
   * @returns {Promise<{ code: number | null, signal: string | null, exitedAt: number }>}
   */
  async waitForExit(timeoutMs = 5000) {
    await this.waitFor((state) => state.closed === true, {
      timeoutMs,
      label: `process exit (within ${timeoutMs}ms)`,
    });
    this._throwIfNoise();
    return this.exitInfo;
  }

  // -- diagnostics ---------------------------------------------------------

  _notify() {
    for (const waiter of [...this._waiters]) {
      waiter.check();
    }
  }

  _noiseError() {
    const first = this.noise[0];
    const more = this.noise.length > 1 ? ` (+${this.noise.length - 1} more)` : "";
    return new Error(
      `stdout protocol violation: ${first.reason}: ${JSON.stringify(first.line.slice(0, 500))}${more}\n--- process ---\n${this.describeProcess()}\n--- frames so far ---\n${this.describeFrames()}\n--- stderr (tail) ---\n${this.stderrTail()}`,
    );
  }

  _throwIfNoise() {
    if (this.noise.length > 0) throw this._noiseError();
  }

  assertNoNoise() {
    this._throwIfNoise();
  }

  _exitError(label) {
    return new Error(
      `runner exited before ${label}\n--- process ---\n${this.describeProcess()}\n--- frames ---\n${this.describeFrames()}\n--- stderr (tail) ---\n${this.stderrTail()}`,
    );
  }

  describeProcess() {
    const exit = this.exitInfo === null ? "still running" : `code=${this.exitInfo.code} signal=${this.exitInfo.signal}`;
    return `pid=${this.childPid} exit=${exit} closed=${this.closed} noise=${this.noise.length} frames=${this.frames.length}`;
  }

  describeFrames(limit = 40) {
    if (this.frames.length === 0) return "(no frames)";
    const shown = this.frames.slice(-limit);
    const offset = this.frames.length - shown.length;
    return shown
      .map((frame, index) => `${offset + index}: ${JSON.stringify(frame).slice(0, 600)}`)
      .join("\n");
  }

  stderrTail(max = 4000) {
    const text = this.stderr.trim();
    if (text.length === 0) return "(empty)";
    return text.length > max ? `...${text.slice(-max)}` : text;
  }

  // -- teardown ------------------------------------------------------------

  async dispose() {
    if (this.disposed) return;
    this.disposed = true;
    for (const waiter of [...this._waiters]) {
      waiter.reject(new Error("runner disposed (test cleanup)"));
    }
    if (!this.stdinClosed) {
      this.stdinClosed = true;
      try {
        this.child.stdin.end();
      } catch {
        // already closed
      }
    }
    if (!this.closed) {
      try {
        this.child.kill();
      } catch {
        // already gone
      }
      if (!(await this._waitClosed(1500))) {
        try {
          this.child.kill("SIGKILL");
        } catch {
          // already gone
        }
        await this._waitClosed(1000);
      }
    }
    try {
      this.child.stdout?.destroy();
    } catch {
      // ignore
    }
    try {
      this.child.stderr?.destroy();
    } catch {
      // ignore
    }
  }

  _waitClosed(timeoutMs) {
    if (this.closed) return Promise.resolve(true);
    return new Promise((resolve) => {
      const timer = setTimeout(() => {
        this.child.off("close", onClose);
        resolve(false);
      }, timeoutMs);
      const onClose = () => {
        clearTimeout(timer);
        resolve(true);
      };
      this.child.once("close", onClose);
    });
  }
}
