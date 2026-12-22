import { useState } from "react";
import { Eye, EyeOff, FlaskConical, ShieldCheck, ShieldX } from "lucide-react";

import { Button, Chip } from "./ui";

export interface BlindReviewRoundView {
  round: number;
  model_name: string;
  is_heterogeneous: boolean;
  verdict: string;
  supporting_refs: readonly string[];
  counter_evidence: readonly string[];
  missing_info: readonly string[];
}

export interface BlindReviewDrawerProps {
  title: string;
  filePath: string;
  startLine: number;
  endLine: number;
  evidenceLevel: string;
  disposition: string;
  hunterClaim: string;
  codeSlice: string;
  reviews: readonly BlindReviewRoundView[];
  patchProofLogs?: readonly string[];
  onHumanDecide?: (decision: "support" | "reject", reason: string) => void;
  onRunPatchProof?: () => void;
}

function evidenceTone(level: string): "ok" | "accent" | "warn" | "neutral" {
  if (level === "E4" || level === "E3") return "ok";
  if (level === "E2") return "accent";
  if (level === "E1") return "warn";
  return "neutral";
}

/** BlindReviewDrawer：展示 E0..E4 证据阶梯、源码切片、盲复核反证对照（人工裁决前默认折叠已有意见）及补丁判据入口。 */
export function BlindReviewDrawer({
  title,
  filePath,
  startLine,
  endLine,
  evidenceLevel,
  disposition,
  hunterClaim,
  codeSlice,
  reviews,
  patchProofLogs = [],
  onHumanDecide,
  onRunPatchProof,
}: BlindReviewDrawerProps) {
  const [revealOpinions, setRevealOpinions] = useState(disposition !== "pending");
  const [reason, setReason] = useState("");

  return (
    <section aria-label="对抗盲复核抽屉" className="space-y-3 rounded-[10px] border border-line bg-card/80 p-3 text-xs">
      <div className="flex flex-wrap items-center gap-2">
        <Chip tone={evidenceTone(evidenceLevel)}>{evidenceLevel}</Chip>
        <Chip tone="neutral">{disposition}</Chip>
        <span className="font-medium text-fg">{title}</span>
        <span className="font-mono text-[11px] text-fg-subtle">{filePath}:{startLine}-{endLine}</span>
        <span className="flex-1" />
        {onRunPatchProof && (
          <Button variant="secondary" size="small" onClick={onRunPatchProof}>
            <FlaskConical className="size-3.5" aria-hidden="true" />
            容器运行补丁判据
          </Button>
        )}
      </div>

      <pre className="max-h-48 overflow-auto rounded-[8px] border border-line bg-side p-2.5 font-mono text-[10.5px] text-fg-subtle">
        {codeSlice}
      </pre>

      <div className="flex items-center justify-between">
        <span className="text-[11px] text-fg-subtle">
          独立盲复核对比（人工首次裁决前默认折叠已有意见以防锚定）
        </span>
        <Button variant="ghost" size="small" onClick={() => setRevealOpinions((v) => !v)}>
          {revealOpinions ? <EyeOff className="size-3.5" aria-hidden="true" /> : <Eye className="size-3.5" aria-hidden="true" />}
          {revealOpinions ? "折叠意见" : "展开对比"}
        </Button>
      </div>

      {revealOpinions && (
        <div className="grid gap-2 md:grid-cols-2">
          <div className="space-y-1 rounded-[8px] border border-line bg-base p-2.5">
            <div className="font-medium text-fg">Hunter 中性陈述</div>
            <p className="text-[11px] text-fg-subtle">{hunterClaim || "—"}</p>
          </div>
          <div className="space-y-1.5 rounded-[8px] border border-line bg-base p-2.5">
            <div className="font-medium text-fg">独立 Verifier 证伪结论（{reviews.length} 轮）</div>
            {reviews.length === 0 ? (
              <p className="text-[11px] text-fg-ghost">尚未执行独立盲复核。</p>
            ) : (
              reviews.map((rv) => (
                <div key={rv.round} className="space-y-0.5 rounded bg-pill/50 p-2 text-[11px]">
                  <div className="flex items-center gap-1.5">
                    <Chip tone={rv.verdict === "support" ? "ok" : rv.verdict === "reject" ? "bad" : "warn"}>
                      R{rv.round} · {rv.verdict}
                    </Chip>
                    <span className="font-mono text-fg-subtle">{rv.model_name}</span>
                    {rv.is_heterogeneous && <Chip tone="accent">异构</Chip>}
                  </div>
                  {rv.counter_evidence.length > 0 && (
                    <p className="text-warn">反证：{rv.counter_evidence.join("；")}</p>
                  )}
                  {rv.supporting_refs.length > 0 && (
                    <p className="text-ok">依据：{rv.supporting_refs.join("；")}</p>
                  )}
                </div>
              ))
            )}
          </div>
        </div>
      )}

      {patchProofLogs.length > 0 && (
        <div className="space-y-1 rounded-[8px] border border-line bg-base p-2.5">
          <div className="font-medium text-fg">四步容器补丁判据日志</div>
          <pre className="max-h-40 overflow-auto font-mono text-[10px] text-fg-subtle">{patchProofLogs.join("\n")}</pre>
        </div>
      )}

      {onHumanDecide && (
        <div className="flex flex-wrap items-center gap-2 border-t border-line pt-2">
          <input
            className="h-7 min-w-0 flex-1 rounded border border-line bg-side px-2 text-[11px] text-fg"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            placeholder="人工裁决理由…"
            aria-label="盲复核裁决理由"
          />
          <Button variant="primary" size="small" onClick={() => onHumanDecide("support", reason.trim())}>
            <ShieldCheck className="size-3.5" aria-hidden="true" />
            裁决支持（升 E2）
          </Button>
          <Button variant="ghost" size="small" onClick={() => onHumanDecide("reject", reason.trim())}>
            <ShieldX className="size-3.5" aria-hidden="true" />
            裁决驳回
          </Button>
        </div>
      )}
    </section>
  );
}
