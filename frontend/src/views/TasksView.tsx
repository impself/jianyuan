import { ListChecks } from "lucide-react";

import { Chip, PageHeader, SectionCard } from "../components/ui";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import type { Mode } from "../stores/useWorkspaceStore";

const modeNames: Record<Mode, string> = { coding: "编码", audit: "审计" };

/** TasksView 是任务中心的入口：当前版本只汇总两个模式各自的只读提问，任务树与审批队列随后续阶段接入。 */
export function TasksView() {
  const coding = useWorkspaceStore((store) => store.modes.coding);
  const audit = useWorkspaceStore((store) => store.modes.audit);
  const sessions: readonly (readonly [Mode, typeof coding])[] = [
    ["coding", coding],
    ["audit", audit],
  ];
  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-3xl flex-col gap-6 px-8 py-8">
        <PageHeader
          title="任务"
          description="并行任务树、实时事件流与待审批队列会在这里汇总。当前版本只有两个模式各自的只读提问。"
        />
        <SectionCard title="当前会话">
          <ul className="divide-y divide-line">
            {sessions.map(([mode, state]) => (
              <li key={mode} className="flex items-center gap-3 py-2.5 text-[13px] first:pt-0 last:pb-0">
                <span className="w-10 font-medium text-fg">{modeNames[mode]}</span>
                {state.activeTaskID !== null ? (
                  <Chip tone="ok">提问进行中</Chip>
                ) : (
                  <Chip>空闲</Chip>
                )}
                <span className="ml-auto font-mono text-xs text-fg-subtle">{state.turns.length} 轮问答</span>
              </li>
            ))}
          </ul>
        </SectionCard>
        <p className="flex items-center gap-2 text-[13px] text-fg-subtle">
          <ListChecks className="size-4 shrink-0" aria-hidden="true" />
          并行审计任务、独立评审与大扫除的进度，会在对应阶段接入后出现在这里。
        </p>
      </div>
    </div>
  );
}
