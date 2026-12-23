import { ScanSearch, ShieldAlert } from "lucide-react";

import type { TaskReviewSnapshot, WorktreeDiffView } from "../../bindings/yuanjian/internal/app";
import { Beam } from "../fx/Beam";
import { SlidingNumber } from "../fx/SlidingNumber";
import { StatusBadge } from "../fx/StatusBadge";
import type { StatusMeta } from "../lib/status";
import { reviewDepthMeta, reviewTierMeta, reviewVerdictMeta, riskCategoryMeta } from "../lib/status";
import { Button, Chip } from "./ui";

/** 审批面板里的互斥动作：同一时刻只允许一个写操作在飞。 */
export type DiffBusyAction = "apply" | "shelve" | "resume" | "group" | "review" | null;

type ReviewChecks = TaskReviewSnapshot["checks"];
type ReviewReportView = NonNullable<TaskReviewSnapshot["report"]>;
type OrphanCandidateView = NonNullable<WorktreeDiffView["companion_candidates"]>[number];

/** 确定性检查结论：没有容器或没执行时如实说「未执行」，绝不伪装成通过。 */
function checksMeta(checks: ReviewChecks): StatusMeta {
  if (checks.no_container) {
    return {
      label: "检查未执行（无容器）",
      tone: "warn",
      icon: "CircleHelp",
      hint: "本机没有可用的 Docker / Podman，检查被如实拒绝",
    };
  }
  if (!checks.executed) return { label: "检查未执行", tone: "warn", icon: "CircleHelp" };
  return checks.passed
    ? { label: "确定性检查通过", tone: "ok", icon: "CircleCheck" }
    : { label: "确定性检查失败", tone: "bad", icon: "TriangleAlert" };
}

export interface DiffReviewSummaryProps {
  review: TaskReviewSnapshot | null;
  companions: readonly OrphanCandidateView[];
  checkLog: string | null;
  busyAction: DiffBusyAction;
  onLoadCheckLog: (executionID: string) => void;
  onManualReview: () => void;
  onRouteToAudit: () => void;
}

/** DiffReviewSummary：分级评审结论 + 高风险安全触发横幅（Border Beam 包裹，一键转安全审计）。 */
export function DiffReviewSummary({
  review,
  companions,
  checkLog,
  busyAction,
  onLoadCheckLog,
  onManualReview,
  onRouteToAudit,
}: DiffReviewSummaryProps) {
  const report: ReviewReportView | null = review?.report ?? null;
  const triggers = report?.security_risk_triggers ?? [];
  const dupCount = report?.duplication_findings?.length ?? 0;
  const archCount = report?.architecture_violations?.length ?? 0;
  const deadCount = report?.leftover_dead_code?.length ?? 0;
  const companionText =
    companions.length > 0
      ? `伴随清理线索（${companions.length}）：${companions.slice(0, 4).map((item) => item.symbol_ref).join("、")}${companions.length > 4 ? " 等" : ""}`
      : null;

  return (
    <div className="shrink-0 space-y-2 text-[11px]">
      {triggers.length > 0 && (
        <Beam size="md" className="block rounded-[12px]">
          <div className="rounded-[12px] border border-bad/35 bg-bad-soft/55 p-2.5">
            <div className="flex flex-wrap items-center gap-2">
              <ShieldAlert className="size-4 shrink-0 text-bad" aria-hidden="true" />
              <span className="flex items-center gap-1 text-[12px] font-semibold text-fg">
                命中
                <SlidingNumber value={triggers.length} className="text-bad" />
                项高风险安全触发
              </span>
              <span className="flex-1" />
              <Button variant="warn" size="small" onClick={onRouteToAudit}>
                <ScanSearch className="size-3.5" aria-hidden="true" />
                转入安全审计深挖
              </Button>
            </div>
            <ul className="mt-2 space-y-1">
              {triggers.slice(0, 4).map((trigger, index) => (
                <li key={`${trigger.path}:${trigger.line}:${index}`} className="flex flex-wrap items-center gap-1.5">
                  <StatusBadge meta={riskCategoryMeta(trigger.category)} />
                  <span className="font-mono text-fg-subtle">
                    {trigger.path}
                    {trigger.line > 0 ? `:${trigger.line}` : ""}
                  </span>
                  <span className="min-w-0 flex-1 truncate text-fg-faint" title={trigger.reason}>
                    {trigger.reason}
                  </span>
                </li>
              ))}
            </ul>
            {triggers.length > 4 && (
              <p className="mt-1 text-[10.5px] text-fg-ghost">
                另有 {triggers.length - 4} 项触发未展开，转入安全审计可查看全部。
              </p>
            )}
          </div>
        </Beam>
      )}

      {review !== null && (
        <div className="space-y-1.5 rounded-[12px] border border-line bg-pill/45 p-2.5">
          <div className="flex flex-wrap items-center gap-1.5">
            {report !== null && <StatusBadge meta={reviewTierMeta(report.classified_tier)} />}
            {report !== null && <StatusBadge meta={reviewDepthMeta(report.tier)} />}
            {report !== null && <StatusBadge meta={reviewVerdictMeta(report.verdict)} />}
            <StatusBadge meta={checksMeta(review.checks)} />
            {review.rework_count > 0 && (
              <Chip tone={review.rework_stopped === true ? "bad" : "accent"}>
                返工 {review.rework_count}/2{review.rework_stopped === true ? "（已达上限交人工）" : ""}
              </Chip>
            )}
            {report?.heterogeneous === true && <Chip tone="accent">异构模型</Chip>}
            <span className="flex-1" />
            {review.check_execution_id !== undefined && review.check_execution_id !== "" && (
              <Button variant="ghost" size="small" onClick={() => onLoadCheckLog(review.check_execution_id ?? "")}>
                查看日志
              </Button>
            )}
            {(report?.tier === "none" || Boolean(review.review_error)) && (
              <Button variant="secondary" size="small" disabled={busyAction !== null} onClick={onManualReview}>
                {busyAction === "review" ? "评审中…" : "手动触发评审"}
              </Button>
            )}
          </div>
          {Boolean(review.review_error) && <p className="text-bad">评审失败：{review.review_error}</p>}
          {(dupCount > 0 || archCount > 0 || deadCount > 0) && (
            <p className="flex flex-wrap items-center gap-1 text-fg-subtle">
              <span>评审发现：</span>
              <span className="flex items-center gap-1">
                重复
                <SlidingNumber value={dupCount} />
              </span>
              <span aria-hidden="true">·</span>
              <span className="flex items-center gap-1">
                分层越界
                <SlidingNumber value={archCount} />
              </span>
              <span aria-hidden="true">·</span>
              <span className="flex items-center gap-1">
                遗留死代码
                <SlidingNumber value={deadCount} />
              </span>
            </p>
          )}
          {companionText !== null && <p className="text-warn">{companionText}</p>}
          {checkLog !== null && (
            <pre className="max-h-28 overflow-auto rounded border border-line bg-side p-2 font-mono text-[10px] text-fg-subtle">
              {checkLog}
            </pre>
          )}
        </div>
      )}

      {review === null && companionText !== null && (
        <p className="rounded-[12px] border border-warn/30 bg-warn-soft/40 px-2.5 py-2 text-warn">{companionText}</p>
      )}
    </div>
  );
}
