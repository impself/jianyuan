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

/** AuditView 是审计工作台：六阶段流水线入口占位，加上独立的审计主会话。 */
export function AuditView() {
  return (
    <div className="flex h-full flex-col">
      <section aria-label="审计流水线" className="shrink-0 border-b border-ink-800 bg-ink-900">
        <div className="flex items-center gap-2 px-4 pt-2.5">
          <h2 className="text-xs font-semibold text-paper-50">Clearwing 六阶段流水线</h2>
          <Chip>阶段 4 接入</Chip>
        </div>
        <ol className="flex overflow-x-auto px-2 pb-2.5">
          {stages.map((stage) => (
            <li key={stage.step} className="flex min-w-44 flex-1 items-center gap-2 px-2 py-1.5">
              <span className="flex size-5 shrink-0 items-center justify-center rounded-full border border-dashed border-ink-700 font-mono text-[11px] text-paper-500">
                {stage.step}
              </span>
              <span className="min-w-0">
                <span className="block truncate text-xs text-paper-300">{stage.name}</span>
                <span className="block truncate text-[11px] text-paper-500">{stage.detail}</span>
              </span>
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
