import { useCallback, useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { ChevronDown, ChevronUp, EyeOff, Plus, ShieldBan, X } from "lucide-react";

import { CodingService } from "../../bindings/yuanjian/internal/app";
import type { ContextFilterPreview, CoverageSignalSummary } from "../../bindings/yuanjian/internal/app";
import { describeError } from "../lib/errors";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, Chip, fieldClass } from "./ui";

/** ContextStatusBar：编码输入框上方的净化状态条，可展开查看降权符号与管理忽略路径。 */
export function ContextStatusBar({ mentionedPaths }: { mentionedPaths: readonly string[] }) {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const [preview, setPreview] = useState<ContextFilterPreview | null>(null);
  const [open, setOpen] = useState(false);
  const [newPath, setNewPath] = useState("");
  const [coveragePath, setCoveragePath] = useState("");
  const [coverageInfo, setCoverageInfo] = useState<CoverageSignalSummary | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const reqSeq = useRef(0);
  const mentionedKey = mentionedPaths.join("\0");

  const projectID = project?.ProjectID ?? null;
  const revisionID = revision?.RevisionID ?? null;

  const refresh = useCallback(async () => {
    if (projectID === null) {
      setPreview(null);
      return;
    }
    const seq = ++reqSeq.current;
    try {
      const mentions = mentionedKey === "" ? [] : mentionedKey.split("\0");
      const [next, cov] = await Promise.all([
        CodingService.PreviewContextFilter(projectID, "", mentions),
        CodingService.GetCoverageSignalSummary(projectID),
      ]);
      if (seq === reqSeq.current) {
        setPreview(next);
        setCoverageInfo(cov);
        setError(null);
      }
    } catch (err) {
      if (seq === reqSeq.current) {
        setError(describeError(err));
      }
    }
  }, [projectID, mentionedKey]);

  useEffect(() => {
    void refresh();
  }, [refresh, revisionID]);

  const closePanel = useCallback(() => {
    setOpen(false);
    requestAnimationFrame(() => triggerRef.current?.focus());
  }, []);

  useEffect(() => {
    if (!open) return;
    const onKey = (event: KeyboardEvent): void => {
      if (event.key === "Escape") {
        event.preventDefault();
        closePanel();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open, closePanel]);

  if (projectID === null) {
    return null;
  }

  const deprioritized = preview?.deprioritized_items ?? [];
  const ignoreRules = preview?.context_ignore_paths ?? [];
  const deniedRules = preview?.denied_paths ?? [];

  const updateIgnore = async (next: string[]): Promise<boolean> => {
    setSaving(true);
    setError(null);
    try {
      await CodingService.UpdateContextIgnorePaths(projectID, next);
      await refresh();
      return true;
    } catch (err) {
      setError(describeError(err));
      return false;
    } finally {
      setSaving(false);
    }
  };

  const onAddIgnore = async (event: FormEvent): Promise<void> => {
    event.preventDefault();
    const trimmed = newPath.trim();
    if (trimmed === "") return;
    const ok = await updateIgnore([...ignoreRules, trimmed]);
    if (ok) {
      setNewPath("");
    }
  };

  const onImportCoverage = async (event: FormEvent): Promise<void> => {
    event.preventDefault();
    const trimmed = coveragePath.trim();
    if (trimmed === "") return;
    setSaving(true);
    setError(null);
    try {
      const info = await CodingService.ImportCoverageSignals(projectID, trimmed);
      setCoverageInfo(info);
      setCoveragePath("");
      await refresh();
    } catch (err) {
      setError(describeError(err));
    } finally {
      setSaving(false);
    }
  };

  const onClearCoverage = async (): Promise<void> => {
    setSaving(true);
    setError(null);
    try {
      await CodingService.ClearCoverageSignals(projectID);
      setCoverageInfo(null);
      await refresh();
    } catch (err) {
      setError(describeError(err));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="relative">
      <button
        ref={triggerRef}
        type="button"
        aria-expanded={open}
        aria-controls="context-filter-panel"
        onClick={() => setOpen((current) => !current)}
        className="flex w-full items-center gap-2 rounded-[10px] border border-line bg-card/70 px-3 py-1.5 text-left text-[11.5px] text-fg-subtle transition-colors hover:border-line-strong hover:text-fg"
      >
        <EyeOff className="size-3.5 shrink-0 text-fg-ghost" aria-hidden="true" />
        <span className="truncate tabular-nums">
          已降权 {deprioritized.length} 个未引用/不可达符号 · 已排除 {ignoreRules.length} 个忽略路径 / {deniedRules.length} 个禁读目录
        </span>
        <span className="ml-auto shrink-0 text-fg-ghost">
          {open ? <ChevronUp className="size-3.5" aria-hidden="true" /> : <ChevronDown className="size-3.5" aria-hidden="true" />}
        </span>
      </button>

      {open && (
        <div
          id="context-filter-panel"
          role="dialog"
          aria-label="上下文净化与忽略路径"
          className="prism-popover absolute inset-x-0 bottom-full z-30 mb-2 max-h-80 space-y-3 overflow-y-auto rounded-[12px] border border-line-strong p-3.5 text-xs"
        >
          <div className="flex items-center justify-between gap-2">
            <span className="font-medium text-fg">上下文排序与排除明细</span>
            <Button variant="ghost" size="icon" aria-label="关闭明细" onClick={closePanel}>
              <X className="size-3.5" aria-hidden="true" />
            </Button>
          </div>

          {error !== null && <p role="alert" className="text-bad">{error}</p>}

          <section className="space-y-1.5">
            <h4 className="text-[11px] font-medium text-fg-subtle">
              忽略路径（context_ignore_paths，@ 点名可临时读取）
            </h4>
            <form onSubmit={(e) => void onAddIgnore(e)} className="flex items-center gap-1.5">
              <input
                type="text"
                value={newPath}
                onChange={(e) => setNewPath(e.target.value)}
                placeholder="例如 docs/archive 或 legacy/tmp.py"
                aria-label="新增忽略路径"
                className={fieldClass}
              />
              <Button variant="secondary" size="small" type="submit" disabled={saving || newPath.trim() === ""}>
                <Plus className="size-3.5" aria-hidden="true" />
                添加
              </Button>
            </form>
            {ignoreRules.length === 0 ? (
              <p className="text-[11px] text-fg-ghost">暂无手工忽略路径。</p>
            ) : (
              <div className="flex flex-wrap gap-1.5">
                {ignoreRules.map((rule) => (
                  <Chip key={rule} tone="neutral" className="h-5.5 gap-1">
                    <span>{rule}</span>
                    <button
                      type="button"
                      disabled={saving}
                      aria-label={`移除忽略路径 ${rule}`}
                      onClick={() => void updateIgnore(ignoreRules.filter((item) => item !== rule))}
                      className="text-fg-ghost hover:text-bad"
                    >
                      <X className="size-2.5" aria-hidden="true" />
                    </button>
                  </Chip>
                ))}
              </div>
            )}
          </section>

          <section className="space-y-1.5">
            <h4 className="text-[11px] font-medium text-fg-subtle">
              活跃度正向加权（可选导入 gocover / lcov / pytest-cov / JSON，零命中不判死）
            </h4>
            <form onSubmit={(e) => void onImportCoverage(e)} className="flex items-center gap-1.5">
              <input
                type="text"
                value={coveragePath}
                onChange={(e) => setCoveragePath(e.target.value)}
                placeholder="例如 coverage.out 或 coverage.json"
                aria-label="覆盖率文件路径"
                className={fieldClass}
              />
              <Button variant="secondary" size="small" type="submit" disabled={saving || coveragePath.trim() === ""}>
                导入
              </Button>
              {coverageInfo !== null && (
                <Button variant="ghost" size="small" disabled={saving} onClick={() => void onClearCoverage()}>
                  清除
                </Button>
              )}
            </form>
            {coverageInfo !== null && (
              <p className="text-[11px] text-fg-subtle">
                已加载 {coverageInfo.source}（{coverageInfo.file_count} 个文件 / {coverageInfo.symbol_count} 个符号正向加权）
              </p>
            )}
          </section>

          <section className="space-y-1">
            <h4 className="flex items-center gap-1 text-[11px] font-medium text-fg-subtle">
              <ShieldBan className="size-3 text-bad" aria-hidden="true" />
              安全禁读目录（denied_paths，始终强制拦截）
            </h4>
            <div className="flex flex-wrap gap-1.5">
              {deniedRules.map((rule) => (
                <Chip key={rule} tone="bad">{rule}</Chip>
              ))}
            </div>
          </section>

          <section className="space-y-1">
            <h4 className="text-[11px] font-medium text-fg-subtle">
              已降权符号（{deprioritized.length} 个 · 仅排序靠后，显式检索仍可命中）
            </h4>
            {deprioritized.length === 0 ? (
              <p className="text-[11px] text-fg-ghost">当前版本暂无未引用或不可达符号。</p>
            ) : (
              <ul className="max-h-28 space-y-1 overflow-y-auto font-mono text-[11px] text-fg-subtle">
                {deprioritized.slice(0, 40).map((item) => (
                  <li key={`${item.path}:${item.symbol_ref}`} className="flex items-center gap-2">
                    <span className="truncate">{item.symbol_ref}</span>
                    <Chip tone="warn" className="ml-auto h-4 text-[10px]">{item.reachability}</Chip>
                  </li>
                ))}
                {deprioritized.length > 40 && (
                  <li className="text-fg-ghost">… 其余 {deprioritized.length - 40} 个已省略</li>
                )}
              </ul>
            )}
          </section>
        </div>
      )}
    </div>
  );
}
