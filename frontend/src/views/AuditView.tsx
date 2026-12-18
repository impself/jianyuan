import { ChatPanel } from "../components/ChatPanel";
import { Chip } from "../components/ui";

/** stages 是 Clearwing 六阶段流水线；它们是真实的先后顺序，所以带序号。本步只展示入口，实现在阶段 4。 */
const stages = [
  { step: "0", name: "静态预处理", detail: "枚举 · 调用图 · 污点" },
  { step: "1", name: "A/B/C 切片", detail: "按风险切分工作项" },
  { step: "2", name: "并行狩猎", detail: "8 路独立 Hunter" },
  { step: "3", name: "对抗盲复核", detail: "独立只读复核证伪" },
  { step: "4", name: "PoC 与补丁判据", detail: "容器内复现与修复验证" },
  { step: "5", name: "变体与报告", detail: "同源变体 · 冻结报告" },
];

/** AuditView 是审计工作台：顶部一条六阶段流水线入口占位，下面是独立的审计主会话。 */
export function AuditView() {
  return (
    <div className="flex h-full flex-col">
      <section aria-label="审计流水线" className="shrink-0 border-b border-line px-4 py-2">
        <div className="mb-1 flex items-center gap-2">
          <h2 className="text-xs font-medium text-fg-subtle">Clearwing 六阶段流水线</h2>
          <Chip>阶段 4 接入</Chip>
        </div>
        <ol className="flex items-center gap-1 overflow-x-auto">
          {stages.map((stage, index) => (
            <li key={stage.step} className="flex min-w-44 flex-1 items-center gap-2.5 rounded-lg px-2 py-1.5">
              <span className="flex size-6 shrink-0 items-center justify-center rounded-full border border-dashed border-fg-faint font-mono text-[11px] text-fg-subtle">
                {stage.step}
              </span>
              <span className="min-w-0">
                <span className="block truncate text-[13px] text-fg">{stage.name}</span>
                <span className="block truncate text-[11px] text-fg-faint">{stage.detail}</span>
              </span>
              {index < stages.length - 1 && <span className="mx-1 h-px flex-1 bg-line" aria-hidden="true" />}
            </li>
          ))}
        </ol>
      </section>
      <div className="min-h-0 flex-1">
        <ChatPanel mode="audit" />
      </div>
    </div>
  );
}
