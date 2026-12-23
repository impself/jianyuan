import { FileCode, FlaskConical } from "lucide-react";

import type { BlindReviewDetail, BlindReviewRoundDetail, FindingItemView } from "../../bindings/yuanjian/internal/audit";
import { FamilyDrawer } from "../fx/FamilyDrawer";
import type { DrawerStep } from "../fx/FamilyDrawer";
import { StatusBadge } from "../fx/StatusBadge";
import {
  changeKindMeta,
  dispositionMeta,
  evidenceMeta,
  severityMeta,
  validityMeta,
  verdictMeta,
} from "../lib/status";
import { Button } from "./ui";

export interface FindingDrawerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  finding: FindingItemView | null;
  detail: BlindReviewDetail | null;
  loading: boolean;
  onOpenWorkbench: () => void;
}

function RoundCard({ round }: { round: BlindReviewRoundDetail }) {
  const sections: readonly { title: string; items: string[] | null }[] = [
    { title: "支持证据", items: round.supporting_refs },
    { title: "反证", items: round.counter_evidence },
    { title: "缺失材料", items: round.missing_info },
  ];
  return (
    <article className="rounded-[12px] border border-line bg-pill/40 p-3 text-xs">
      <header className="flex flex-wrap items-center gap-1.5">
        <span className="num font-mono text-[11px] text-fg-faint">第 {round.round} 轮</span>
        <span className="truncate font-mono text-[11px] text-fg-subtle">{round.model_name}</span>
        {round.is_heterogeneous && (
          <span className="rounded-full bg-accent-soft px-2 py-0.5 text-[10.5px] text-accent">异构模型</span>
        )}
        <span className="flex-1" />
        <StatusBadge meta={verdictMeta(round.verdict)} />
      </header>
      {(round.obligations ?? []).length > 0 && (
        <div className="mt-2">
          <p className="text-[11px] text-fg-faint">证明义务核验</p>
          <ul className="mt-1 space-y-1 text-fg-subtle">
            {(round.obligations ?? []).map((ob) => (
              <li key={ob.id} className="flex flex-wrap gap-1.5">
                <span className="font-mono text-[10.5px] text-fg">[{ob.status}]</span>
                <span className="font-medium text-fg">{ob.label}</span>
                {(ob.code_refs ?? []).length > 0 && (
                  <span className="font-mono text-[10.5px] text-fg-faint">{(ob.code_refs ?? []).join(", ")}</span>
                )}
                {ob.note && <span className="break-words">— {ob.note}</span>}
              </li>
            ))}
          </ul>
        </div>
      )}
      {round.reachability_check && (
        <p className="mt-2 text-fg-subtle">
          <span className="text-fg-faint">可达性复核：</span>
          {round.reachability_check}
        </p>
      )}
      {round.business_impact_check && (
        <p className="mt-1 text-fg-subtle">
          <span className="text-fg-faint">业务影响复核：</span>
          {round.business_impact_check}
        </p>
      )}
      {round.analysis_process && (
        <p className="mt-1 text-fg-subtle">
          <span className="text-fg-faint">复核分析过程：</span>
          {round.analysis_process}
        </p>
      )}
      {sections.map((section) =>
        section.items !== null && section.items.length > 0 ? (
          <div key={section.title} className="mt-2">
            <p className="text-[11px] text-fg-faint">{section.title}</p>
            <ul className="mt-1 space-y-1 text-fg-subtle">
              {section.items.map((item, index) => (
                <li key={index} className="flex gap-1.5">
                  <span aria-hidden="true" className="text-fg-ghost">
                    ·
                  </span>
                  <span className="min-w-0 flex-1 break-words">{item}</span>
                </li>
              ))}
            </ul>
          </div>
        ) : null,
      )}
    </article>
  );
}

/** FindingDrawer：在问题总览点条目后滑出的多级抽屉（概览 → 源码切片 → 盲复核轮次 → 补丁判据日志）。 */
export function FindingDrawer({ open, onOpenChange, finding, detail, loading, onOpenWorkbench }: FindingDrawerProps) {
  const rounds = detail?.reviews ?? [];
  const logs = detail?.patch_proof_logs ?? [];
  const location = finding === null ? "" : finding.file_path + ":" + finding.start_line + "-" + finding.end_line;

  const steps: readonly DrawerStep[] =
    finding === null
      ? []
      : [
          {
            key: "overview",
            title: "概览",
            content: (drill) => (
              <div className="space-y-3 text-xs">
                <div className="flex flex-wrap items-center gap-1.5">
                  <StatusBadge meta={severityMeta(finding.severity)} />
                  <StatusBadge meta={evidenceMeta(detail?.evidence_level ?? finding.evidence_level)} />
                  <StatusBadge meta={dispositionMeta(detail?.disposition ?? finding.disposition)} />
                  <StatusBadge meta={validityMeta(detail?.validity ?? finding.validity)} />
                  <StatusBadge meta={changeKindMeta(finding.change_kind)} />
                </div>
                <h3 className="text-[14px] font-semibold text-fg">{finding.title}</h3>
                <p className="font-mono text-[11px] text-fg-subtle">{location}</p>
                <dl className="grid grid-cols-[5rem_minmax(0,1fr)] gap-y-1.5 rounded-[12px] border border-line bg-pill/40 p-3">
                  <dt className="text-fg-faint">漏洞类别</dt>
                  <dd className="text-fg">{finding.vuln_class}</dd>
                  <dt className="text-fg-faint">变体轮次</dt>
                  <dd className="num text-fg">{finding.variant_round}</dd>
                </dl>
                <div className="rounded-[12px] border border-line bg-pill/40 p-3">
                  <p className="text-[11px] text-fg-faint">Hunter 中性陈述</p>
                  <p className="mt-1 break-words text-fg">
                    {loading ? "正在读取盲复核原件…" : (detail?.hunter_claim ?? "暂无陈述")}
                  </p>
                </div>
                {detail !== null &&
                  ((detail.business_context ?? "") !== "" ||
                    (detail.reachability ?? "") !== "" ||
                    (detail.business_impact ?? "") !== "") && (
                    <dl className="space-y-2 rounded-[12px] border border-line bg-pill/40 p-3">
                      {detail.business_context && (
                        <div>
                          <dt className="text-[11px] text-fg-faint">业务背景</dt>
                          <dd className="mt-0.5 break-words text-fg-subtle">{detail.business_context}</dd>
                        </div>
                      )}
                      {detail.reachability && (
                        <div>
                          <dt className="text-[11px] text-fg-faint">真实可达性</dt>
                          <dd className="mt-0.5 break-words text-fg-subtle">{detail.reachability}</dd>
                        </div>
                      )}
                      {detail.business_impact && (
                        <div>
                          <dt className="text-[11px] text-fg-faint">具体业务影响</dt>
                          <dd className="mt-0.5 break-words text-fg">{detail.business_impact}</dd>
                        </div>
                      )}
                    </dl>
                  )}
                {detail !== null &&
                  ((detail.analysis_steps ?? []).length > 0 || (detail.reasoning ?? "") !== "") && (
                    <div className="rounded-[12px] border border-line bg-pill/40 p-3">
                      <p className="text-[11px] text-fg-faint">漏洞分析过程</p>
                      {(detail.analysis_steps ?? []).length > 0 && (
                        <ol className="mt-1 list-decimal space-y-1 pl-4 text-fg-subtle">
                          {(detail.analysis_steps ?? []).map((step, idx) => (
                            <li key={idx} className="break-words">
                              {step}
                            </li>
                          ))}
                        </ol>
                      )}
                      {detail.reasoning && (
                        <p className="mt-1.5 break-words text-fg-subtle">{detail.reasoning}</p>
                      )}
                    </div>
                  )}
                <div className="flex flex-wrap gap-2">
                  <Button size="small" onClick={() => drill("slice")}>
                    <FileCode className="size-3.5" aria-hidden="true" />
                    源码切片
                  </Button>
                  <Button size="small" onClick={() => drill("rounds")}>
                    <FlaskConical className="size-3.5" aria-hidden="true" />
                    盲复核轮次
                  </Button>
                  <Button variant="primary" size="small" onClick={onOpenWorkbench}>
                    进入盲复核工作台
                  </Button>
                </div>
              </div>
            ),
          },
          {
            key: "slice",
            title: "源码切片",
            content: (drill) => (
              <div className="space-y-3 text-xs">
                <p className="font-mono text-[11px] text-fg-subtle">{location}</p>
                <pre className="prism-code-body max-h-[52vh] overflow-auto rounded-[12px] border border-line p-3 font-mono text-[11.5px] leading-[19px]">
                  {loading
                    ? "正在读取源码切片…"
                    : detail !== null && detail.code_slice !== ""
                      ? detail.code_slice
                      : "未读取到源码切片（文件可能已移除、超出授权范围或读取失败）。"}
                </pre>
                <Button size="small" onClick={() => drill("rounds")}>
                  <FlaskConical className="size-3.5" aria-hidden="true" />
                  查看盲复核轮次
                </Button>
              </div>
            ),
          },
          {
            key: "rounds",
            title: "盲复核轮次",
            content: () => (
              <div className="space-y-2.5">
                {rounds.length === 0 ? (
                  <p className="rounded-[12px] border border-line bg-pill/40 px-4 py-8 text-center text-xs text-fg-ghost">
                    {loading ? "正在读取复核原件…" : "这条问题还没有盲复核轮次记录。"}
                  </p>
                ) : (
                  rounds.map((round) => <RoundCard key={round.round} round={round} />)
                )}
              </div>
            ),
          },
          {
            key: "proof",
            title: "补丁判据日志",
            content: () => (
              <div className="space-y-2 text-xs">
                {logs.length === 0 ? (
                  <p className="rounded-[12px] border border-line bg-pill/40 px-4 py-8 text-center text-fg-ghost">
                    还没有容器补丁判据日志。在「补丁判据」页签发起后，真实日志会出现在这里。
                  </p>
                ) : (
                  logs.map((log, index) => (
                    <pre
                      key={index}
                      className="prism-code-body max-h-40 overflow-auto rounded-[12px] border border-line p-3 font-mono text-[11px] leading-[18px] text-fg-subtle"
                    >
                      {log}
                    </pre>
                  ))
                )}
              </div>
            ),
          },
        ];

  return <FamilyDrawer open={open} onOpenChange={onOpenChange} title="安全问题详情" steps={steps} />;
}
