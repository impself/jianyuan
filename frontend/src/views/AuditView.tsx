import { useCallback, useEffect, useState } from "react";
import { ChevronDown, ChevronRight, Play, Search, ShieldAlert } from "lucide-react";
import { toast } from "sonner";

import { AuditService } from "../../bindings/yuanjian/internal/app";
import type { AuditPreview, AuditTaskSummary, CoverageSummary, FindingItemView, WorkItemView } from "../../bindings/yuanjian/internal/audit";
import { BlindReviewDrawer } from "../components/BlindReviewDrawer";
import { ChatPanel } from "../components/ChatPanel";
import { FindingsBoard } from "../components/FindingsBoard";
import { Button, Chip, fieldClass, join } from "../components/ui";
import { describeError } from "../lib/errors";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

const stages = [
  { key: "stage0", step: "0", name: "静态预处理", detail: "AST · 调用图 · 污点" },
  { key: "stage1", step: "1", name: "A/B/C 切片", detail: "透明打分 · 大文件再切" },
  { key: "stage2", step: "2", name: "并行狩猎", detail: "8 路独立 Hunter" },
  { key: "stage3", step: "3", name: "对抗盲复核", detail: "隔离材料 · 反证证伪" },
  { key: "stage4", step: "4", name: "PoC 与补丁", detail: "容器复现与双回归" },
  { key: "stage5", step: "5", name: "变体与报告", detail: "机制记忆 · 闭环收敛" },
];

type AuditScene = "audit_change" | "audit_business" | "audit_full" | "audit_recheck";

const sceneLabels: { value: AuditScene; label: string }[] = [
  { value: "audit_full", label: "全项目审计" },
  { value: "audit_change", label: "变更审计" },
  { value: "audit_business", label: "业务专项" },
  { value: "audit_recheck", label: "历史复查" },
];

function stageIndex(stage: string): number {
  const idx = stages.findIndex((item) => item.key === stage);
  return idx >= 0 ? idx : -1;
}

function tierTone(tier: string): "bad" | "warn" | "neutral" {
  if (tier === "A") return "bad";
  if (tier === "B") return "warn";
  return "neutral";
}

function parseLines(raw: string): string[] {
  return raw
    .split(/[\n,]+/)
    .map((s) => s.trim())
    .filter((s) => s !== "");
}

/** AuditView：Clearwing 六阶段安全审计工作台（阶段 0–1 零 LLM 预览/切片看板 + 下方独立审计会话）。 */
export function AuditView() {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const projectID = project?.ProjectID ?? null;
  const revisionID = revision?.RevisionID ?? null;

  const [panelOpen, setPanelOpen] = useState(false);
  const [scene, setScene] = useState<AuditScene>("audit_full");
  const [targetsRaw, setTargetsRaw] = useState("");
  const [bizDoc, setBizDoc] = useState("");
  const [skipTierC, setSkipTierC] = useState(false);
  const [preview, setPreview] = useState<AuditPreview | null>(null);
  const [tasks, setTasks] = useState<AuditTaskSummary[]>([]);
  const [activeTaskID, setActiveTaskID] = useState<string | null>(null);
  const [items, setItems] = useState<WorkItemView[]>([]);
  const [selectedItem, setSelectedItem] = useState<WorkItemView | null>(null);
  const [findings, setFindings] = useState<FindingItemView[]>([]);
  const [coverage, setCoverage] = useState<CoverageSummary | null>(null);
  const [selectedFinding, setSelectedFinding] = useState<FindingItemView | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    setPreview(null);
    setTasks([]);
    setActiveTaskID(null);
    setItems([]);
    setSelectedItem(null);
    setFindings([]);
    setCoverage(null);
    setSelectedFinding(null);
    setError(null);
  }, [projectID]);

  const loadTasks = useCallback(async () => {
    if (projectID === null) return;
    try {
      const rows = (await AuditService.ListAuditTasks(projectID)) ?? [];
      setTasks(rows);
      const first = rows[0];
      if (first && activeTaskID === null) {
        setActiveTaskID(first.task_id);
      }
    } catch (err) {
      setError(describeError(err));
    }
  }, [projectID, activeTaskID]);

  useEffect(() => {
    void loadTasks();
  }, [loadTasks]);

  useEffect(() => {
    if (activeTaskID === null) {
      setItems([]);
      return;
    }
    let cancelled = false;
    void AuditService.ListWorkItems(activeTaskID)
      .then((rows) => {
        if (!cancelled) {
          setItems(rows ?? []);
        }
      })
      .catch((err: unknown) => {
        if (!cancelled) setError(describeError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [activeTaskID]);

  const loadFindings = useCallback(async () => {
    if (projectID === null || revisionID === null) {
      setFindings([]);
      setCoverage(null);
      return;
    }
    try {
      const [rows, cov] = await Promise.all([
        AuditService.ListFindings(projectID, revisionID, ""),
        activeTaskID !== null ? AuditService.SummarizeCoverage(projectID, activeTaskID, revisionID) : Promise.resolve(null),
      ]);
      setFindings(rows ?? []);
      setCoverage(cov);
    } catch (err) {
      setError(describeError(err));
    }
  }, [projectID, revisionID, activeTaskID]);

  useEffect(() => {
    void loadFindings();
  }, [loadFindings]);

  const activeTask = tasks.find((t) => t.task_id === activeTaskID) ?? null;
  const currentIdx = activeTask !== null ? stageIndex(activeTask.current_stage) : preview !== null ? 1 : -1;

  const buildRequest = () => {
    if (projectID === null) return null;
    const list = parseLines(targetsRaw);
    return {
      project_id: projectID,
      revision_id: revisionID ?? "",
      scene,
      target_paths: scene === "audit_recheck" ? [] : list,
      finding_ids: scene === "audit_recheck" ? list : [],
      business_doc: bizDoc,
      enable_semgrep: false,
      skip_tier_c: skipTierC,
    };
  };

  const runPreview = async (): Promise<void> => {
    const req = buildRequest();
    if (req === null) return;
    setBusy(true);
    setError(null);
    try {
      const next = await AuditService.PreviewAudit(req);
      setPreview(next);
      setPanelOpen(true);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const startStage01 = async (): Promise<void> => {
    const req = buildRequest();
    if (req === null) return;
    setBusy(true);
    setError(null);
    try {
      const res = await AuditService.StartStage01(req);
      if (res) {
        setPreview(res.preview);
        setActiveTaskID(res.task_id);
        setItems(res.work_items ?? []);
        toast.success(`阶段 0–1 完成：共生成 ${res.work_items?.length ?? 0} 个工作项（零 LLM）`);
        await loadTasks();
      }
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex h-full flex-col">
      <section aria-label="审计流水线" className="shrink-0 border-b border-line bg-card/45 px-5 py-2.5 backdrop-blur-sm">
        <div className="mb-1.5 flex flex-wrap items-center gap-2">
          <h2 className="text-[11px] font-medium tracking-wide text-fg-subtle">Clearwing 六阶段流水线</h2>
          <Chip tone={currentIdx >= 0 ? "accent" : "neutral"}>
            {activeTask !== null ? `当前 ${activeTask.current_stage.toUpperCase()} · ${activeTask.state}` : "阶段 0–1 就绪（零 LLM）"}
          </Chip>
          <span className="flex-1" />
          {projectID !== null && (
            <Button variant="secondary" size="small" onClick={() => setPanelOpen((v) => !v)}>
              {panelOpen ? <ChevronDown className="size-3.5" aria-hidden="true" /> : <ChevronRight className="size-3.5" aria-hidden="true" />}
              审计规划与 A/B/C 看板
            </Button>
          )}
        </div>

        <ol className="grid grid-cols-2 gap-1.5 md:grid-cols-3 2xl:grid-cols-6">
          {stages.map((stage, idx) => {
            const done = idx < currentIdx;
            const active = idx === currentIdx;
            return (
              <li
                key={stage.step}
                className={join(
                  "flex min-w-0 items-center gap-2 rounded-[9px] border px-2.5 py-1.5",
                  active ? "border-accent-border bg-accent-soft/60" : done ? "border-ok/40 bg-ok/10" : "border-line bg-pill/70",
                )}
              >
                <span
                  className={join(
                    "num flex size-5 shrink-0 items-center justify-center rounded-full border text-[11px]",
                    active ? "border-accent text-accent" : done ? "border-ok text-ok" : "border-dashed border-line-strong text-fg-subtle",
                  )}
                >
                  {stage.step}
                </span>
                <span className="min-w-0">
                  <span className="block truncate text-xs font-medium text-fg">{stage.name}</span>
                  <span className="block truncate text-[10px] text-fg-ghost">{stage.detail}</span>
                </span>
              </li>
            );
          })}
        </ol>

        {panelOpen && projectID !== null && (
          <div className="mt-3 space-y-2.5 rounded-[10px] border border-line bg-base p-3 text-xs">
            {error !== null && <p role="alert" className="text-bad">{error}</p>}
            <div className="flex flex-wrap items-center gap-1.5">
              {sceneLabels.map((item) => (
                <Button
                  key={item.value}
                  variant={scene === item.value ? "primary" : "ghost"}
                  size="small"
                  onClick={() => setScene(item.value)}
                >
                  {item.label}
                </Button>
              ))}
              <label className="ml-2 flex items-center gap-1 text-[11px] text-fg-subtle">
                <input type="checkbox" checked={skipTierC} onChange={(e) => setSkipTierC(e.target.checked)} />
                跳过 C 档
              </label>
              <span className="flex-1" />
              <Button variant="secondary" size="small" disabled={busy} onClick={() => void runPreview()}>
                <Search className="size-3.5" aria-hidden="true" />
                预览（零 LLM）
              </Button>
              <Button variant="primary" size="small" disabled={busy} onClick={() => void startStage01()}>
                <Play className="size-3.5" aria-hidden="true" />
                生成 A/B/C 切片
              </Button>
            </div>

            <div className="grid gap-2 md:grid-cols-2">
              <input
                className={fieldClass}
                value={targetsRaw}
                onChange={(e) => setTargetsRaw(e.target.value)}
                aria-label="目标路径或问题编号"
                placeholder={scene === "audit_recheck" ? "输入历史 finding_id（逗号或换行分隔）" : "可选：限定路径或目录（逗号分隔，留空扫授权全量）"}
              />
              <input
                className={fieldClass}
                value={bizDoc}
                onChange={(e) => setBizDoc(e.target.value)}
                aria-label="业务规则摘要"
                placeholder="可选：L3 业务规则/敏感目录（例如 internal/payment/）"
              />
            </div>

            {preview !== null && (
              <div className="flex flex-wrap items-center gap-2 text-[11px] text-fg-subtle">
                <Chip tone="neutral">文件 {preview.file_count}</Chip>
                <Chip tone="neutral">入口 {preview.total_entrypoints}</Chip>
                <Chip tone={preview.total_unsanitized > 0 ? "bad" : "ok"}>未净化污点 {preview.total_unsanitized}</Chip>
                <Chip tone="warn">Sink {preview.total_sinks}</Chip>
                <Chip tone="bad">A 档 {preview.tier_a_count}</Chip>
                <Chip tone="warn">B 档 {preview.tier_b_count}</Chip>
                <Chip tone="neutral">C 档 {preview.tier_c_count}</Chip>
                {preview.semgrep_skipped_reason && <span className="text-fg-ghost">Semgrep：{preview.semgrep_skipped_reason}</span>}
              </div>
            )}

            {items.length > 0 && (
              <div className="max-h-44 overflow-y-auto rounded-[8px] border border-line">
                <table className="w-full text-left text-[11px]">
                  <thead className="bg-pill/60 text-fg-subtle">
                    <tr>
                      <th className="px-2 py-1">档位</th>
                      <th className="px-2 py-1">文件 / 入口</th>
                      <th className="px-2 py-1">风险分</th>
                      <th className="px-2 py-1">状态</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-line">
                    {items.map((item) => (
                      <tr
                        key={item.item_id}
                        className="cursor-pointer hover:bg-pill/50"
                        onClick={() => setSelectedItem((prev) => (prev?.item_id === item.item_id ? null : item))}
                      >
                        <td className="px-2 py-1"><Chip tone={tierTone(item.tier)}>{item.tier}</Chip></td>
                        <td className="px-2 py-1 font-mono text-fg">
                          {item.file_path}
                          {item.entry_symbol ? ` :: ${item.entry_symbol}` : ""}
                        </td>
                        <td className="px-2 py-1 tabular-nums">{item.risk_score.toFixed(2)}</td>
                        <td className="px-2 py-1 text-fg-subtle">{item.skip_reason || item.state}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}

            {selectedItem?.brief && (
              <div className="space-y-1 rounded-[8px] border border-accent-border bg-pill/40 p-2.5 text-[11px]">
                <div className="flex items-center gap-1.5 font-medium text-fg">
                  <ShieldAlert className="size-3.5 text-accent" aria-hidden="true" />
                  <span>{selectedItem.file_path} 风险明细（总分 {selectedItem.brief.risk.total.toFixed(2)}）</span>
                </div>
                <p className="text-fg-subtle">
                  可达性 {selectedItem.brief.risk.reachability_score}（dist={selectedItem.brief.risk.min_entry_distance}）·
                  未净化污点 {selectedItem.brief.risk.taint_score}（{selectedItem.brief.risk.unsanitized_taints} 条）·
                  Sink {selectedItem.brief.risk.sink_score}（{selectedItem.brief.risk.dangerous_sinks} 个）·
                  Semgrep {selectedItem.brief.risk.semgrep_score}·
                  业务权重 {selectedItem.brief.risk.business_score}
                </p>
              </div>
            )}

            <FindingsBoard
              findings={findings}
              dimensions={coverage?.dimensions ?? []}
              resolvedCount={coverage?.resolved ?? 0}
              restrictedClosedCount={coverage?.restricted_closed ?? 0}
              onSelectFinding={(row) => {
                const match = findings.find((f) => f.occurrence_id === row.occurrence_id) ?? null;
                setSelectedFinding((prev) => (prev?.occurrence_id === row.occurrence_id ? null : match));
              }}
              onCreateRepair={(occID) => {
                void AuditService.CreateRepairTicket(projectID, occID, "", "local-operator")
                  .then((ticket) => {
                    toast.success(`已生成修复单 ${ticket?.task_id.slice(-6) ?? ""} 并交接 Coding Worktree`);
                    useWorkspaceStore.getState().setNav("coding");
                    useLayoutStore.setState((cur) => ({ workOpen: true, inspectorTab: "diff", diffVersion: cur.diffVersion + 1 }));
                    return loadFindings();
                  })
                  .catch((err: unknown) => setError(describeError(err)));
              }}
            />

            {selectedFinding !== null && (
              <BlindReviewDrawer
                title={selectedFinding.title}
                filePath={selectedFinding.file_path}
                startLine={selectedFinding.start_line}
                endLine={selectedFinding.end_line}
                evidenceLevel={selectedFinding.evidence_level}
                disposition={selectedFinding.disposition}
                hunterClaim={`${selectedFinding.vuln_class} (${selectedFinding.file_path}:${selectedFinding.start_line}-${selectedFinding.end_line})`}
                codeSlice={`位置：${selectedFinding.file_path}:${selectedFinding.start_line}-${selectedFinding.end_line}\n证据等级：${selectedFinding.evidence_level} · 变化：${selectedFinding.change_kind} · 有效性：${selectedFinding.validity}`}
                reviews={[]}
                onHumanDecide={(decision, reason) => {
                  void AuditService.RecordHumanBlindDecision(projectID, selectedFinding.occurrence_id, "local-operator", decision, reason)
                    .then(() => {
                      toast.success(decision === "support" ? "人工裁决支持，已晋升 E2" : "已记录驳回裁决");
                      return loadFindings();
                    })
                    .catch((err: unknown) => setError(describeError(err)));
                }}
              />
            )}
          </div>
        )}
      </section>
      <div className="min-h-0 flex-1">
        <ChatPanel mode="audit" />
      </div>
    </div>
  );
}
