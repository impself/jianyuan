import { useCallback, useEffect, useState } from "react";
import { Download, Eye, FileText, Lock, ShieldCheck } from "lucide-react";
import { toast } from "sonner";

import { ReportService } from "../../bindings/yuanjian/internal/app";
import { ShellService } from "../../bindings/yuanjian/cmd/yuanjian";
import type { AuditTaskSummary } from "../../bindings/yuanjian/internal/audit";
import type {
  PublishedReport,
  RedactionPolicy,
  RedactionPreview,
  ReportSummary,
} from "../../bindings/yuanjian/internal/reports";
import { describeError } from "../lib/errors";
import { Button, fieldClass, join } from "./ui";

type ExportFormat = "markdown" | "html" | "json" | "sarif";
type Audience = "dev" | "exec";

const exportFormats: readonly { key: ExportFormat; label: string; ext: string }[] = [
  { key: "markdown", label: "Markdown", ext: "md" },
  { key: "html", label: "HTML", ext: "html" },
  { key: "json", label: "JSON", ext: "json" },
  { key: "sarif", label: "SARIF 2.1.0", ext: "sarif" },
];

export interface ReportExportModalProps {
  projectID: string | null;
  tasks: AuditTaskSummary[];
  activeTaskID: string | null;
}

function parseLines(raw: string): string[] {
  return raw
    .split(/[\n,]+/)
    .map((item) => item.trim())
    .filter((item) => item !== "");
}

function formatTime(ms: number): string {
  if (!ms) return "—";
  return new Date(ms).toLocaleString("zh-CN", { hour12: false });
}

/** ReportExportPanel 展示不可变冻结报告列表、三区统计、脱敏预览与 MD/HTML/JSON/SARIF 同源导出。 */
export function ReportExportModal({ projectID, tasks, activeTaskID }: ReportExportModalProps) {
  const [reports, setReports] = useState<ReportSummary[]>([]);
  const [selectedTaskID, setSelectedTaskID] = useState<string>(activeTaskID ?? "");
  const [selectedReportID, setSelectedReportID] = useState<string | null>(null);
  const [detail, setDetail] = useState<PublishedReport | null>(null);
  const [audience, setAudience] = useState<Audience>("dev");
  const [maskLocalPaths, setMaskLocalPaths] = useState(true);
  const [maskCodeSnippets, setMaskCodeSnippets] = useState(false);
  const [maskSensitiveIDs, setMaskSensitiveIDs] = useState(true);
  const [restrictedPrefixes, setRestrictedPrefixes] = useState("");
  const [extraPatterns, setExtraPatterns] = useState("");
  const [preview, setPreview] = useState<RedactionPreview | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (activeTaskID) {
      setSelectedTaskID(activeTaskID);
    } else if (tasks.length > 0 && selectedTaskID === "") {
      setSelectedTaskID(tasks[0]?.task_id ?? "");
    }
  }, [activeTaskID, tasks, selectedTaskID]);

  const buildPolicy = useCallback(
    (): RedactionPolicy => ({
      mask_local_paths: maskLocalPaths,
      mask_code_snippets: maskCodeSnippets,
      mask_sensitive_ids: maskSensitiveIDs,
      restricted_path_prefixes: parseLines(restrictedPrefixes),
      extra_patterns: parseLines(extraPatterns),
    }),
    [maskLocalPaths, maskCodeSnippets, maskSensitiveIDs, restrictedPrefixes, extraPatterns],
  );

  const loadReports = useCallback(async () => {
    if (projectID === null) {
      setReports([]);
      setSelectedReportID(null);
      setDetail(null);
      return;
    }
    try {
      const rows = (await ReportService.ListReports(projectID)) ?? [];
      setReports(rows);
      setSelectedReportID((cur) => {
        if (cur !== null && rows.some((r) => r.report_id === cur)) return cur;
        return rows[0]?.report_id ?? null;
      });
    } catch (err) {
      setError(describeError(err));
    }
  }, [projectID]);

  useEffect(() => {
    void loadReports();
  }, [loadReports]);

  useEffect(() => {
    if (projectID === null || selectedReportID === null) {
      setDetail(null);
      setPreview(null);
      return;
    }
    let cancelled = false;
    void ReportService.GetReport(projectID, selectedReportID)
      .then((rep) => {
        if (!cancelled) setDetail(rep);
      })
      .catch((err: unknown) => {
        if (!cancelled) setError(describeError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [projectID, selectedReportID]);

  const handlePublish = async (): Promise<void> => {
    if (selectedTaskID === "") {
      setError("请先选择一个正式审计任务再发布冻结报告");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const created = await ReportService.PublishReport(selectedTaskID, "local-operator");
      if (created) {
        toast.success(`已发布冻结报告 v${created.version}（正式 ${created.formal_count} 条 / 未决 ${created.pending_count} 条）`);
        setSelectedReportID(created.report_id);
        setDetail(created);
        await loadReports();
      }
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const handlePreview = async (): Promise<void> => {
    if (projectID === null || selectedReportID === null) return;
    setBusy(true);
    setError(null);
    try {
      setPreview(await ReportService.PreviewRedaction(projectID, selectedReportID, buildPolicy()));
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const handleExport = async (fmt: ExportFormat, ext: string): Promise<void> => {
    if (projectID === null || detail === null) return;
    setBusy(true);
    setError(null);
    try {
      const defaultName = `yuanjian-report-v${detail.version}-${audience}.${ext}`;
      const target = await ShellService.ChooseSaveFile(defaultName, fmt);
      if (!target) {
        return;
      }
      const rec = await ReportService.ExportReport({
        project_id: projectID,
        report_id: detail.report_id,
        format: fmt,
        audience,
        out_path: target,
        redaction: buildPolicy(),
      });
      if (rec?.status === "succeeded") {
        toast.success(`已导出 ${fmt.toUpperCase()}：${rec.path}`);
      } else {
        setError(`导出失败：${rec?.error ?? "未知错误"}`);
      }
      await loadReports();
      const updated = await ReportService.GetReport(projectID, detail.report_id);
      setDetail(updated);
    } catch (err) {
      setError(describeError(err));
      await loadReports();
    } finally {
      setBusy(false);
    }
  };

  if (projectID === null) {
    return (
      <p className="rounded-[12px] border border-line bg-pill/40 px-4 py-10 text-center text-xs text-fg-ghost">
        请先打开一个项目，再发布或导出冻结报告。
      </p>
    );
  }

  return (
    <div className="space-y-3">
      {error !== null && (
        <div role="alert" className="flex flex-wrap items-center gap-2 rounded-[10px] border border-bad/35 bg-bad-soft px-3 py-2 text-xs text-bad">
          <span className="min-w-0 flex-1 break-words">{error}</span>
          <Button variant="ghost" size="small" onClick={() => setError(null)}>
            关闭
          </Button>
        </div>
      )}

      <div className="prism-surface flex flex-wrap items-center gap-2 rounded-[14px] border border-hairline p-3">
        <FileText className="size-4 shrink-0 text-accent" aria-hidden="true" />
        <select
          className={join(fieldClass, "min-w-[260px] flex-1")}
          aria-label="选择审计任务"
          value={selectedTaskID}
          onChange={(event) => setSelectedTaskID(event.target.value)}
        >
          <option value="">选择要冻结发布的审计任务…</option>
          {tasks.map((t) => (
            <option key={t.task_id} value={t.task_id}>
              {t.task_id.slice(-8)} · {t.state} · {t.current_stage}（{t.done_items}/{t.total_items}）
            </option>
          ))}
        </select>
        <Button variant="primary" size="small" disabled={busy || selectedTaskID === ""} onClick={() => void handlePublish()}>
          <Lock className="size-3.5" aria-hidden="true" />
          发布冻结报告
        </Button>
      </div>

      {reports.length === 0 ? (
        <p className="rounded-[12px] border border-line bg-pill/40 px-4 py-10 text-center text-xs text-fg-ghost">
          当前项目尚未发布冻结报告。点击上方「发布冻结报告」将当前审计结果固化为不可变快照（零模型调用）。
        </p>
      ) : (
        <div className="grid gap-3 lg:grid-cols-[260px_1fr]">
          <aside className="space-y-1.5 rounded-[12px] border border-line bg-card/70 p-2">
            <p className="px-2 py-1 text-[11px] font-medium text-fg-faint">已发布版本（{reports.length}）</p>
            {reports.map((r) => (
              <button
                key={r.report_id}
                type="button"
                onClick={() => {
                  setSelectedReportID(r.report_id);
                  setPreview(null);
                }}
                className={join(
                  "w-full rounded-[9px] border px-2.5 py-2 text-left text-xs transition-colors",
                  selectedReportID === r.report_id
                    ? "border-accent-border bg-accent-soft/50 text-fg"
                    : "border-transparent hover:bg-hover text-fg-subtle",
                )}
              >
                <div className="flex items-center justify-between font-medium">
                  <span>报告 v{r.version}</span>
                  <span className="num text-[10.5px] text-fg-faint">{r.revision_label}</span>
                </div>
                <div className="mt-1 flex flex-wrap gap-2 text-[10.5px] text-fg-faint">
                  <span>正式 {r.formal_count}</span>
                  <span>未决 {r.pending_count}</span>
                  <span>排除 {r.excluded_count}</span>
                </div>
                <div className="mt-0.5 text-[10px] text-fg-ghost">{formatTime(r.published_at)}</div>
              </button>
            ))}
          </aside>

          {detail !== null && (
            <div className="space-y-3 rounded-[12px] border border-line bg-card/70 p-3.5 text-xs">
              <div className="flex flex-wrap items-center gap-2 border-b border-line pb-2.5">
                <ShieldCheck className="size-4 text-ok" aria-hidden="true" />
                <span className="font-semibold text-fg">
                  报告 v{detail.version} · {detail.revision_label}
                </span>
                <span className="text-[11px] text-fg-faint">发布于 {formatTime(detail.published_at)}</span>
                <span className="flex-1" />
                <span className="rounded-full border border-line bg-pill px-2 py-0.5 text-[10.5px] text-fg-subtle">
                  快照只读 · 后续改状态不污染本版
                </span>
              </div>

              {detail.zero_formal_note && (
                <div className="rounded-[10px] border border-warn/40 bg-warn/10 px-3 py-2 font-medium text-warn">
                  {detail.zero_formal_note}
                </div>
              )}

              <div className="grid gap-2 sm:grid-cols-3">
                <div className="rounded-[10px] border border-line bg-pill/50 p-2.5">
                  <div className="text-[10.5px] text-fg-faint">正式问题区</div>
                  <div className="num mt-0.5 text-lg font-semibold text-fg">{detail.formal_count}</div>
                </div>
                <div className="rounded-[10px] border border-line bg-pill/50 p-2.5">
                  <div className="text-[10.5px] text-fg-faint">待核查/未决（不计入正式）</div>
                  <div className="num mt-0.5 text-lg font-semibold text-warn">{detail.pending_count}</div>
                </div>
                <div className="rounded-[10px] border border-line bg-pill/50 p-2.5">
                  <div className="text-[10.5px] text-fg-faint">已排除（仅留工作台）</div>
                  <div className="num mt-0.5 text-lg font-semibold text-fg-subtle">{detail.excluded_count}</div>
                </div>
              </div>

              <div className="space-y-2 rounded-[10px] border border-line bg-pill/35 p-3">
                <div className="flex flex-wrap items-center gap-3">
                  <span className="font-medium text-fg">导出视图与脱敏策略</span>
                  <select
                    className={join(fieldClass, "w-auto")}
                    aria-label="报告视图受众"
                    value={audience}
                    onChange={(event) => setAudience(event.target.value === "exec" ? "exec" : "dev")}
                  >
                    <option value="dev">开发人员视图（含位置/链路/代码）</option>
                    <option value="exec">管理人员视图（风险摘要/KPI）</option>
                  </select>
                </div>
                <div className="flex flex-wrap gap-x-4 gap-y-1.5 text-[11px] text-fg-subtle">
                  <label className="flex items-center gap-1.5">
                    <input type="checkbox" checked={maskLocalPaths} onChange={(e) => setMaskLocalPaths(e.target.checked)} />
                    屏蔽本机绝对路径
                  </label>
                  <label className="flex items-center gap-1.5">
                    <input type="checkbox" checked={maskCodeSnippets} onChange={(e) => setMaskCodeSnippets(e.target.checked)} />
                    屏蔽源码片段
                  </label>
                  <label className="flex items-center gap-1.5">
                    <input type="checkbox" checked={maskSensitiveIDs} onChange={(e) => setMaskSensitiveIDs(e.target.checked)} />
                    屏蔽密钥/邮箱/本地身份
                  </label>
                </div>
                <div className="grid gap-2 md:grid-cols-2">
                  <input
                    className={fieldClass}
                    value={restrictedPrefixes}
                    onChange={(e) => setRestrictedPrefixes(e.target.value)}
                    placeholder="可选：受限源码目录前缀（逗号分隔）"
                  />
                  <input
                    className={fieldClass}
                    value={extraPatterns}
                    onChange={(e) => setExtraPatterns(e.target.value)}
                    placeholder="可选：自定义脱敏词（逗号分隔）"
                  />
                </div>
                <div className="flex flex-wrap items-center gap-2 pt-1">
                  <Button variant="secondary" size="small" disabled={busy} onClick={() => void handlePreview()}>
                    <Eye className="size-3.5" aria-hidden="true" />
                    预览脱敏结果
                  </Button>
                  <span className="flex-1" />
                  {exportFormats.map((fmt) => (
                    <Button
                      key={fmt.key}
                      variant={fmt.key === "markdown" ? "primary" : "secondary"}
                      size="small"
                      disabled={busy}
                      onClick={() => void handleExport(fmt.key, fmt.ext)}
                    >
                      <Download className="size-3.5" aria-hidden="true" />
                      导出 {fmt.label}
                    </Button>
                  ))}
                </div>
                {preview !== null && (
                  <pre className="mt-2 max-h-40 overflow-auto rounded-[8px] border border-line bg-card p-2 font-mono text-[11px] whitespace-pre-wrap text-fg-subtle">
                    {preview.preview_text}
                  </pre>
                )}
              </div>

              {(detail.exports ?? []).length > 0 && (
                <div className="space-y-1.5">
                  <p className="text-[11px] font-medium text-fg-faint">历史导出记录（零模型调用）</p>
                  <div className="max-h-44 overflow-auto rounded-[10px] border border-line">
                    <table className="w-full text-left text-[11px]">
                      <thead className="border-b border-line bg-pill/60 text-fg-subtle">
                        <tr>
                          <th className="px-2.5 py-1.5">格式</th>
                          <th className="px-2.5 py-1.5">视图</th>
                          <th className="px-2.5 py-1.5">脱敏</th>
                          <th className="px-2.5 py-1.5">状态</th>
                          <th className="px-2.5 py-1.5">路径 / 原因</th>
                        </tr>
                      </thead>
                      <tbody className="divide-y divide-line">
                        {(detail.exports ?? []).map((exp, idx) => (
                          <tr key={`${exp.at}-${idx}`}>
                            <td className="px-2.5 py-1.5 uppercase">{exp.format}</td>
                            <td className="px-2.5 py-1.5">{exp.audience === "exec" ? "管理" : "开发"}</td>
                            <td className="px-2.5 py-1.5">{exp.redacted ? "是" : "否"}</td>
                            <td className={join("px-2.5 py-1.5", exp.status === "succeeded" ? "text-ok" : "text-bad")}>
                              {exp.status === "succeeded" ? "成功" : "失败"}
                            </td>
                            <td className="px-2.5 py-1.5 font-mono break-all text-fg-subtle">
                              {exp.status === "succeeded" ? exp.path : exp.error || exp.path}
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                </div>
              )}
            </div>
          )}
        </div>
      )}
    </div>
  );
}
