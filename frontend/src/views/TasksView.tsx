import { AlertTriangle, Code2, ListChecks, ShieldAlert } from "lucide-react";

import { Timeline } from "../fx/Timeline";
import type { TimelineEntry } from "../fx/Timeline";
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

  const entries: TimelineEntry[] = [
    ...sessions.map(([mode, state]): TimelineEntry => {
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
    }),
    {
      id: "roadmap",
      title: "后续接入",
      time: "规划中",
      content: (
        <p className="flex items-start gap-2">
          <ListChecks className="mt-0.5 size-3.5 shrink-0 text-fg-faint" aria-hidden="true" />
          <span>
            并行审计（8 并发 Hunter）、Worktree 修改审批与代码大扫除任务将在对应阶段接入，并在这里统一调度。
          </span>
        </p>
      ),
    },
  ];

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-3xl flex-col gap-5 px-6 py-7">
        <PageHeader
          title="任务队列"
          description="实时汇总当前会话的执行状态。多路并行狩猎、独立评审、代码大扫除与人工审批队列将在对应阶段接入。"
        />

        <SectionCard title="会话与任务脉络">
          <Timeline entries={entries} />
        </SectionCard>
      </div>
    </div>
  );
}
