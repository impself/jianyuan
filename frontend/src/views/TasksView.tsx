import { useCallback, useEffect, useState } from "react";
import {
  AlertTriangle,
  Code2,
  FileDiff,
  FileText,
  Pause,
  RefreshCw,
  ShieldAlert,
  Square,
  Terminal,
} from "lucide-react";

import {
  AuditService,
  EditService,
  ReportService,
  SandboxService,
} from "../../bindings/yuanjian/internal/app";
import type { ExecutionSummary, WorktreeTaskSummary } from "../../bindings/yuanjian/internal/app";
import type { AuditTaskSummary, UnknownModelCallView } from "../../bindings/yuanjian/internal/audit";
import type { ReportSummary } from "../../bindings/yuanjian/internal/reports";
import { StatusBadge } from "../fx/StatusBadge";
import { Timeline } from "../fx/Timeline";
import type { TimelineEntry } from "../fx/Timeline";
import { Button, Chip, PageHeader, SectionCard, Spinner } from "../components/ui";
import { describeError } from "../lib/errors";
import { taskStateMeta, worktreeStateMeta } from "../lib/status";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import type { Mode } from "../stores/useWorkspaceStore";

const modeMeta: Record<Mode, { label: string; icon: typeof Code2 }> = {
  coding: { label: "编码工作台", icon: Code2 },
  audit: { label: "安全审计", icon: ShieldAlert },
};

/** TasksView 统一任务中心：真实汇总双模式对话、审计流水线、未知调用告警、Worktree 审批草案、容器执行与冻结报告。 */
export function TasksView() {
  const project = useWorkspaceStore((store) => store.project);
  const projectID = project?.ProjectID ?? null;
  const coding = useWorkspaceStore((store) => store.modes.coding);
  const audit = useWorkspaceStore((store) => store.modes.audit);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const cancel = useWorkspaceStore((store) => store.cancel);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);

  const [auditTasks, setAuditTasks] = useState<AuditTaskSummary[]>([]);
  const [unknownCalls, setUnknownCalls] = useState<UnknownModelCallView[]>([]);
  const [worktrees, setWorktrees] = useState<WorktreeTaskSummary[]>([]);
  const [executions, setExecutions] = useState<ExecutionSummary[]>([]);
  const [reports, setReports] = useState<ReportSummary[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const loadAll = useCallback(async () => {
    if (projectID === null) {
      setAuditTasks([]);
      setUnknownCalls([]);
      setWorktrees([]);
      setExecutions([]);
      setReports([]);
      return;
    }
    setBusy(true);
    try {
      const [aTasks, uCalls, wTasks, execs, reps] = await Promise.all([
        AuditService.ListAuditTasks(projectID),
        AuditService.ListUnknownModelCalls(projectID),
        EditService.ListWorktreeTasks(projectID),
        SandboxService.ListExecutions(projectID, 8),
        ReportService.ListReports(projectID),
      ]);
      setAuditTasks(aTasks ?? []);
      setUnknownCalls(uCalls ?? []);
      setWorktrees(wTasks ?? []);
      setExecutions(execs ?? []);
      setReports(reps ?? []);
      setError(null);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  }, [projectID]);

  useEffect(() => {
    void loadAll();
  }, [loadAll]);

  const openCodingDiff = (): void => {
    setNav("coding");
    useLayoutStore.setState((cur) => ({ workOpen: true, inspectorTab: "diff", diffVersion: cur.diffVersion + 1 }));
  };

  const sessions: readonly (readonly [Mode, typeof coding])[] = [
    ["coding", coding],
    ["audit", audit],
  ];

  const entries: TimelineEntry[] = sessions.map(([mode, state]): TimelineEntry => {
    const Icon = modeMeta[mode].icon;
    const running = state.activeTaskID !== null;
    const errored = state.error !== null;
    return {
      id: mode,
      title: modeMeta[mode].label,
      time: `${state.turns.length} 轮问答`,
      content: (
        <div className="flex flex-wrap items-center gap-2">
          <Icon className="size-3.5 text-accent" aria-hidden="true" />
          {running ? (
            <Chip tone="accent">
              <Spinner className="size-2.5" />
              运行中
            </Chip>
          ) : errored ? (
            <Chip tone="bad">
              <AlertTriangle className="size-3" aria-hidden="true" />
              异常
            </Chip>
          ) : (
            <Chip>空闲</Chip>
          )}
          {state.error !== null && <span className="text-bad">{state.error}</span>}
          <span className="flex-1" />
          {running && (
            <Button variant="warn" size="small" onClick={() => void cancel(mode)}>
              中断
            </Button>
          )}
          <Button variant="ghost" size="small" onClick={() => setNav(mode)}>
            跳转
          </Button>
        </div>
      ),
    };
  });

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-4xl flex-col gap-5 px-6 py-7">
        <div className="flex flex-wrap items-end justify-between gap-3">
          <PageHeader
            title="任务中心"
            description="统一汇总双模式会话、Clearwing 六阶段审计流水线、Worktree 隔离审批/暂存草案、容器执行与冻结报告。"
          />
          <Button size="small" disabled={busy || projectID === null} onClick={() => void loadAll()}>
            <RefreshCw className="size-3" aria-hidden="true" />
            刷新全部
          </Button>
        </div>

        {error !== null && (
          <p role="alert" className="rounded-[10px] border border-bad/35 bg-bad-soft px-3 py-2 text-xs text-bad">
            {error}
          </p>
        )}

        {unknownCalls.length > 0 && (
          <div className="flex flex-wrap items-center gap-2 rounded-[12px] border border-warn/40 bg-warn/10 px-4 py-3 text-xs text-warn">
            <AlertTriangle className="size-4 shrink-0" aria-hidden="true" />
            <span>
              当前项目存在 <strong>{unknownCalls.length}</strong> 条状态未知的模型调用，严禁自动重发；请前往审计工作台人工核实处置。
            </span>
            <span className="flex-1" />
            <Button size="small" variant="secondary" onClick={() => setNav("audit")}>
              前往处置
            </Button>
          </div>
        )}

        <SectionCard title="对话会话脉络">
          <Timeline entries={entries} />
        </SectionCard>

        {projectID !== null && (
          <>
            <SectionCard
              title={`安全审计流水线任务（${auditTasks.length}）`}
              description="支持暂停、恢复断点续跑与取消；阶段 0–5 全状态持久化。"
              actions={
                <Button size="small" variant="ghost" onClick={() => setNav("audit")}>
                  进入审计驾驶舱
                </Button>
              }
            >
              {auditTasks.length === 0 ? (
                <p className="text-xs text-fg-ghost">暂无正式审计任务。</p>
              ) : (
                <ul className="space-y-2 text-xs">
                  {auditTasks.map((t) => (
                    <li key={t.task_id} className="flex flex-wrap items-center gap-2 rounded-[10px] border border-line bg-pill/40 px-3 py-2">
                      <ShieldAlert className="size-3.5 text-accent" aria-hidden="true" />
                      <span className="font-mono text-fg">{t.task_id.slice(-8)}</span>
                      <StatusBadge meta={taskStateMeta(t.state)} />
                      <Chip tone="neutral">{t.current_stage}</Chip>
                      <span className="num text-fg-subtle">{t.done_items}/{t.total_items} 工作项</span>
                      <span className="flex-1" />
                      {t.state === "running" && (
                        <Button
                          size="small"
                          variant="secondary"
                          onClick={() =>
                            void AuditService.PauseAudit(t.task_id, "user_paused")
                              .then(() => loadAll())
                              .catch((err: unknown) => setError(describeError(err)))
                          }
                        >
                          <Pause className="size-3" aria-hidden="true" />
                          暂停
                        </Button>
                      )}
                      {(t.state === "running" || t.state === "paused" || t.state === "queued") && (
                        <Button
                          size="small"
                          variant="ghost"
                          onClick={() =>
                            void AuditService.CancelAudit(t.task_id)
                              .then(() => loadAll())
                              .catch((err: unknown) => setError(describeError(err)))
                          }
                        >
                          <Square className="size-3" aria-hidden="true" />
                          取消
                        </Button>
                      )}
                      <Button size="small" variant="ghost" onClick={() => setNav("audit")}>查看</Button>
                    </li>
                  ))}
                </ul>
              )}
            </SectionCard>

            <SectionCard
              title={`Worktree 隔离修改与暂存草案（${worktrees.length}）`}
              description="同项目写操作严格串行（独占写锁），支持暂存草案释放写锁。"
              actions={
                <Button size="small" variant="secondary" onClick={openCodingDiff}>
                  <FileDiff className="size-3" aria-hidden="true" />
                  打开 Diff 审批
                </Button>
              }
            >
              {worktrees.length === 0 ? (
                <p className="text-xs text-fg-ghost">当前没有待审批修改或暂存草案。</p>
              ) : (
                <ul className="space-y-2 text-xs">
                  {worktrees.map((w) => (
                    <li key={w.task_id} className="flex flex-wrap items-center gap-2 rounded-[10px] border border-line bg-pill/40 px-3 py-2">
                      <FileDiff className="size-3.5 text-accent" aria-hidden="true" />
                      <span className="font-mono text-fg">{w.task_id.slice(-8)}</span>
                      <Chip tone="neutral">{w.has_worktree ? "隔离 Worktree" : w.draft_art_id ? "已暂存草案" : "待处理"}</Chip>
                      <StatusBadge meta={worktreeStateMeta(w.state)} />
                      <span className="flex-1" />
                      <Button size="small" variant="ghost" onClick={openCodingDiff}>前往审批</Button>
                    </li>
                  ))}
                </ul>
              )}
            </SectionCard>

            <div className="grid gap-4 md:grid-cols-2">
              <SectionCard
                title={`最近容器执行（${executions.length}）`}
                actions={
                  <Button size="small" variant="ghost" onClick={() => setTerminalOpen(true)}>
                    <Terminal className="size-3" aria-hidden="true" />
                    终端抽屉
                  </Button>
                }
              >
                {executions.length === 0 ? (
                  <p className="text-xs text-fg-ghost">暂无容器执行记录。</p>
                ) : (
                  <ul className="space-y-1.5 text-xs">
                    {executions.map((ex) => (
                      <li key={ex.execution_id} className="flex items-center gap-2 rounded-[8px] border border-line bg-pill/40 px-2.5 py-1.5">
                        <Chip tone={ex.status === "passed" ? "ok" : ex.status === "blocked" ? "warn" : "bad"} className="h-4 text-[10px]">
                          {ex.status}
                        </Chip>
                        <span className="font-mono text-[11px]">{ex.kind}</span>
                        <span className="min-w-0 flex-1 truncate font-mono text-[10.5px] text-fg-ghost">
                          {ex.command_text || ex.reason || ex.execution_id.slice(-8)}
                        </span>
                      </li>
                    ))}
                  </ul>
                )}
              </SectionCard>

              <SectionCard
                title={`已发布冻结报告（${reports.length}）`}
                actions={
                  <Button size="small" variant="ghost" onClick={() => setNav("audit")}>
                    <FileText className="size-3" aria-hidden="true" />
                    报告管理
                  </Button>
                }
              >
                {reports.length === 0 ? (
                  <p className="text-xs text-fg-ghost">尚未发布冻结报告。</p>
                ) : (
                  <ul className="space-y-1.5 text-xs">
                    {reports.slice(0, 6).map((r) => (
                      <li key={r.report_id} className="flex items-center gap-2 rounded-[8px] border border-line bg-pill/40 px-2.5 py-1.5">
                        <span className="font-medium text-fg">v{r.version}</span>
                        <span className="font-mono text-[10.5px] text-fg-faint">{r.revision_label}</span>
                        <span className="ml-auto text-[10.5px] text-fg-subtle">
                          正式 {r.formal_count} / 未决 {r.pending_count}
                        </span>
                      </li>
                    ))}
                  </ul>
                )}
              </SectionCard>
            </div>
          </>
        )}
      </div>
    </div>
  );
}
