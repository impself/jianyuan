import { useCallback, useEffect, useState } from "react";
import { Download, GitCommitHorizontal, GitPullRequest, KeyRound, RefreshCw, ShieldAlert, UploadCloud, X } from "lucide-react";
import { toast } from "sonner";

import { CodingService } from "../../bindings/yuanjian/internal/app";
import type { GitGateStatus, GitWorkspaceStatus } from "../../bindings/yuanjian/internal/app";
import type { PRResult } from "../../bindings/yuanjian/internal/gitws";
import { describeError } from "../lib/errors";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, Chip, fieldClass } from "./ui";

/** GitDeliveryPanel：Stage/Unstage/Fetch/Pull/Commit/Push、三档门禁与内置 REST API 创建 PR 面板。 */
export function GitDeliveryPanel() {
  const project = useWorkspaceStore((store) => store.project);
  const [open, setOpen] = useState(false);
  const [status, setStatus] = useState<GitWorkspaceStatus | null>(null);
  const [gate, setGate] = useState<GitGateStatus | null>(null);
  const [confirmed, setConfirmed] = useState(false);
  const [actor, setActor] = useState("local-user");
  const [authorEmail, setAuthorEmail] = useState("");
  const [message, setMessage] = useState("");
  const [waiverReason, setWaiverReason] = useState("");
  const [prOpen, setPrOpen] = useState(false);
  const [prBase, setPrBase] = useState("main");
  const [prHead, setPrHead] = useState("");
  const [prTitle, setPrTitle] = useState("");
  const [prBody, setPrBody] = useState("");
  const [prDraft, setPrDraft] = useState(false);
  const [prToken, setPrToken] = useState("");
  const [prResult, setPrResult] = useState<PRResult | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const projectID = project?.ProjectID ?? null;
  const isGit = project?.IsGitRepo ?? false;

  const refresh = useCallback(async (action: "git_commit" | "git_push" | "git_pr", headOverride?: string, baseOverride?: string) => {
    if (projectID === null || !isGit) return;
    setGate(null);
    setConfirmed(false);
    setBusy(true);
    try {
      const ws = await CodingService.GitStatus(projectID);
      setStatus(ws);
      const effectiveHead = headOverride ?? (ws?.branch ?? "");
      if (ws?.branch && prHead === "") setPrHead(ws.branch);
      const next =
        action === "git_commit" && ws?.remote === ""
          ? await CodingService.InspectGitGate(projectID, action)
          : await CodingService.InspectGitGateTarget(
              projectID,
              action,
              ws?.remote || "origin",
              action === "git_commit" ? "" : effectiveHead,
              action === "git_pr" ? (baseOverride ?? prBase) : "",
            );
      setGate(next);
      setError(null);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  }, [projectID, isGit, prBase, prHead]);

  useEffect(() => {
    if (open) void refresh("git_commit");
  }, [open, projectID]);

  if (projectID === null || !isGit) {
    return null;
  }

  const allowed = gate?.decision?.allowed && (!gate.decision.requires_confirm || confirmed);
  const prChecked = gate?.action === "git_pr" && gate.branch === prHead.trim() && gate.base_branch === prBase.trim();

  const stageFile = async (rel: string): Promise<void> => {
    setBusy(true);
    try {
      await CodingService.StageGitFiles(projectID, [rel]);
      await refresh("git_commit");
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const unstageFile = async (rel: string): Promise<void> => {
    setBusy(true);
    try {
      await CodingService.UnstageGitFiles(projectID, [rel]);
      await refresh("git_commit");
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const doFetch = async (): Promise<void> => {
    setBusy(true);
    try {
      await CodingService.FetchGit(projectID, status?.remote || "origin");
      toast.success("Fetch 完成");
      await refresh("git_push");
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const doPull = async (): Promise<void> => {
    setBusy(true);
    try {
      await CodingService.PullGit(projectID, status?.remote || "origin", status?.branch || "");
      toast.success("Pull（--ff-only）完成");
      await refresh("git_commit");
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const doCommit = async (): Promise<void> => {
    if (!allowed || gate?.action !== "git_commit") return;
    setBusy(true);
    try {
      const oid = await CodingService.CommitGitLocked(
        projectID,
        actor.trim(),
        authorEmail.trim(),
        message.trim(),
        gate.branch,
        gate.diff_hash,
        confirmed,
      );
      toast.success(`已提交 ${oid.slice(0, 8)}`);
      setMessage("");
      await refresh("git_push");
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const doPush = async (): Promise<void> => {
    if (!allowed || gate?.action !== "git_push") return;
    setBusy(true);
    try {
      await CodingService.PushGitLocked(
        projectID,
        gate.remote || "origin",
        gate.branch,
        actor.trim(),
        gate.commit_oid ?? "",
        gate.diff_hash,
        confirmed,
      );
      toast.success(`已推送至 ${gate.remote}/${gate.branch}`);
      await refresh("git_push");
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const doWaive = async (): Promise<void> => {
    if (gate === null || waiverReason.trim() === "") return;
    setBusy(true);
    try {
      await CodingService.RecordGitWaiver(
        projectID,
        gate.action,
        gate.remote || "origin",
        gate.branch,
        gate.base_branch ?? "",
        gate.commit_oid ?? "",
        gate.diff_hash,
        actor.trim(),
        waiverReason.trim(),
      );
      setWaiverReason("");
      toast.success("已登记一次性具名豁免（仅对当前动作/分支/提交/Diff 生效一次）");
      await refresh(gate.action === "git_pr" ? "git_pr" : gate.action === "git_push" ? "git_push" : "git_commit", gate.branch, gate.base_branch);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const saveToken = async (): Promise<void> => {
    const host = status?.repo?.host ?? "";
    if (host === "" || prToken.trim() === "") return;
    setBusy(true);
    try {
      await CodingService.SaveGitPRToken(host, prToken.trim());
      setPrToken("");
      toast.success(`已通过 DPAPI 加密保存 ${host} 的 PR Token`);
      await refresh("git_pr", prHead, prBase);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const deleteToken = async (): Promise<void> => {
    const host = status?.repo?.host ?? "";
    if (host === "") return;
    setBusy(true);
    try {
      await CodingService.DeleteGitPRToken(host);
      toast.success(`已清除 ${host} 的 PR Token`);
      await refresh("git_pr", prHead, prBase);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const doCreatePR = async (): Promise<void> => {
    if (!allowed || !prChecked || prTitle.trim() === "") return;
    setBusy(true);
    try {
      const res = await CodingService.CreateGitPR({
        project_id: projectID,
        remote: status?.remote || "origin",
        head_branch: prHead.trim(),
        base_branch: prBase.trim(),
        title: prTitle.trim(),
        body: prBody,
        draft: prDraft,
        actor: actor.trim(),
        expected_commit_oid: gate.commit_oid ?? "",
        expected_diff_hash: gate.diff_hash,
        confirm_uncovered: confirmed,
      });
      setPrResult(res);
      toast.success(res ? `已创建 PR #${res.number}` : "PR 已创建");
      await refresh("git_pr", prHead, prBase);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const staged = status?.staged ?? [];
  const unstaged = status?.unstaged ?? [];

  return (
    <div>
      <Button variant="ghost" size="small" onClick={() => setOpen(true)}>
        <GitCommitHorizontal className="size-3.5" aria-hidden="true" />
        Git 门禁
      </Button>

      {open && (
        <div role="dialog" aria-label="Git 交付与三档轻量门禁" className="fixed inset-0 z-50 flex items-center justify-center bg-black/45 p-6">
          <div className="prism-popover max-h-[85vh] w-full max-w-xl space-y-3 overflow-y-auto rounded-[14px] border border-line-strong p-4 text-xs">
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-semibold text-fg">Git 交付与门禁</h3>
              <Button variant="ghost" size="icon" aria-label="关闭 Git 门禁面板" onClick={() => setOpen(false)}>
                <X className="size-4" aria-hidden="true" />
              </Button>
            </div>
            {error !== null && <p role="alert" className="text-bad">{error}</p>}

            <div className="flex flex-wrap items-center gap-1.5">
              <Chip tone="neutral">{status?.branch ?? "—"}</Chip>
              <Button variant="ghost" size="small" disabled={busy} onClick={() => void doFetch()}>
                <RefreshCw className="size-3" aria-hidden="true" />
                Fetch
              </Button>
              <Button variant="ghost" size="small" disabled={busy} onClick={() => void doPull()}>
                <Download className="size-3" aria-hidden="true" />
                Pull (--ff-only)
              </Button>
              <Button variant="ghost" size="small" disabled={busy} onClick={() => void refresh("git_commit")}>Commit 门禁</Button>
              <Button variant="ghost" size="small" disabled={busy} onClick={() => void refresh("git_push")}>Push 门禁</Button>
              <Button variant="secondary" size="small" disabled={busy} onClick={() => { setPrOpen((v) => !v); void refresh("git_pr", prHead || status?.branch || "", prBase); }}>
                <GitPullRequest className="size-3" aria-hidden="true" />
                创建 PR
              </Button>
            </div>

            {(staged.length > 0 || unstaged.length > 0) && (
              <div className="grid grid-cols-2 gap-2 rounded-[8px] border border-line bg-pill/40 p-2">
                <div className="space-y-1">
                  <div className="text-[11px] font-medium text-fg-subtle">未暂存 / 未跟踪 ({unstaged.length})</div>
                  <ul className="max-h-24 space-y-1 overflow-y-auto font-mono text-[10.5px]">
                    {unstaged.map((p) => (
                      <li key={p} className="flex items-center gap-1">
                        <span className="min-w-0 flex-1 truncate">{p}</span>
                        <Button variant="ghost" size="small" disabled={busy} onClick={() => void stageFile(p)}>Stage</Button>
                      </li>
                    ))}
                  </ul>
                </div>
                <div className="space-y-1">
                  <div className="text-[11px] font-medium text-fg-subtle">已暂存 ({staged.length})</div>
                  <ul className="max-h-24 space-y-1 overflow-y-auto font-mono text-[10.5px]">
                    {staged.map((p) => (
                      <li key={p} className="flex items-center gap-1">
                        <span className="min-w-0 flex-1 truncate">{p}</span>
                        <Button variant="ghost" size="small" disabled={busy} onClick={() => void unstageFile(p)}>Unstage</Button>
                      </li>
                    ))}
                  </ul>
                </div>
              </div>
            )}

            {gate !== null && gate.decision !== null && (() => {
              const blocking = gate.decision.blocking_occurrences ?? [];
              const uncovered = gate.decision.uncovered_high_risk_files ?? [];
              const warnings = gate.decision.warnings ?? [];
              return (
                <div className="space-y-1.5 rounded-[8px] border border-line bg-pill/50 p-2.5">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <Chip tone="accent">{gate.decision.preset}</Chip>
                    <Chip tone="neutral">{gate.action}</Chip>
                    <Chip tone={!gate.decision.allowed ? "bad" : allowed ? "ok" : "warn"}>
                      {!gate.decision.allowed ? "已拦截" : allowed ? "允许交付" : "等待风险确认"}
                    </Chip>
                    <span className="truncate font-mono text-[11px] text-fg-subtle">
                      {gate.branch}{gate.commit_oid ? `@${gate.commit_oid.slice(0, 7)}` : ""}{gate.base_branch ? ` → ${gate.base_branch}` : ""} · {gate.diff_hash.slice(0, 12)}
                    </span>
                  </div>
                  {blocking.length > 0 && (
                    <p className="flex items-center gap-1 text-[11px] text-warn">
                      <ShieldAlert className="size-3.5 shrink-0" aria-hidden="true" />
                      已确认未解决高危/严重漏洞：{blocking.join(", ")}
                    </p>
                  )}
                  {uncovered.length > 0 && (
                    <p className="text-[11px] text-warn">未覆盖高风险文件：{uncovered.join(", ")}</p>
                  )}
                  {warnings.map((w) => (
                    <p key={w} className="text-[11px] text-fg-subtle">{w}</p>
                  ))}
                </div>
              );
            })()}

            {gate?.decision?.requires_confirm && (
              <label className="flex items-center gap-2 text-warn">
                <input type="checkbox" checked={confirmed} onChange={(e) => setConfirmed(e.target.checked)} />
                我已了解以上风险和缺少的检查，确认继续本次操作
              </label>
            )}
            <div className="grid grid-cols-3 gap-2">
              <input className={fieldClass} value={actor} onChange={(e) => setActor(e.target.value)} placeholder="署名" aria-label="操作者署名" />
              <input className={fieldClass} value={authorEmail} onChange={(e) => setAuthorEmail(e.target.value)} placeholder="邮箱（可选）" aria-label="提交者邮箱" />
              <input className={fieldClass} value={message} onChange={(e) => setMessage(e.target.value)} placeholder="提交信息" aria-label="提交信息" />
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Button variant="secondary" size="small" disabled={busy || !allowed || gate?.action !== "git_commit" || message.trim() === ""} onClick={() => void doCommit()}>
                <GitCommitHorizontal className="size-3.5" aria-hidden="true" />
                确认 Commit
              </Button>
              <Button variant="primary" size="small" disabled={busy || !allowed || gate?.action !== "git_push"} onClick={() => void doPush()}>
                <UploadCloud className="size-3.5" aria-hidden="true" />
                确认 Push
              </Button>
            </div>

            {gate !== null && gate.decision !== null && !gate.decision.allowed && gate.decision.waiver_allowed && (
              <div className="flex items-center gap-1.5 border-t border-line pt-2.5">
                <input
                  className={fieldClass}
                  value={waiverReason}
                  onChange={(e) => setWaiverReason(e.target.value)}
                  placeholder="一次性具名豁免理由（仅对当前动作/提交/Diff 生效一次）"
                  aria-label="豁免理由"
                />
                <Button variant="warn" size="small" disabled={busy || waiverReason.trim() === ""} onClick={() => void doWaive()}>
                  豁免一次
                </Button>
              </div>
            )}

            {prOpen && (
              <section aria-label="创建 Pull Request" className="space-y-2 rounded-[10px] border border-accent-border bg-base p-3">
                <div className="flex items-center justify-between">
                  <span className="font-medium text-fg">
                    创建 Pull Request{status?.repo ? ` (${status.repo.provider}: ${status.repo.owner}/${status.repo.repo})` : ""}
                  </span>
                  <Chip tone={status?.token_configured ? "ok" : "warn"}>
                    {status?.token_configured ? "DPAPI Token 已配置" : "未配置 Token"}
                  </Chip>
                </div>
                {status?.repo && (
                  <div className="flex items-center gap-1.5">
                    <KeyRound className="size-3.5 shrink-0 text-fg-ghost" aria-hidden="true" />
                    <input
                      type="password"
                      className={fieldClass}
                      value={prToken}
                      onChange={(e) => setPrToken(e.target.value)}
                      placeholder={`输入 ${status.repo.host} 访问令牌（DPAPI 加密托管）`}
                      aria-label="PR 平台访问令牌"
                    />
                    <Button variant="secondary" size="small" disabled={busy || prToken.trim() === ""} onClick={() => void saveToken()}>
                      保存 Token
                    </Button>
                    {status.token_configured && (
                      <Button variant="ghost" size="small" disabled={busy} onClick={() => void deleteToken()}>
                        清除
                      </Button>
                    )}
                  </div>
                )}
                <div className="grid grid-cols-2 gap-2">
                  <input className={fieldClass} disabled={busy} value={prBase} onChange={(e) => { setPrBase(e.target.value); setGate(null); }} placeholder="Base 分支" aria-label="PR 目标分支" />
                  <input className={fieldClass} disabled={busy} value={prHead} onChange={(e) => { setPrHead(e.target.value); setGate(null); }} placeholder="Head 分支" aria-label="PR 源分支" />
                </div>
                <input className={fieldClass} value={prTitle} onChange={(e) => setPrTitle(e.target.value)} placeholder="PR 标题" aria-label="PR 标题" />
                <textarea
                  rows={3}
                  value={prBody}
                  onChange={(e) => setPrBody(e.target.value)}
                  placeholder="PR 描述"
                  aria-label="PR 描述"
                  className="w-full rounded border border-line bg-side p-2 text-[11px] text-fg"
                />
                <div className="flex items-center justify-between gap-2">
                  <label className="flex items-center gap-1.5 text-[11px] text-fg-subtle">
                    <input type="checkbox" checked={prDraft} onChange={(e) => setPrDraft(e.target.checked)} />
                    Draft PR
                  </label>
                  <div className="flex items-center gap-1.5">
                    <Button variant="ghost" size="small" disabled={busy} onClick={() => void refresh("git_pr", prHead, prBase)}>
                      检查 PR 门禁
                    </Button>
                    <Button variant="primary" size="small" disabled={busy || !allowed || !prChecked || !status?.token_configured || prTitle.trim() === ""} onClick={() => void doCreatePR()}>
                      确认创建 PR
                    </Button>
                  </div>
                </div>
                {prResult !== null && (
                  <p className="text-[11px] text-ok">
                    已创建 {prResult.provider} PR #{prResult.number}：{prResult.url}
                  </p>
                )}
              </section>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
