import { useCallback, useEffect, useRef, useState } from "react";
import { FitAddon } from "@xterm/addon-fit";
import { Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { ChevronDown, RefreshCw, Terminal as TerminalIcon } from "lucide-react";

import { SandboxService } from "../../bindings/yuanjian/internal/app";
import type { ExecutionSummary } from "../../bindings/yuanjian/internal/app";
import { describeError } from "../lib/errors";
import { streamExecutionLogs } from "../lib/events";
import {
  executionStatusLabel,
  executionStatusTone,
  formatContainerBadge,
  normalizeTerminalNewlines,
} from "../lib/sandbox";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, Chip, Spinner, join } from "./ui";

const darkTheme = {
  background: "#0a0b0f",
  foreground: "#e2e8f0",
  cursor: "#60a5fa",
  selectionBackground: "#60a5fa44",
};

const lightTheme = {
  background: "#f8fafc",
  foreground: "#0f172a",
  cursor: "#2563eb",
  selectionBackground: "#2563eb33",
};

/** TerminalDrawer：底部可折叠容器终端抽屉（@xterm/xterm ANSI 输出 + 历史 execution 日志回放）。 */
export function TerminalDrawer() {
  const projectID = useWorkspaceStore((store) => store.project?.ProjectID ?? "");
  const containerRuntime = useWorkspaceStore((store) => store.containerRuntime);
  const refreshContainerRuntime = useWorkspaceStore((store) => store.refreshContainerRuntime);
  const eventURL = useWorkspaceStore((store) => store.eventURL);
  const token = useWorkspaceStore((store) => store.token);
  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);

  const [executions, setExecutions] = useState<ExecutionSummary[]>([]);
  const [selectedID, setSelectedID] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [rulesPath, setRulesPath] = useState("");
  const [scan, setScan] = useState<{ projectID: string; startedAt: number } | null>(null);
  const [scanMessage, setScanMessage] = useState("");

  const hostRef = useRef<HTMLDivElement>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const reqSeqRef = useRef(0);
  const refreshSeqRef = useRef(0);
  const streamAbortRef = useRef<AbortController | null>(null);

  const badge = formatContainerBadge(containerRuntime);

  const stopLiveStream = useCallback(() => {
    streamAbortRef.current?.abort();
    streamAbortRef.current = null;
  }, []);

  const writeBuffer = useCallback((text: string) => {
    const term = termRef.current;
    if (term === null) return;
    term.reset();
    term.write(normalizeTerminalNewlines(text));
  }, []);

  const appendBuffer = useCallback((text: string | Uint8Array) => {
    const term = termRef.current;
    if (term === null) return;
    term.write(text);
  }, []);

  useEffect(() => {
    const node = hostRef.current;
    if (node === null) return;
    const term = new Terminal({
      convertEol: true,
      disableStdin: true,
      cursorBlink: false,
      fontSize: 12,
      lineHeight: 1.35,
      fontFamily: "var(--font-mono)",
      theme: resolvedTheme === "dark" ? darkTheme : lightTheme,
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.open(node);
    fit.fit();
    termRef.current = term;
    fitRef.current = fit;

    const observer =
      typeof ResizeObserver === "undefined"
        ? null
        : new ResizeObserver(() => {
            fit.fit();
          });
    observer?.observe(node);

    return () => {
      stopLiveStream();
      observer?.disconnect();
      term.dispose();
      termRef.current = null;
      fitRef.current = null;
    };
  }, [stopLiveStream]);

  useEffect(() => {
    const term = termRef.current;
    if (term !== null) {
      term.options.theme = resolvedTheme === "dark" ? darkTheme : lightTheme;
    }
  }, [resolvedTheme]);

  const loadLog = useCallback(
    async (exec: ExecutionSummary) => {
      stopLiveStream();
      const seq = ++reqSeqRef.current;
      setSelectedID(exec.execution_id);
      if (exec.status === "running" && eventURL !== "" && token !== "") {
        const controller = new AbortController();
        streamAbortRef.current = controller;
        writeBuffer(`\x1b[90m$ ${exec.command_text}\x1b[0m\n\x1b[36m[实时输出流已连接]\x1b[0m\n`);
        let doneStatus: string | null = null;
        try {
          await streamExecutionLogs(
            eventURL,
            token,
            exec.execution_id,
            0,
            controller.signal,
            (chunk) => {
              if (reqSeqRef.current === seq) appendBuffer(chunk.data);
            },
            (status) => {
              doneStatus = status;
            },
          );
          if (reqSeqRef.current !== seq || controller.signal.aborted) return;
          if (doneStatus !== null) {
            const list = (await SandboxService.ListExecutions(projectID, 30)) ?? [];
            if (reqSeqRef.current !== seq) return;
            setExecutions(list);
            const updated = list.find((item) => item.execution_id === exec.execution_id);
            if (updated && updated.output_art_id !== "") {
              const log = await SandboxService.ReadExecutionLog(updated.execution_id);
              if (reqSeqRef.current === seq) {
                writeBuffer(`\x1b[90m$ ${updated.command_text}\x1b[0m\n` + (log || "\x1b[90m（空输出）\x1b[0m"));
              }
            }
          }
        } catch (error) {
          if (controller.signal.aborted || reqSeqRef.current !== seq) return;
          appendBuffer(`\n\x1b[31m实时输出流中断：${describeError(error)}\x1b[0m\n`);
        }
        return;
      }
      if (exec.output_art_id === "") {
        const header = `\x1b[36m[${exec.kind}]\x1b[0m ${exec.command_text}\n\x1b[33m状态：${executionStatusLabel(exec.status)}${exec.reason ? ` (${exec.reason})` : ""}\x1b[0m\n无日志产物。`;
        writeBuffer(header);
        return;
      }
      try {
        const log = await SandboxService.ReadExecutionLog(exec.execution_id);
        if (reqSeqRef.current !== seq) return;
        const prefix = `\x1b[90m$ ${exec.command_text}\x1b[0m\n`;
        writeBuffer(prefix + (log || "\x1b[90m（空输出）\x1b[0m"));
      } catch (error) {
        if (reqSeqRef.current !== seq) return;
        writeBuffer(`\x1b[31m读取日志失败：${describeError(error)}\x1b[0m\n`);
      }
    },
    [appendBuffer, eventURL, projectID, stopLiveStream, token, writeBuffer],
  );

  const refreshAll = useCallback(
    async (keepSelected: boolean) => {
      stopLiveStream();
      const refreshSeq = ++refreshSeqRef.current;
      const seq = ++reqSeqRef.current;
      setLoading(true);
      try {
        await refreshContainerRuntime();
        const list = (await SandboxService.ListExecutions(projectID, 30)) ?? [];
        if (reqSeqRef.current !== seq) return;
        setExecutions(list);
        const preferred = keepSelected ? selectedID : null;
        const next = (preferred ? list.find((item) => item.execution_id === preferred) : undefined) ?? list[0] ?? null;
        if (next !== null) {
          await loadLog(next);
        } else {
          setSelectedID(null);
          const currentBadge = formatContainerBadge(useWorkspaceStore.getState().containerRuntime);
          writeBuffer(
            `\x1b[36m源鉴隔离容器终端\x1b[0m\n${currentBadge.ready ? `\x1b[32m${currentBadge.label}\x1b[0m` : `\x1b[33m${currentBadge.hint}\x1b[0m`}\n\x1b[90m当前项目暂无容器执行记录，运行构建、测试、Semgrep 或 MCP 后可在此查看实时输出与历史 ANSI 日志。\x1b[0m\n`,
          );
        }
      } catch (error) {
        if (reqSeqRef.current === seq) {
          writeBuffer(`\x1b[31m加载执行记录失败：${describeError(error)}\x1b[0m\n`);
        }
      } finally {
        if (refreshSeqRef.current === refreshSeq) {
          setLoading(false);
        }
      }
    },
    [loadLog, projectID, refreshContainerRuntime, selectedID, stopLiveStream, writeBuffer],
  );

  useEffect(() => {
    void refreshAll(false);
  }, [projectID]);

  useEffect(() => {
    if (scan === null || scan.projectID !== projectID) return;
    let disposed = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const discover = async (): Promise<void> => {
      try {
        const list = (await SandboxService.ListExecutions(projectID, 30)) ?? [];
        if (disposed) return;
        const entry = list.find((item) => item.kind === "semgrep" && item.started_at >= scan.startedAt);
        if (entry) {
          setExecutions(list);
          await loadLog(entry);
          return;
        }
        timer = setTimeout(() => void discover(), 250);
      } catch (error) {
        if (!disposed) setScanMessage(`读取扫描进度失败：${describeError(error)}`);
      }
    };
    void discover();
    return () => {
      disposed = true;
      clearTimeout(timer);
    };
  }, [loadLog, projectID, scan]);

  const scanLocalRules = async (): Promise<void> => {
    const path = rulesPath.trim();
    if (projectID === "" || path === "" || scan !== null) return;
    setScan({ projectID, startedAt: Date.now() });
    setScanMessage("正在启动只读扫描…");
    try {
      const result = await SandboxService.ScanLocalRules(projectID, path);
      if (useWorkspaceStore.getState().project?.ProjectID !== projectID) return;
      setScanMessage(result?.skipped_reason ? `扫描未运行：${result.skipped_reason}` : `扫描结束：${result?.signals?.length ?? 0} 条结果`);
    } catch (error) {
      setScanMessage(`扫描失败：${describeError(error)}`);
    } finally {
      setScan(null);
      if (termRef.current !== null && useWorkspaceStore.getState().project?.ProjectID === projectID) await refreshAll(false);
    }
  };

  return (
    <section
      aria-label="容器终端抽屉"
      className="flex h-[240px] shrink-0 flex-col border-t border-line bg-side"
    >
      <div className="flex h-8 shrink-0 items-center gap-2 border-b border-line px-3 text-xs">
        <TerminalIcon className="size-3.5 shrink-0 text-accent" aria-hidden="true" />
        <span className="font-medium text-fg">容器终端</span>
        <Chip tone={badge.ready ? "ok" : "warn"} title={badge.hint}>
          {badge.label}
        </Chip>
        <span className="flex-1" />
        <Button
          variant="ghost"
          size="icon"
          className="size-6 rounded-[6px]"
          aria-label="刷新容器状态与日志"
          title="刷新容器状态与执行日志"
          disabled={loading}
          onClick={() => void refreshAll(true)}
        >
          {loading ? <Spinner className="size-3" /> : <RefreshCw className="size-3" aria-hidden="true" />}
        </Button>
        <Button
          variant="ghost"
          size="icon"
          className="size-6 rounded-[6px]"
          aria-label="收起终端抽屉"
          title="收起终端（Ctrl+`）"
          onClick={() => setTerminalOpen(false)}
        >
          <ChevronDown className="size-3.5" aria-hidden="true" />
        </Button>
      </div>

      {projectID !== "" && (
        <form className="flex shrink-0 items-center gap-2 border-b border-line px-3 py-1 text-xs"
          onSubmit={(event) => { event.preventDefault(); void scanLocalRules(); }}>
          <label className="shrink-0" htmlFor="semgrep-local-rules">项目内规则文件</label>
          <input id="semgrep-local-rules" value={rulesPath} placeholder="例如 rules.yml"
            className="min-w-0 rounded border border-line bg-base px-1.5 py-0.5"
            onChange={(event) => setRulesPath(event.target.value)} />
          <Button type="submit" size="small" disabled={scan !== null || rulesPath.trim() === ""}>运行 Semgrep</Button>
          <span role="status" className="min-w-0 truncate text-fg-subtle" title={scanMessage}>{scanMessage}</span>
        </form>
      )}

      <div className="flex min-h-0 flex-1">
        <aside className="flex w-56 shrink-0 flex-col border-r border-line bg-base/40">
          <div className="shrink-0 border-b border-line px-2.5 py-1 text-[10px] font-medium text-fg-faint">
            历史执行（{executions.length}）
          </div>
          {executions.length === 0 ? (
            <div className="flex flex-1 items-center justify-center p-3 text-center text-[11px] text-fg-ghost">
              暂无执行日志
            </div>
          ) : (
            <ul className="min-h-0 flex-1 divide-y divide-line overflow-y-auto">
              {executions.map((exec) => {
                const active = exec.execution_id === selectedID;
                return (
                  <li key={exec.execution_id}>
                    <button
                      type="button"
                      onClick={() => void loadLog(exec)}
                      className={join(
                        "flex w-full flex-col gap-0.5 px-2.5 py-1.5 text-left text-[11px] transition-colors",
                        active ? "bg-accent-soft" : "hover:bg-pill",
                      )}
                    >
                      <div className="flex items-center justify-between gap-1.5">
                        <span className="font-mono text-fg">{exec.kind}</span>
                        <Chip tone={executionStatusTone(exec.status)}>{executionStatusLabel(exec.status)}</Chip>
                      </div>
                      <span className="truncate font-mono text-[10px] text-fg-ghost" title={exec.command_text}>
                        {exec.command_text}
                      </span>
                    </button>
                  </li>
                );
              })}
            </ul>
          )}
        </aside>

        <div ref={hostRef} className="min-h-0 min-w-0 flex-1 overflow-hidden p-1.5" />
      </div>
    </section>
  );
}
