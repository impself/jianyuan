import { useState } from "react";
import { Ban, CheckCircle2, FlaskConical, ShieldCheck, ShieldX } from "lucide-react";

import { BotFace } from "../fx/BotFace";
import { Metal } from "../fx/Metal";
import { StatusBadge } from "../fx/StatusBadge";
import { dispositionMeta, evidenceMeta, validityMeta, verdictMeta } from "../lib/status";
import { Button, fieldClass, join, monoAreaClass } from "./ui";

export interface ProofObligationView {
  id: string;
  label: string;
  status: string;
  code_refs?: readonly string[] | null;
  note?: string;
}

export interface BlindReviewRoundView {
  round: number;
  model_name: string;
  is_heterogeneous: boolean;
  verdict: string;
  supporting_refs: readonly string[] | null;
  counter_evidence: readonly string[] | null;
  missing_info: readonly string[] | null;
  obligations?: readonly ProofObligationView[] | null;
  reachability_check?: string;
  business_impact_check?: string;
  analysis_process?: string;
}

export interface PatchProofFormInput {
  image: string;
  expectedPoCMarker: string;
  pocCommand: string;
  baselineTestCmd: string;
  pocFileRel: string;
  pocContent: string;
  patchFilesJson: string;
}

export interface BlindReviewWorkbenchProps {
  title: string;
  filePath: string;
  startLine: number;
  endLine: number;
  evidenceLevel: string;
  disposition: string;
  validity?: string;
  hunterClaim: string;
  businessContext?: string;
  reachability?: string;
  businessImpact?: string;
  trace?: readonly string[] | null;
  analysisSteps?: readonly string[] | null;
  reasoning?: string;
  codeSlice: string;
  reviews: readonly BlindReviewRoundView[];
  loadingDetail?: boolean;
  onHumanDecide?: (decision: "support" | "reject", reason: string) => void;
  onConfirmFinding?: (reason: string) => void;
  onExcludeFinding?: (reason: string) => void;
  onRestrictedClose?: (reason: string) => void;
}

function obligationStatusBadge(status: string): { label: string; className: string } {
  switch (status) {
    case "proven":
      return { label: "已证", className: "border-ok/40 bg-ok/10 text-ok" };
    case "disproven":
      return { label: "证伪", className: "border-bad/40 bg-bad/10 text-bad" };
    default:
      return { label: "未知", className: "border-warn/40 bg-warn/10 text-warn" };
  }
}

function canPromoteToE2(evidenceLevel: string, validity: string): boolean {
  return evidenceLevel !== "E0" && validity === "valid";
}

/**
 * BlindReviewWorkbench：多智能体对抗盲复核工作台。
 * 左栏是主张漏洞的 Hunter，右栏是独立证伪的 Verifier，两枚动态头像把对抗关系直接演出来；
 * 证据阶梯、源码切片、逐轮反证与人工裁决全部摊开，不藏在「AI 思考中」的黑盒里。
 */
export function BlindReviewWorkbench({
  title,
  filePath,
  startLine,
  endLine,
  evidenceLevel,
  disposition,
  validity = "valid",
  hunterClaim,
  businessContext = "",
  reachability = "",
  businessImpact = "",
  trace = null,
  analysisSteps = null,
  reasoning = "",
  codeSlice,
  reviews,
  loadingDetail = false,
  onHumanDecide,
  onConfirmFinding,
  onExcludeFinding,
  onRestrictedClose,
}: BlindReviewWorkbenchProps) {
  const [reason, setReason] = useState("");
  const supportAllowed = canPromoteToE2(evidenceLevel, validity);
  const canConfirm =
    disposition === "pending" && validity === "valid" && ["E2", "E3", "E4"].includes(evidenceLevel);
  const evidence = evidenceMeta(evidenceLevel);

  return (
    <section aria-label="对抗盲复核工作台" className="space-y-3">
      <header className="flex flex-wrap items-center gap-2">
        {evidenceLevel === "E4" ? (
          <Metal variant="button">
            <StatusBadge meta={evidence} size="md" />
          </Metal>
        ) : (
          <StatusBadge meta={evidence} size="md" />
        )}
        <StatusBadge meta={dispositionMeta(disposition)} size="md" />
        {validity !== "valid" && <StatusBadge meta={validityMeta(validity)} size="md" />}
        <span className="text-sm font-medium text-fg">{title}</span>
        <span className="font-mono text-[11px] text-fg-subtle">
          {filePath}:{startLine}-{endLine}
        </span>
      </header>

      <div className="grid gap-3 lg:grid-cols-2">
        <article className="prism-surface rounded-[12px] border border-line p-3">
          <div className="flex items-center gap-2.5">
            <BotFace role="hunter" working={loadingDetail} size={40} />
            <div className="min-w-0">
              <h3 className="text-[13px] font-semibold text-fg">狩猎者 Hunter</h3>
              <p className="text-[11px] text-fg-faint">主张漏洞成立，只给中性陈述，不给结论</p>
            </div>
          </div>
          <p className="mt-2.5 rounded-[9px] bg-pill/60 px-2.5 py-2 font-mono text-[11.5px] leading-5 text-fg">
            {hunterClaim}
          </p>
          {(businessContext !== "" || reachability !== "" || businessImpact !== "") && (
            <dl className="mt-2 space-y-1.5 rounded-[9px] bg-pill/40 px-2.5 py-2 text-[11.5px] leading-5">
              {businessContext !== "" && (
                <div>
                  <dt className="text-[10.5px] text-fg-faint">业务背景</dt>
                  <dd className="text-fg-subtle">{businessContext}</dd>
                </div>
              )}
              {reachability !== "" && (
                <div>
                  <dt className="text-[10.5px] text-fg-faint">真实可达性</dt>
                  <dd className="text-fg-subtle">{reachability}</dd>
                </div>
              )}
              {businessImpact !== "" && (
                <div>
                  <dt className="text-[10.5px] text-fg-faint">具体业务影响</dt>
                  <dd className="text-fg">{businessImpact}</dd>
                </div>
              )}
            </dl>
          )}
          {((trace ?? []).length > 0 || (analysisSteps ?? []).length > 0 || reasoning !== "") && (
            <div className="mt-2 space-y-1.5 rounded-[9px] bg-pill/40 px-2.5 py-2 text-[11.5px] leading-5">
              {(trace ?? []).length > 0 && (
                <p className="font-mono text-[11px] text-fg-subtle">路径：{(trace ?? []).join(" → ")}</p>
              )}
              {(analysisSteps ?? []).length > 0 && (
                <div>
                  <p className="text-[10.5px] text-fg-faint">漏洞分析过程</p>
                  <ol className="mt-0.5 list-decimal space-y-0.5 pl-4 text-fg-subtle">
                    {(analysisSteps ?? []).map((step, idx) => (
                      <li key={idx}>{step}</li>
                    ))}
                  </ol>
                </div>
              )}
              {reasoning !== "" && <p className="text-fg-subtle">推理：{reasoning}</p>}
            </div>
          )}
        </article>

        <article className="prism-surface rounded-[12px] border border-line p-3">
          <div className="flex items-center gap-2.5">
            <BotFace role="verifier" working={reviews.length === 0 && loadingDetail} size={40} />
            <div className="min-w-0">
              <h3 className="text-[13px] font-semibold text-fg">独立证伪者 Verifier</h3>
              <p className="text-[11px] text-fg-faint">隔离材料、只允许反证，默认怀疑 Hunter 的结论</p>
            </div>
          </div>
          <p className="mt-2.5 rounded-[9px] bg-pill/60 px-2.5 py-2 text-[11.5px] leading-5 text-fg-subtle">
            {reviews.length === 0
              ? loadingDetail
                ? "正在读取复核原件…"
                : "尚未产生复核轮次。"
              : `已完成 ${reviews.length} 轮对抗复核。`}
          </p>
        </article>
      </div>

      {codeSlice !== "" && (
        <div className="overflow-hidden rounded-[12px] border border-line">
          <div className="border-b border-line bg-pill/60 px-3 py-1.5 text-[11px] text-fg-faint">
            真实源码切片（{filePath}:{startLine}-{endLine}）
          </div>
          <pre className="prism-code-body max-h-56 overflow-auto px-3 py-2.5 font-mono text-[11.5px] leading-5 text-fg">
            {codeSlice}
          </pre>
        </div>
      )}

      {reviews.length > 0 && (
        <div className="space-y-2">
          <h3 className="text-[12px] font-medium text-fg-subtle">逐轮复核原件</h3>
          {reviews.map((round) => (
            <article key={round.round} className="rounded-[12px] border border-line bg-card/70 p-3 text-xs">
              <div className="flex flex-wrap items-center gap-2">
                <span className="num rounded-full bg-pill px-2 py-0.5 text-[11px] text-fg-subtle">
                  第 {round.round} 轮
                </span>
                <StatusBadge meta={verdictMeta(round.verdict)} />
                <span className="font-mono text-[11px] text-fg-subtle">{round.model_name}</span>
                {round.is_heterogeneous && (
                  <span className="rounded-full border border-accent-border bg-accent-soft px-2 py-0.5 text-[10.5px] text-accent">
                    异构模型
                  </span>
                )}
              </div>
              {(round.obligations ?? []).length > 0 && (
                <div className="mt-2 space-y-1 rounded-[9px] bg-pill/50 p-2">
                  <p className="text-[10.5px] font-medium text-fg-faint">证明义务核验（Go 裁决）</p>
                  <ul className="space-y-1">
                    {(round.obligations ?? []).map((ob) => {
                      const st = obligationStatusBadge(ob.status);
                      return (
                        <li key={ob.id} className="flex flex-wrap items-baseline gap-1.5 text-[11.5px]">
                          <span className={join("rounded-full border px-1.5 py-0.2 text-[10px]", st.className)}>
                            {st.label}
                          </span>
                          <span className="font-medium text-fg">{ob.label}</span>
                          {(ob.code_refs ?? []).length > 0 && (
                            <span className="font-mono text-[10.5px] text-fg-subtle">
                              [{(ob.code_refs ?? []).join(", ")}]
                            </span>
                          )}
                          {ob.note && <span className="text-fg-subtle">— {ob.note}</span>}
                        </li>
                      );
                    })}
                  </ul>
                </div>
              )}
              {round.reachability_check && (
                <p className="mt-1.5 text-[11.5px] text-fg-subtle">可达性复核：{round.reachability_check}</p>
              )}
              {round.business_impact_check && (
                <p className="mt-1 text-[11.5px] text-fg-subtle">业务影响复核：{round.business_impact_check}</p>
              )}
              {round.analysis_process && (
                <p className="mt-1 text-[11.5px] text-fg-subtle">复核分析过程：{round.analysis_process}</p>
              )}
              {(round.counter_evidence ?? []).length > 0 && (
                <p className="mt-2 text-[11.5px] text-warn">反证：{(round.counter_evidence ?? []).join("；")}</p>
              )}
              {(round.supporting_refs ?? []).length > 0 && (
                <p className="mt-1 text-[11.5px] text-ok">依据：{(round.supporting_refs ?? []).join("；")}</p>
              )}
              {(round.missing_info ?? []).length > 0 && (
                <p className="mt-1 text-[11.5px] text-fg-faint">缺失材料：{(round.missing_info ?? []).join("；")}</p>
              )}
            </article>
          ))}
        </div>
      )}

      {(onHumanDecide || onConfirmFinding || onExcludeFinding || onRestrictedClose) && (
        <div className="space-y-2 rounded-[12px] border border-line bg-card/70 p-3">
          {!supportAllowed && disposition === "pending" && (
            <p className="text-[11.5px] text-warn">
              当前为 {evidence.label}、{validityMeta(validity).label}，须先通过源码核验才能晋升 E2。
            </p>
          )}
          <div className="flex flex-wrap items-center gap-2">
            <input
              className={join(fieldClass, "h-8 min-w-0 flex-1 text-xs")}
              value={reason}
              onChange={(event) => setReason(event.target.value)}
              placeholder="人工裁决或处置理由…"
              aria-label="盲复核裁决理由"
            />
            {onHumanDecide && disposition === "pending" && (
              <>
                <Button variant="primary" size="small" disabled={!supportAllowed} onClick={() => onHumanDecide("support", reason.trim())}>
                  <ShieldCheck className="size-3.5" aria-hidden="true" />
                  裁决支持（升 E2）
                </Button>
                <Button variant="ghost" size="small" onClick={() => onHumanDecide("reject", reason.trim())}>
                  <ShieldX className="size-3.5" aria-hidden="true" />
                  裁决驳回
                </Button>
              </>
            )}
            {onConfirmFinding && canConfirm && (
              <Button variant="secondary" size="small" onClick={() => onConfirmFinding(reason.trim())}>
                <CheckCircle2 className="size-3.5" aria-hidden="true" />
                确认漏洞
              </Button>
            )}
            {onExcludeFinding && disposition === "pending" && (
              <Button variant="ghost" size="small" onClick={() => onExcludeFinding(reason.trim())}>
                <Ban className="size-3.5" aria-hidden="true" />
                排除
              </Button>
            )}
            {onRestrictedClose && disposition === "verifying" && (
              <Button variant="ghost" size="small" onClick={() => onRestrictedClose(reason.trim())}>
                受限关闭
              </Button>
            )}
          </div>
        </div>
      )}
    </section>
  );
}

export interface PatchProofPanelProps {
  occurrenceID: string;
  evidenceLevel: string;
  logs: readonly string[];
  busy?: boolean;
  onRun?: (input: PatchProofFormInput) => void;
}

/**
 * PatchProofPanel：容器补丁判据（Patch-as-Proof）四步实证面板。
 * 真实执行构建、基线回归、PoC 复现与补丁后回归，日志原样回显。
 */
export function PatchProofPanel({ occurrenceID, evidenceLevel, logs, busy = false, onRun }: PatchProofPanelProps) {
  const [image, setImage] = useState("python:3.12-slim");
  const [marker, setMarker] = useState("");
  const [pocCommand, setPocCommand] = useState("");
  const [baseline, setBaseline] = useState("");
  const [pocFileRel, setPocFileRel] = useState("");
  const [pocContent, setPocContent] = useState("");
  const [patchFilesJson, setPatchFilesJson] = useState("");

  return (
    <section aria-label="补丁判据" className="space-y-3">
      <header className="flex flex-wrap items-center gap-2">
        <StatusBadge meta={evidenceMeta(evidenceLevel)} size="md" />
        <span className="font-mono text-[11px] text-fg-subtle">实例 {occurrenceID.slice(-8)}</span>
        <span className="text-xs text-fg-faint">四步：构建 → 基线回归 → PoC 复现 → 补丁后回归</span>
      </header>

      <div className="grid gap-2.5 sm:grid-cols-2">
        <input className={fieldClass} value={image} onChange={(e) => setImage(e.target.value)} aria-label="容器镜像" placeholder="容器镜像（python:3.12-slim）" />
        <input className={fieldClass} value={marker} onChange={(e) => setMarker(e.target.value)} aria-label="预期复现标记" placeholder="预期复现标记（E3 必填）" />
        <input className={fieldClass} value={pocCommand} onChange={(e) => setPocCommand(e.target.value)} aria-label="PoC 执行命令" placeholder="PoC 执行命令（空格分隔）" />
        <input className={fieldClass} value={baseline} onChange={(e) => setBaseline(e.target.value)} aria-label="基线回归命令" placeholder="正常功能回归命令（E4 必填）" />
        <input className={join(fieldClass, "sm:col-span-2 font-mono text-xs")} value={pocFileRel} onChange={(e) => setPocFileRel(e.target.value)} aria-label="PoC 脚本相对路径" placeholder="PoC 脚本相对路径（写入隔离副本）" />
        <textarea className={join(monoAreaClass, "sm:col-span-2")} rows={4} value={pocContent} onChange={(e) => setPocContent(e.target.value)} aria-label="PoC 脚本正文" placeholder="无害本地 PoC 脚本正文…" />
        <textarea
          className={join(monoAreaClass, "sm:col-span-2")}
          rows={5}
          value={patchFilesJson}
          onChange={(e) => setPatchFilesJson(e.target.value)}
          aria-label="补丁文件 JSON"
          placeholder='可选（升 E4 与转修复单必填）：{"cmd_helper.py": "修复后完整文件内容"}'
        />
      </div>

      <div className="flex items-center gap-2">
        <Button
          variant="primary"
          size="small"
          disabled={busy || onRun === undefined}
          onClick={() =>
            onRun?.({
              image,
              expectedPoCMarker: marker,
              pocCommand,
              baselineTestCmd: baseline,
              pocFileRel,
              pocContent,
              patchFilesJson,
            })
          }
        >
          <FlaskConical className="size-3.5" aria-hidden="true" />
          {busy ? "判据执行中…" : "在容器中运行补丁判据"}
        </Button>
        <span className="text-[11px] text-fg-ghost">外部执行统一经 Go 入口校验授权，无可用容器时会被明确拒绝</span>
      </div>

      {logs.length > 0 && (
        <div className="overflow-hidden rounded-[12px] border border-line">
          <div className="border-b border-line bg-pill/60 px-3 py-1.5 text-[11px] text-fg-faint">四步判据真实日志</div>
          <pre className="prism-code-body max-h-64 overflow-auto px-3 py-2.5 font-mono text-[11px] leading-5 text-fg-subtle">
            {logs.join("\n")}
          </pre>
        </div>
      )}
    </section>
  );
}
