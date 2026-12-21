import { ChatPanel } from "../components/ChatPanel";
import { Chip } from "../components/ui";

const stages = [
  { step: "0", name: "静态预处理", detail: "枚举 · 调用图 · 污点" },
  { step: "1", name: "A/B/C 切片", detail: "按风险切分工作项" },
  { step: "2", name: "并行狩猎", detail: "8 路独立 Hunter" },
  { step: "3", name: "对抗盲复核", detail: "独立只读复核证伪" },
  { step: "4", name: "PoC 与补丁", detail: "容器复现与修复验证" },
  { step: "5", name: "变体与报告", detail: "同源变体 · 冻结报告" },
];

/** AuditView 是安全审计工作台：顶部响应式六阶段流水线（窄窗自动换行不溢出），下方独立审计会话。 */
export function AuditView() {
  return (
    <div className="flex h-full flex-col">
      <section aria-label="审计流水线" className="shrink-0 border-b border-line bg-card/45 px-5 py-2.5 backdrop-blur-sm">
        <div className="mb-1.5 flex items-center gap-2">
          <h2 className="text-[11px] font-medium tracking-wide text-fg-subtle">Clearwing 六阶段流水线</h2>
          <Chip>阶段 4 接入</Chip>
        </div>
        <ol className="grid grid-cols-2 gap-1.5 md:grid-cols-3 2xl:grid-cols-6">
          {stages.map((stage) => (
            <li
              key={stage.step}
              className="flex min-w-0 items-center gap-2 rounded-[9px] border border-line bg-pill/70 px-2.5 py-1.5"
            >
              <span className="num flex size-5 shrink-0 items-center justify-center rounded-full border border-dashed border-line-strong text-[11px] text-fg-subtle">
                {stage.step}
              </span>
              <span className="min-w-0">
                <span className="block truncate text-xs font-medium text-fg">{stage.name}</span>
                <span className="block truncate text-[10px] text-fg-ghost">{stage.detail}</span>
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
