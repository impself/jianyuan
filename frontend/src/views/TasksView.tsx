import { AlertTriangle, Code2, ListChecks, ShieldAlert } from "lucide-react";

import { Button, Chip, PageHeader, SectionCard, Spinner } from "../components/ui";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import type { Mode } from "../stores/useWorkspaceStore";

const modeMeta: Record<Mode, { label: string; icon: typeof Code2 }> = {
  coding: { label: "编码工作台", icon: Code2 },
  audit: { label: "安全审计", icon: ShieldAlert },
};

/** TasksView 任务队列：严格基于真实活跃会话状态汇总，不展示虚构的并发任务。 */
export function TasksView() {
  const coding = useWorkspaceStore((store) => store.modes.coding);
  const audit = useWorkspaceStore((store) => store.modes.audit);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const cancel = useWorkspaceStore((store) => store.cancel);

  const sessions: readonly (readonly [Mode, typeof coding])[] = [
    ["coding", coding],
    ["audit", audit],
  ];

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-3xl flex-col gap-5 px-6 py-7">
        <PageHeader
          title="任务队列"
          description="实时汇总当前会话的执行状态。多路并行狩猎、独立评审、代码大扫除与人工审批队列将在对应阶段接入。"
        />

        <SectionCard title="活跃会话状态">
          <ul className="divide-y divide-line">
            {sessions.map(([mode, state]) => {
              const Icon = modeMeta[mode].icon;
              const running = state.activeTaskID !== null;
              const errored = state.error !== null;
              return (
                <li key={mode} className="flex flex-wrap items-center gap-3 py-2.5 text-[13px] first:pt-0 last:pb-0">
                  <span className="flex min-w-28 items-center gap-2 font-medium text-fg">
                    <Icon className="size-3.5 text-accent" aria-hidden="true" />
                    {modeMeta[mode].label}
                  </span>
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
                  <span className="num text-xs text-fg-subtle">{state.turns.length} 轮问答</span>
                  <div className="ml-auto flex items-center gap-1.5">
                    {running && (
                      <Button variant="warn" size="small" onClick={() => void cancel(mode)}>
                        中断
                      </Button>
                    )}
                    <Button variant="ghost" size="small" onClick={() => setNav(mode)}>
                      跳转
                    </Button>
                  </div>
                </li>
              );
            })}
          </ul>
        </SectionCard>

        <p className="flex items-center gap-2 rounded-[10px] border border-line bg-pill/60 px-3.5 py-2.5 text-xs text-fg-subtle">
          <ListChecks className="size-4 shrink-0 text-fg-faint" aria-hidden="true" />
          并行审计（8 并发 Hunter）、Worktree 修改审批与大扫除任务将在阶段 3–4 接入并在此统一调度。
        </p>
      </div>
    </div>
  );
}
