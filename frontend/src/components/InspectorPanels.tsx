import { useCallback, useEffect, useState } from "react";
import { FileText, Play, RefreshCw, ShieldAlert, Terminal } from "lucide-react";

import { AuditService, ReportService, SandboxService } from "../../bindings/yuanjian/internal/app";
import type { ExecutionSummary } from "../../bindings/yuanjian/internal/app";
import type { FindingItemView } from "../../bindings/yuanjian/internal/audit";
import type { ReportSummary } from "../../bindings/yuanjian/internal/reports";
import { describeError } from "../lib/errors";
import { StatusBadge } from "../fx/StatusBadge";
import { dispositionMeta, evidenceMeta, severityMeta } from "../lib/status";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, Chip, join } from "./ui";

function execTone(status: string): "ok" | "bad" | "warn" | "accent" | "neutral" {
  switch (status) {
    case "passed":
      return "ok";
    case "failed":
    case "timeout":
      return "bad";
    case "blocked":
      return "warn";
    case "running":
      return "accent";
    default:
      return "neutral";
  }
}

/** SandboxLogInspector：右侧检查器「日志」页签，真实列出容器执行记录并回放日志 Artifact。 */
export function SandboxLogInspector() {
  const projectID = useWorkspaceStore((store) => store.project?.ProjectID ?? null);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);
  const [rows, setRows] = useState<ExecutionSummary[]>([]);
  const [selectedID, setSelectedID] = useState<string | null>(null);
  const [logText, setLogText] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const load = useCallback(async () => {
    if (projectID === null) {
      setRows([]);
      setSelectedID(null);
      setLogText("");
      return;
    }
    setBusy(true);
    try {
      const list = (await SandboxService.ListExecutions(projectID, 20)) ?? [];
      setRows(list);
      setSelectedID((cur) => {
        if (cur !== null && list.some((item) => item.execution_id === cur)) return cur;
        return list[0]?.execution_id ?? null;
      });
      setError(null);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  }, [projectID]);

  useEffect(() => {
    void load();
  }, [load]);

  useEffect(() => {
    if (selectedID === null) {
      setLogText("");
      return;
    }
    let cancelled = false;
    void SandboxService.ReadExecutionLog(selectedID)
      .then((text) => {
        if (!cancelled) setLogText(text || "（该次执行无输出日志）");
      })
      .catch((err: unknown) => {
        if (!cancelled) setLogText(`读取日志失败：${describeError(err)}`);
      });
    return () => {
      cancelled = true;
    };
  }, [selectedID]);

  if (projectID === null) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-2 p-6 text-center text-xs text-fg-ghost">
        <Terminal className="size-5" aria-hidden="true" />
        <p>打开项目后，可在此查看容器构建、单测、Semgrep 与补丁判据日志。</p>
      </div>
    );
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-2.5 overflow-y-auto p-3 text-xs">
      <div className="flex items-center gap-1.5">
        <span className="font-medium text-fg">容器执行日志（{rows.length}）</span>
        <span className="flex-1" />
        <Button variant="ghost" size="small" disabled={busy} onClick={() => void load()}>
          <RefreshCw className="size-3" aria-hidden="true" />
          刷新
        </Button>
        <Button variant="secondary" size="small" onClick={() => setTerminalOpen(true)}>
          <Play className="size-3" aria-hidden="true" />
          底部终端
        </Button>
      </div>

      {error !== null && <p role="alert" className="text-bad">{error}</p>}

      {rows.length === 0 ? (
        <p className="rounded-[10px] border border-line bg-pill/40 p-4 text-center text-fg-ghost">
          当前项目暂无容器执行记录。可在底部终端抽屉（Ctrl+`）或审计「补丁判据」发起执行。
        </p>
      ) : (
        <>
          <ul className="max-h-52 space-y-1 overflow-y-auto">
            {rows.map((item) => (
              <li key={item.execution_id}>
                <button
                  type="button"
                  onClick={() => setSelectedID(item.execution_id)}
                  className={join(
                    "flex w-full items-center gap-2 rounded-[8px] border px-2.5 py-1.5 text-left transition-colors",
                    selectedID === item.execution_id
                      ? "border-accent-border bg-accent-soft/40 text-fg"
                      : "border-line bg-pill/40 text-fg-subtle hover:bg-hover",
                  )}
                >
                  <Chip tone={execTone(item.status)} className="h-4 text-[10px]">{item.status}</Chip>
                  <span className="font-mono text-[10.5px]">{item.kind}</span>
                  <span className="min-w-0 flex-1 truncate font-mono text-[10px] text-fg-ghost">
                    {item.command_text || item.reason || item.execution_id.slice(-8)}
                  </span>
                </button>
              </li>
            ))}
          </ul>
          <pre className="min-h-[160px] flex-1 overflow-auto rounded-[10px] border border-line bg-side p-2.5 font-mono text-[10.5px] leading-relaxed whitespace-pre-wrap text-fg-subtle">
            {logText}
          </pre>
        </>
      )}
    </div>
  );
}

/** ArtifactInspector：右侧检查器「产物」页签，真实汇总已发布冻结报告与当前版本安全问题。 */
export function ArtifactInspector() {
  const projectID = useWorkspaceStore((store) => store.project?.ProjectID ?? null);
  const revisionID = useWorkspaceStore((store) => store.revision?.RevisionID ?? null);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const [reports, setReports] = useState<ReportSummary[]>([]);
  const [findings, setFindings] = useState<FindingItemView[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const load = useCallback(async () => {
    if (projectID === null) {
      setReports([]);
      setFindings([]);
      return;
    }
    setBusy(true);
    try {
      const [repRows, findRows] = await Promise.all([
        ReportService.ListReports(projectID),
        revisionID !== null ? AuditService.ListFindings(projectID, revisionID, "") : Promise.resolve([]),
      ]);
      setReports(repRows ?? []);
      setFindings(findRows ?? []);
      setError(null);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  }, [projectID, revisionID]);

  useEffect(() => {
    void load();
  }, [load]);

  if (projectID === null) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-2 p-6 text-center text-xs text-fg-ghost">
        <FileText className="size-5" aria-hidden="true" />
        <p>打开项目后，可在此快速查看冻结报告版本与当前版本审计问题。</p>
      </div>
    );
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto p-3 text-xs">
      <div className="flex items-center gap-1.5">
        <span className="font-medium text-fg">审计产物与冻结报告</span>
        <span className="flex-1" />
        <Button variant="ghost" size="small" disabled={busy} onClick={() => void load()}>
          <RefreshCw className="size-3" aria-hidden="true" />
          刷新
        </Button>
        <Button variant="secondary" size="small" onClick={() => setNav("audit")}>
          <ShieldAlert className="size-3" aria-hidden="true" />
          审计工作台
        </Button>
      </div>

      {error !== null && <p role="alert" className="text-bad">{error}</p>}

      <section className="space-y-1.5">
        <h3 className="text-[11px] font-medium text-fg-faint">已发布冻结报告（{reports.length}）</h3>
        {reports.length === 0 ? (
          <p className="rounded-[10px] border border-line bg-pill/40 p-3 text-fg-ghost">
            尚未发布冻结报告。可在「审计 → 冻结报告」页签一键固化快照并导出 Markdown / HTML / JSON / SARIF。
          </p>
        ) : (
          <ul className="space-y-1.5">
            {reports.map((r) => (
              <li key={r.report_id} className="rounded-[9px] border border-line bg-pill/40 p-2.5">
                <div className="flex items-center justify-between font-medium text-fg">
                  <span>报告 v{r.version}</span>
                  <span className="num font-mono text-[10.5px] text-fg-faint">{r.revision_label}</span>
                </div>
                <div className="mt-1 flex flex-wrap gap-2 text-[10.5px] text-fg-subtle">
                  <span>正式 {r.formal_count}</span>
                  <span>未决 {r.pending_count}</span>
                  <span>已排除 {r.excluded_count}</span>
                  <span>导出 {(r.exports ?? []).length} 次</span>
                </div>
              </li>
            ))}
          </ul>
        )}
      </section>

      <section className="space-y-1.5">
        <h3 className="text-[11px] font-medium text-fg-faint">当前版本问题摘要（{findings.length}）</h3>
        {findings.length === 0 ? (
          <p className="rounded-[10px] border border-line bg-pill/40 p-3 text-fg-ghost">当前版本暂无审计发现。</p>
        ) : (
          <ul className="space-y-1.5">
            {findings.slice(0, 12).map((f) => (
              <li key={f.occurrence_id} className="space-y-1 rounded-[9px] border border-line bg-pill/40 p-2.5">
                <div className="flex flex-wrap items-center gap-1">
                  <StatusBadge meta={evidenceMeta(f.evidence_level)} />
                  <StatusBadge meta={severityMeta(f.severity)} />
                  <StatusBadge meta={dispositionMeta(f.disposition)} />
                </div>
                <div className="font-medium text-fg">{f.title}</div>
                <div className="truncate font-mono text-[10px] text-fg-ghost">
                  {f.file_path}:{f.start_line}-{f.end_line}
                </div>
              </li>
            ))}
          </ul>
        )}
      </section>
    </div>
  );
}
