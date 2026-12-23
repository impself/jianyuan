import { useCallback, useEffect, useRef, useState } from "react";
import {
  FileText,
  FlaskConical,
  GitBranch,
  Lock,
  MessageSquare,
  Pause,
  Play,
  RotateCw,
  Search,
  ShieldAlert,
  Square,
  Zap,
} from "lucide-react";
import { toast } from "sonner";

import { AuditService } from "../../bindings/yuanjian/internal/app";
import type {
  AuditPreview,
  AuditTaskSummary,
  BlindReviewDetail,
  CoverageSummary,
  FindingItemView,
  PatchProofSpec,
  WorkItemView,
} from "../../bindings/yuanjian/internal/audit";
import { BlindReviewWorkbench, PatchProofPanel } from "../components/BlindReviewDrawer";
import type { PatchProofFormInput } from "../components/BlindReviewDrawer";
import { ChatPanel } from "../components/ChatPanel";
import { FindingDrawer } from "../components/FindingDrawer";
import { FindingsBoard } from "../components/FindingsBoard";
import { BentoGrid, BentoItem } from "../fx/Bento";
import { DecryptedText } from "../fx/DecryptedText";
import { GridScanBackdrop } from "../fx/GridScanBackdrop";
import { Metal } from "../fx/Metal";
import { SlidingNumber } from "../fx/SlidingNumber";
import { StatusBadge } from "../fx/StatusBadge";
import { Tabs } from "../fx/Tabs";
import type { TabItem } from "../fx/Tabs";
import { Button, fieldClass, join } from "../components/ui";
import { describeError } from "../lib/errors";
import { sceneMeta, semgrepSkipLabel, taskStateMeta, tierMeta, workItemStateMeta } from "../lib/status";
import { useLayoutStore } from "../stores/useLayoutStore";
import { isModelUsable, useWorkspaceStore } from "../stores/useWorkspaceStore";

const stages = [
  { key: "stage0", step: "0", name: "静态预处理", detail: "AST · 调用图 · 污点" },
  { key: "stage1", step: "1", name: "A/B/C 切片", detail: "透明打分 · 大文件再切" },
  { key: "stage2", step: "2", name: "并行狩猎", detail: "8 路独立 Hunter" },
  { key: "stage3", step: "3", name: "对抗盲复核", detail: "隔离材料 · 反证证伪" },
  { key: "stage4", step: "4", name: "PoC 与补丁", detail: "容器复现与双回归" },
  { key: "stage5", step: "5", name: "变体与报告", detail: "机制记忆 · 闭环收敛" },
] as const;

type AuditScene = "audit_change" | "audit_business" | "audit_full" | "audit_recheck";
type AuditTab = "pipeline" | "findings" | "review" | "proof" | "report";

const scenes: readonly AuditScene[] = ["audit_full", "audit_change", "audit_business", "audit_recheck"];

const tabItems: readonly TabItem<AuditTab>[] = [
  { key: "pipeline", label: "流水线与切片", icon: GitBranch },
  { key: "findings", label: "问题总览", icon: ShieldAlert },
  { key: "review", label: "盲复核工作台", icon: FlaskConical },
  { key: "proof", label: "补丁判据", icon: Zap },
  { key: "report", label: "冻结报告", icon: FileText },
];

function stageIndex(stage: string): number {
  const normalized = stage === "stage2_done" ? "stage2" : stage;
  const idx = stages.findIndex((item) => item.key === normalized);
  return idx >= 0 ? idx : -1;
}

function parseLines(raw: string): string[] {
  return raw
    .split(/[\n,]+/)
    .map((item) => item.trim())
    .filter((item) => item !== "");
}

function splitCommand(raw: string): string[] {
  return raw
    .split(/\s+/)
    .map((item) => item.trim())
    .filter((item) => item !== "");
}

function isNoRevisionError(err: unknown): boolean {
  const msg = describeError(err).toLowerCase();
  return msg.includes("no locked revision") || msg.includes("record not found");
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function readStringRecord(value: unknown, label: string): { files: Record<string, string> | null; error: string | null } {
  if (!isRecord(value)) {
    return { files: null, error: `${label} 必须为 {"相对路径": "修复后全文"} 对象` };
  }
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(value)) {
    if (typeof v !== "string" || k.trim() === "") {
      return { files: null, error: `${label} 条目 ${k} 必须是有效的字符串内容` };
    }
    out[k.trim()] = v;
  }
  return { files: Object.keys(out).length > 0 ? out : null, error: null };
}

function readOptionalStringArray(value: unknown, label: string): { list: string[] | null; error: string | null } {
  if (value === undefined || value === null) return { list: null, error: null };
  if (!Array.isArray(value)) return { list: null, error: `${label} 必须为字符串数组` };
  const out: string[] = [];
  for (const item of value) {
    if (typeof item !== "string" || item.trim() === "") {
      return { list: null, error: `${label} 中的每一项必须为非空字符串` };
    }
    out.push(item);
  }
  return { list: out.length > 0 ? out : null, error: null };
}

function parsePatchFilesJSON(raw: string): { files: Record<string, string> | null; error: string | null } {
  const trimmed = raw.trim();
  if (trimmed === "") return { files: null, error: null };
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch (err) {
    return { files: null, error: "补丁文件 JSON 解析失败：" + describeError(err) };
  }
  return readStringRecord(parsed, "补丁文件 JSON");
}

function parsePatchProofSpecsJSON(raw: string): { specs: Record<string, PatchProofSpec> | null; error: string | null } {
  const trimmed = raw.trim();
  if (trimmed === "") return { specs: null, error: null };
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch (err) {
    return { specs: null, error: "阶段 4 验证材料 JSON 解析失败：" + describeError(err) };
  }
  if (!isRecord(parsed)) {
    return { specs: null, error: '阶段 4 验证材料 JSON 必须为 {"occurrence_id": { ... }} 对象' };
  }
  const out: Record<string, PatchProofSpec> = {};
  for (const [rawKey, entry] of Object.entries(parsed)) {
    const key = rawKey.trim();
    if (key === "") {
      return { specs: null, error: "阶段 4 验证材料的 occurrence_id 键不能为空" };
    }
    if (key === "*") {
      return { specs: null, error: '禁止使用通配符 "*"，请将每份验证材料精确绑定到具体 occurrence_id' };
    }
    if (!isRecord(entry)) {
      return { specs: null, error: `问题 ${key} 的验证材料必须为 JSON 对象` };
    }
    const occField = typeof entry.OccurrenceID === "string" ? entry.OccurrenceID.trim() : "";
    if (occField !== "" && occField !== key) {
      return { specs: null, error: `问题 ${key} 的 OccurrenceID (${occField}) 与对象键不一致` };
    }
    const pocCmd = readOptionalStringArray(entry.PoCCommand, `${key}.PoCCommand`);
    if (pocCmd.error !== null) return { specs: null, error: pocCmd.error };
    if (pocCmd.list === null) {
      return { specs: null, error: `问题 ${key} 缺少必填的 PoCCommand 非空字符串数组` };
    }
    const marker = typeof entry.ExpectedPoCMarker === "string" ? entry.ExpectedPoCMarker.trim() : "";
    if (marker === "") {
      return { specs: null, error: `问题 ${key} 缺少必填的 ExpectedPoCMarker 漏洞复现标记` };
    }
    const buildCmd = readOptionalStringArray(entry.BuildCommand, `${key}.BuildCommand`);
    if (buildCmd.error !== null) return { specs: null, error: buildCmd.error };
    const baselineCmd = readOptionalStringArray(entry.BaselineTestCmd, `${key}.BaselineTestCmd`);
    if (baselineCmd.error !== null) return { specs: null, error: baselineCmd.error };
    let patchFiles: Record<string, string> | null = null;
    if (entry.PatchFiles !== undefined && entry.PatchFiles !== null) {
      const parsedPatch = readStringRecord(entry.PatchFiles, `${key}.PatchFiles`);
      if (parsedPatch.error !== null) return { specs: null, error: parsedPatch.error };
      patchFiles = parsedPatch.files;
    }
    const timeoutVal =
      typeof entry.Timeout === "number" && Number.isFinite(entry.Timeout) && entry.Timeout >= 0
        ? entry.Timeout
        : 60_000_000_000;
    out[key] = {
      OccurrenceID: key,
      ProjectID: "",
      TaskID: "",
      RevisionID: "",
      Image: typeof entry.Image === "string" ? entry.Image.trim() : "",
      BuildCommand: buildCmd.list,
      BuildArtifactRel: typeof entry.BuildArtifactRel === "string" ? entry.BuildArtifactRel.trim() : "",
      BaselineTestCmd: baselineCmd.list,
      PoCFileRel: typeof entry.PoCFileRel === "string" ? entry.PoCFileRel.trim() : "",
      PoCContent: typeof entry.PoCContent === "string" ? entry.PoCContent : "",
      PoCCommand: pocCmd.list,
      ExpectedPoCMarker: marker,
      PatchFiles: patchFiles,
      Timeout: timeoutVal,
    };
  }
  return { specs: Object.keys(out).length > 0 ? out : null, error: null };
}

/** 六阶段发光流水线导航：走到哪一阶段，那一格就被内核色点亮。 */
function StageRail({ current }: { current: number }) {
  return (
    // 容器查询：驾驶舱被右侧检查器挤窄时自动退成两行三列，宽窗口才铺成一条六阶段光轨。
    <div className="@container">
      <ol className="grid grid-cols-2 gap-1.5 @2xl:grid-cols-3 @5xl:grid-cols-6">
        {stages.map((stage, index) => {
          const done = current > index;
          const active = current === index;
          return (
            <li
              key={stage.key}
              className={join(
                "flex min-w-0 items-center gap-2 rounded-[10px] border px-2.5 py-1.5 transition-colors",
                active
                  ? "border-accent-border bg-accent-soft/70 shadow-[0_0_22px_-8px_rgba(var(--core-rgb),0.9)]"
                  : done
                    ? "border-ok/35 bg-ok/10"
                    : "border-line bg-pill/70",
              )}
            >
              <span
                className={join(
                  "num flex size-5 shrink-0 items-center justify-center rounded-full border text-[11px]",
                  active
                    ? "border-accent bg-accent text-accent-fg"
                    : done
                      ? "border-ok text-ok"
                      : "border-dashed border-line-strong text-fg-subtle",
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
    </div>
  );
}

/** AuditView：Clearwing 六阶段安全审计驾驶舱。 */
export function AuditView() {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const modelConfig = useWorkspaceStore((store) => store.modelConfig);
  const providers = useWorkspaceStore((store) => store.providers);
  const projectID = project?.ProjectID ?? null;
  const revisionID = revision?.RevisionID ?? null;

  const [tab, setTab] = useState<AuditTab>("pipeline");
  const [chatOpen, setChatOpen] = useState(false);
  const [scene, setScene] = useState<AuditScene>("audit_full");
  const [targetsRaw, setTargetsRaw] = useState("");
  const [bizDoc, setBizDoc] = useState("");
  const [skipTierC, setSkipTierC] = useState(false);
  const [runPatchProofFlag, setRunPatchProofFlag] = useState(false);
  const [proofSpecsJson, setProofSpecsJson] = useState("");
  const [needsRevision, setNeedsRevision] = useState(false);
  const [preview, setPreview] = useState<AuditPreview | null>(null);
  const [tasks, setTasks] = useState<AuditTaskSummary[]>([]);
  const [activeTaskID, setActiveTaskID] = useState<string | null>(null);
  const [items, setItems] = useState<WorkItemView[]>([]);
  const [selectedItem, setSelectedItem] = useState<WorkItemView | null>(null);
  const [findings, setFindings] = useState<FindingItemView[]>([]);
  const [coverage, setCoverage] = useState<CoverageSummary | null>(null);
  const [selectedFinding, setSelectedFinding] = useState<FindingItemView | null>(null);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [blindDetail, setBlindDetail] = useState<BlindReviewDetail | null>(null);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [verifiedPatches, setVerifiedPatches] = useState<Record<string, string>>({});

  const detailSeqRef = useRef(0);

  useEffect(() => {
    setPreview(null);
    setActiveTaskID(null);
    setItems([]);
    setSelectedItem(null);
    setCoverage(null);
    setProofSpecsJson("");
    setNeedsRevision(false);
    setError(null);
  }, [revisionID]);

  const loadTasks = useCallback(async () => {
    if (projectID === null) return;
    try {
      const rows = (await AuditService.ListAuditTasks(projectID)) ?? [];
      setTasks(rows);
      // 默认仅自动选中当前版本对应的任务，避免打开新版本时强选旧版本任务引发覆盖率 mismatch。
      setActiveTaskID((cur) => {
        if (cur !== null && rows.some((t) => t.task_id === cur && (revisionID === null || t.revision_id === revisionID))) {
          return cur;
        }
        const match = revisionID !== null ? rows.find((t) => t.revision_id === revisionID) : undefined;
        return match?.task_id ?? null;
      });
    } catch (err) {
      setError(describeError(err));
    }
  }, [projectID, revisionID]);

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
        if (!cancelled) setItems(rows ?? []);
      })
      .catch((err: unknown) => {
        if (!cancelled) setError(describeError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [activeTaskID]);

  const activeTask = tasks.find((task) => task.task_id === activeTaskID) ?? null;
  const activeTaskRevID = activeTask?.revision_id ?? null;

  const loadFindings = useCallback(async () => {
    if (projectID === null) {
      setFindings([]);
      setCoverage(null);
      return;
    }
    // 将当前版本问题、跨版本活跃修复单与覆盖率解耦：即使旧版本覆盖率不可查询，也不影响活跃修复单显示与验收关单。
    const [revResult, repairsResult] = await Promise.allSettled([
      revisionID !== null ? AuditService.ListFindings(projectID, revisionID, "") : Promise.resolve([]),
      AuditService.ListActiveRepairs(projectID),
    ]);
    const merged = new Map<string, FindingItemView>();
    if (revResult.status === "fulfilled") {
      for (const item of revResult.value ?? []) merged.set(item.occurrence_id, item);
    }
    if (repairsResult.status === "fulfilled") {
      for (const item of repairsResult.value ?? []) {
        if (!merged.has(item.occurrence_id)) merged.set(item.occurrence_id, item);
      }
    }
    setFindings([...merged.values()]);

    let firstErr: string | null = null;
    if (revResult.status === "rejected") firstErr = describeError(revResult.reason);
    else if (repairsResult.status === "rejected") firstErr = describeError(repairsResult.reason);

    if (revisionID !== null && activeTaskID !== null && activeTaskRevID === revisionID) {
      try {
        setCoverage(await AuditService.SummarizeCoverage(projectID, activeTaskID, revisionID));
      } catch (err) {
        setCoverage(null);
        firstErr ??= describeError(err);
      }
    } else {
      setCoverage(null);
    }
    if (firstErr !== null) setError(firstErr);
  }, [projectID, revisionID, activeTaskID, activeTaskRevID]);

  useEffect(() => {
    void loadFindings();
  }, [loadFindings]);

  const loadBlindDetail = useCallback(
    async (occID: string) => {
      if (projectID === null) return;
      const seq = ++detailSeqRef.current;
      setLoadingDetail(true);
      try {
        const det = await AuditService.GetBlindReviewDetail(projectID, occID);
        if (seq === detailSeqRef.current) setBlindDetail(det);
      } catch (err) {
        if (seq === detailSeqRef.current) {
          setBlindDetail(null);
          setError(describeError(err));
        }
      } finally {
        if (seq === detailSeqRef.current) setLoadingDetail(false);
      }
    },
    [projectID],
  );

  const isRunningTask = activeTask !== null && (activeTask.state === "running" || activeTask.state === "queued");

  useEffect(() => {
    if (!isRunningTask) return;
    const timer = window.setInterval(() => {
      void loadTasks();
      void loadFindings();
      if (activeTaskID !== null) {
        void AuditService.ListWorkItems(activeTaskID)
          .then((rows) => setItems(rows ?? []))
          .catch((err: unknown) => setError(describeError(err)));
      }
    }, 3000);
    return () => window.clearInterval(timer);
  }, [isRunningTask, activeTaskID, loadTasks, loadFindings]);

  const currentIdx = activeTask !== null ? stageIndex(activeTask.current_stage) : preview !== null ? 1 : -1;

  const buildRequest = (revOverride?: string) => {
    if (projectID === null) return null;
    const list = parseLines(targetsRaw);
    return {
      project_id: projectID,
      revision_id: revOverride ?? revisionID ?? "",
      scene,
      target_paths: scene === "audit_recheck" ? [] : list,
      finding_ids: scene === "audit_recheck" ? list : [],
      business_doc: bizDoc,
      enable_semgrep: false,
      skip_tier_c: skipTierC,
    };
  };

  const runPreview = async (revOverride?: string): Promise<void> => {
    const req = buildRequest(revOverride);
    if (req === null) return;
    setBusy(true);
    setError(null);
    setNeedsRevision(false);
    try {
      setPreview(await AuditService.PreviewAudit(req));
    } catch (err) {
      if (isNoRevisionError(err)) setNeedsRevision(true);
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const lockRevisionAndPreview = async (): Promise<void> => {
    setBusy(true);
    setError(null);
    try {
      await useWorkspaceStore.getState().refreshRevision();
      const lockedRev = useWorkspaceStore.getState().revision?.RevisionID ?? "";
      setNeedsRevision(false);
      await runPreview(lockedRev);
    } catch (err) {
      setError(describeError(err));
      setBusy(false);
    }
  };

  const startStage01 = async (): Promise<void> => {
    const req = buildRequest();
    if (req === null) return;
    setBusy(true);
    setError(null);
    setNeedsRevision(false);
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
      if (isNoRevisionError(err)) setNeedsRevision(true);
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const startFullAudit = async (): Promise<void> => {
    const req = buildRequest();
    if (req === null) return;
    if (!isModelUsable(modelConfig, providers)) {
      setError("请先在设置页配置模型与对应供应商密钥后再启动全流程审计");
      return;
    }
    const parsedSpecs = runPatchProofFlag ? parsePatchProofSpecsJSON(proofSpecsJson) : { specs: null, error: null };
    if (parsedSpecs.error !== null) {
      setError(parsedSpecs.error);
      return;
    }
    setBusy(true);
    setError(null);
    setNeedsRevision(false);
    try {
      const res = await AuditService.StartFullAudit({
        plan: req,
        model: modelConfig,
        run_patch_proof: runPatchProofFlag,
        poc_image: runPatchProofFlag ? "python:3.12-slim" : "",
        patch_proof_specs: parsedSpecs.specs,
      });
      if (res) {
        setPreview(res.preview);
        setActiveTaskID(res.task_id);
        setItems(res.work_items ?? []);
        toast.success("已启动 Clearwing 六阶段安全审计流水线");
        await loadTasks();
      }
    } catch (err) {
      if (isNoRevisionError(err)) setNeedsRevision(true);
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const refreshAfterAction = async (occID?: string) => {
    await Promise.all([loadFindings(), loadTasks()]);
    if (occID) await loadBlindDetail(occID);
  };

  const handleRunPatchProof = (finding: FindingItemView, input: PatchProofFormInput) => {
    if (projectID === null) return;
    const parsedPatch = parsePatchFilesJSON(input.patchFilesJson);
    if (parsedPatch.error !== null) {
      setError(parsedPatch.error);
      return;
    }
    setBusy(true);
    setError(null);
    // 严格使用问题自身所属 task_id/revision_id，绝不混用当前切换查看的 activeTaskID 或刷新后的 revisionID。
    void AuditService.RunPatchProof({
      OccurrenceID: finding.occurrence_id,
      ProjectID: projectID,
      TaskID: finding.task_id,
      RevisionID: finding.revision_id,
      Image: input.image,
      BuildCommand: null,
      BuildArtifactRel: "",
      BaselineTestCmd: splitCommand(input.baselineTestCmd),
      PoCFileRel: input.pocFileRel,
      PoCContent: input.pocContent,
      PoCCommand: splitCommand(input.pocCommand),
      ExpectedPoCMarker: input.expectedPoCMarker,
      PatchFiles: parsedPatch.files,
      Timeout: 60_000_000_000,
    })
      .then((res) => {
        if (res?.patch_art_id) {
          setVerifiedPatches((prev) => ({ ...prev, [finding.occurrence_id]: res.patch_art_id ?? "" }));
        }
        toast.success(`补丁判据完成：${res?.status ?? "done"}（${res?.evidence_level ?? ""}）`);
        return refreshAfterAction(finding.occurrence_id);
      })
      .catch((err: unknown) => setError(describeError(err)))
      .finally(() => setBusy(false));
  };

  const selectFinding = (row: FindingItemView): void => {
    setSelectedFinding(row);
    setBlindDetail(null);
    void loadBlindDetail(row.occurrence_id);
  };

  const emptyHint = (text: string) => (
    <p className="rounded-[12px] border border-line bg-pill/40 px-4 py-10 text-center text-xs text-fg-ghost">{text}</p>
  );

  return (
    <div className="flex h-full min-w-0">
      <section aria-label="安全审计驾驶舱" className="flex min-w-0 flex-1 flex-col">
        <header className="relative shrink-0 overflow-hidden border-b border-line px-5 py-3">
          <GridScanBackdrop className="opacity-55" />
          <div className="relative z-10 space-y-2.5">
            <div className="flex flex-wrap items-center gap-2">
              <ShieldAlert className="size-4 shrink-0 text-accent" aria-hidden="true" />
              <DecryptedText
                text="CLEARWING · 六阶段安全审计"
                className="font-display text-[15px] font-semibold tracking-tight text-fg"
              />
              {activeTask !== null && <StatusBadge meta={taskStateMeta(activeTask.state)} />}
              {activeTask !== null && (
                <span className="num text-[11px] text-fg-faint">
                  {activeTask.done_items}/{activeTask.total_items} 工作项
                </span>
              )}
              <span className="flex-1" />
              <Button variant="ghost" size="small" onClick={() => setChatOpen((open) => !open)}>
                <MessageSquare className="size-3.5" aria-hidden="true" />
                {chatOpen ? "收起审计对话" : "展开审计对话"}
              </Button>
            </div>
            <StageRail current={currentIdx} />
          </div>
        </header>

        <div className="shrink-0 px-5 pt-2.5">
          <Tabs id="audit-tabs" items={tabItems} value={tab} onChange={setTab} />
        </div>

        <div className="min-h-0 flex-1 overflow-y-auto px-5 py-3">
          {tab === "pipeline" && (
            <div className="space-y-3">
              {error !== null && (
                <div
                  role="alert"
                  className="flex flex-wrap items-center gap-2 rounded-[10px] border border-bad/35 bg-bad-soft px-3 py-2 text-xs text-bad"
                >
                  <span>{error}</span>
                  {(needsRevision || revisionID === null) && (
                    <Button variant="secondary" size="small" disabled={busy} onClick={() => void lockRevisionAndPreview()}>
                      <Lock className="size-3.5" aria-hidden="true" />
                      锁定版本并预览
                    </Button>
                  )}
                </div>
              )}
              {error === null && revisionID === null && (
                <div className="flex flex-wrap items-center gap-2 rounded-[10px] border border-warn/40 bg-warn/10 px-3 py-2 text-xs text-warn">
                  <span>当前项目尚未锁定版本快照，请先锁定版本再预览或启动审计。</span>
                  <Button variant="secondary" size="small" disabled={busy} onClick={() => void lockRevisionAndPreview()}>
                    <Lock className="size-3.5" aria-hidden="true" />
                    锁定版本并预览
                  </Button>
                </div>
              )}

              <div className="prism-surface space-y-3 rounded-[14px] border border-hairline p-3.5">
                <div className="flex flex-wrap items-center gap-1.5">
                  <Tabs
                    id="audit-scene"
                    items={scenes.map((key) => ({ key, label: sceneMeta[key] ?? key }))}
                    value={scene}
                    onChange={setScene}
                  />
                  <label className="ml-2 flex items-center gap-1 text-[11px] text-fg-subtle">
                    <input type="checkbox" checked={skipTierC} onChange={(event) => setSkipTierC(event.target.checked)} />
                    跳过 C 档
                  </label>
                  <label className="ml-1 flex items-center gap-1 text-[11px] text-fg-subtle">
                    <input
                      type="checkbox"
                      checked={runPatchProofFlag}
                      onChange={(event) => setRunPatchProofFlag(event.target.checked)}
                    />
                    尝试阶段 4 容器验证
                  </label>
                  <span className="flex-1" />
                  <Button variant="secondary" size="small" disabled={busy} onClick={() => void runPreview()}>
                    <Search className="size-3.5" aria-hidden="true" />
                    预览（零 LLM）
                  </Button>
                  <Button variant="secondary" size="small" disabled={busy} onClick={() => void startStage01()}>
                    <Play className="size-3.5" aria-hidden="true" />
                    生成 A/B/C 切片
                  </Button>
                  <Metal variant="button" accent disabled={busy}>
                    <Button variant="primary" size="small" disabled={busy} onClick={() => void startFullAudit()}>
                      <Zap className="size-3.5" aria-hidden="true" />
                      启动全流程审计
                    </Button>
                  </Metal>
                </div>

                <div className="grid gap-2 md:grid-cols-2">
                  <input
                    className={fieldClass}
                    value={targetsRaw}
                    onChange={(event) => setTargetsRaw(event.target.value)}
                    aria-label="目标路径或问题编号"
                    placeholder={
                      scene === "audit_recheck"
                        ? "输入历史问题编号（逗号或换行分隔）"
                        : "可选：限定路径或目录（逗号分隔，留空扫授权全量）"
                    }
                  />
                  <input
                    className={fieldClass}
                    value={bizDoc}
                    onChange={(event) => setBizDoc(event.target.value)}
                    aria-label="业务规则摘要"
                    placeholder="可选：L3 业务规则 / 敏感目录（例如 internal/payment/）"
                  />
                </div>

                {runPatchProofFlag && (
                  <textarea
                    className={join(fieldClass, "min-h-[84px] font-mono text-[11px]")}
                    value={proofSpecsJson}
                    onChange={(event) => setProofSpecsJson(event.target.value)}
                    aria-label="阶段4验证材料JSON"
                    placeholder='可选：按具体 occurrence_id 提供阶段 4 验证材料 JSON（禁止 "*" 通配符），例如 {"<occ_id>":{"Image":"python:3.12-slim","PoCFileRel":"poc.py","PoCContent":"...","PoCCommand":["python3","-B","poc.py"],"ExpectedPoCMarker":"VULNERABLE","BaselineTestCmd":["python3","-B","test.py"],"PatchFiles":{"a.py":"..."}}}'
                  />
                )}

                {activeTask !== null &&
                  (activeTask.state === "running" || activeTask.state === "paused" || activeTask.state === "queued") && (
                    <div className="flex flex-wrap items-center gap-2 rounded-[10px] border border-line bg-pill/40 px-3 py-2 text-[11px]">
                      <span className="font-mono text-fg-subtle">
                        任务 {activeTask.task_id.slice(-8)} · {activeTask.current_stage}
                      </span>
                      <StatusBadge meta={taskStateMeta(activeTask.state)} />
                      <span className="flex-1" />
                      {activeTask.state === "running" && (
                        <Button
                          variant="secondary"
                          size="small"
                          onClick={() =>
                            void AuditService.PauseAudit(activeTask.task_id, "user_paused")
                              .then(() => loadTasks())
                              .catch((err: unknown) => setError(describeError(err)))
                          }
                        >
                          <Pause className="size-3.5" aria-hidden="true" />
                          暂停
                        </Button>
                      )}
                      {(activeTask.state === "paused" || activeTask.state === "queued") && (
                        <Button
                          variant="primary"
                          size="small"
                          onClick={() => {
                            if (!isModelUsable(modelConfig, providers)) {
                              setError("请先在设置页配置模型与对应供应商密钥");
                              return;
                            }
                            const parsedSpecs = runPatchProofFlag
                              ? parsePatchProofSpecsJSON(proofSpecsJson)
                              : { specs: null, error: null };
                            if (parsedSpecs.error !== null) {
                              setError(parsedSpecs.error);
                              return;
                            }
                            void AuditService.ResumeAudit(
                              activeTask.task_id,
                              modelConfig,
                              null,
                              runPatchProofFlag,
                              runPatchProofFlag ? "python:3.12-slim" : "",
                              parsedSpecs.specs,
                            )
                              .then(() => {
                                toast.success("已恢复执行六阶段审计任务");
                                return loadTasks();
                              })
                              .catch((err: unknown) => setError(describeError(err)));
                          }}
                        >
                          <RotateCw className="size-3.5" aria-hidden="true" />
                          继续恢复
                        </Button>
                      )}
                      <Button
                        variant="ghost"
                        size="small"
                        onClick={() =>
                          void AuditService.CancelAudit(activeTask.task_id)
                            .then(() => loadTasks())
                            .catch((err: unknown) => setError(describeError(err)))
                        }
                      >
                        <Square className="size-3.5" aria-hidden="true" />
                        取消
                      </Button>
                    </div>
                  )}
              </div>

              {preview !== null && (
                <BentoGrid>
                  <BentoItem span={2}>
                    <span className="text-[11px] font-medium tracking-wide text-fg-faint">授权文件</span>
                    <SlidingNumber value={preview.file_count} className="font-display text-[26px] leading-none font-semibold text-fg" />
                    <span className="text-[10.5px] text-fg-ghost">跳过 {preview.skipped_files} 个</span>
                  </BentoItem>
                  <BentoItem span={2}>
                    <span className="text-[11px] font-medium tracking-wide text-fg-faint">入口点</span>
                    <SlidingNumber value={preview.total_entrypoints} className="font-display text-[26px] leading-none font-semibold text-fg" />
                    <span className="text-[10.5px] text-fg-ghost">外部可触发</span>
                  </BentoItem>
                  <BentoItem span={2}>
                    <span className="text-[11px] font-medium tracking-wide text-fg-faint">未净化污点</span>
                    <SlidingNumber
                      value={preview.total_unsanitized}
                      className={join(
                        "font-display text-[26px] leading-none font-semibold",
                        preview.total_unsanitized > 0 ? "text-bad" : "text-ok",
                      )}
                    />
                    <span className="text-[10.5px] text-fg-ghost">Sink {preview.total_sinks} 个</span>
                  </BentoItem>
                  <BentoItem span={2}>
                    <span className="text-[11px] font-medium tracking-wide text-fg-faint">A 档高危</span>
                    <SlidingNumber value={preview.tier_a_count} className="font-display text-[26px] leading-none font-semibold text-bad" />
                    <span className="text-[10.5px] text-fg-ghost">优先狩猎</span>
                  </BentoItem>
                  <BentoItem span={2}>
                    <span className="text-[11px] font-medium tracking-wide text-fg-faint">B 档中危</span>
                    <SlidingNumber value={preview.tier_b_count} className="font-display text-[26px] leading-none font-semibold text-warn" />
                    <span className="text-[10.5px] text-fg-ghost">常规覆盖</span>
                  </BentoItem>
                  <BentoItem span={2}>
                    <span className="text-[11px] font-medium tracking-wide text-fg-faint">C 档常规</span>
                    <SlidingNumber value={preview.tier_c_count} className="font-display text-[26px] leading-none font-semibold text-fg-subtle" />
                    <span className="text-[10.5px] text-fg-ghost" title={preview.semgrep_skipped_reason || undefined}>
                      {preview.semgrep_skipped_reason ? `Semgrep：${semgrepSkipLabel(preview.semgrep_skipped_reason)}` : "静态信号已计入"}
                    </span>
                  </BentoItem>
                </BentoGrid>
              )}

              {items.length > 0 && (
                <div className="overflow-x-auto rounded-[12px] border border-line bg-card/70">
                  <table className="w-full min-w-[640px] text-left text-xs">
                    <thead className="border-b border-line bg-pill/60 text-[11px] text-fg-subtle">
                      <tr>
                        <th className="px-3 py-2 font-medium">档位</th>
                        <th className="px-3 py-2 font-medium">文件 / 入口</th>
                        <th className="px-3 py-2 font-medium">风险分</th>
                        <th className="px-3 py-2 font-medium">状态</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-line">
                      {items.map((item) => (
                        <tr
                          key={item.item_id}
                          onClick={() => setSelectedItem((prev) => (prev?.item_id === item.item_id ? null : item))}
                          className={join(
                            "cursor-pointer transition-colors hover:bg-hover",
                            selectedItem?.item_id === item.item_id && "bg-accent-soft/40",
                          )}
                        >
                          <td className="px-3 py-2">
                            <StatusBadge meta={tierMeta(item.tier)} />
                          </td>
                          <td className="px-3 py-2 font-mono text-fg">
                            {item.file_path}
                            {item.entry_symbol ? ` :: ${item.entry_symbol}` : ""}
                          </td>
                          <td className="num px-3 py-2">{item.risk_score.toFixed(2)}</td>
                          <td className="px-3 py-2">
                            {item.skip_reason ? (
                              <span className="text-[11px] text-fg-faint">{item.skip_reason}</span>
                            ) : (
                              <StatusBadge meta={workItemStateMeta(item.state)} />
                            )}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}

              {selectedItem?.brief && (
                <div className="space-y-1 rounded-[12px] border border-accent-border bg-accent-soft/30 p-3 text-[11.5px]">
                  <div className="flex items-center gap-1.5 font-medium text-fg">
                    <ShieldAlert className="size-3.5 text-accent" aria-hidden="true" />
                    <span>
                      {selectedItem.file_path} 风险明细（总分 {selectedItem.brief.risk.total.toFixed(2)}）
                    </span>
                  </div>
                  <p className="text-fg-subtle">
                    可达性 {selectedItem.brief.risk.reachability_score}（dist={selectedItem.brief.risk.min_entry_distance}）· 未净化污点{" "}
                    {selectedItem.brief.risk.taint_score}（{selectedItem.brief.risk.unsanitized_taints} 条）· Sink{" "}
                    {selectedItem.brief.risk.sink_score}（{selectedItem.brief.risk.dangerous_sinks} 个）· Semgrep{" "}
                    {selectedItem.brief.risk.semgrep_score} · 业务权重 {selectedItem.brief.risk.business_score}
                  </p>
                </div>
              )}
            </div>
          )}

          {tab === "findings" && (
            <FindingsBoard
              findings={findings}
              dimensions={coverage?.dimensions ?? []}
              resolvedCount={coverage?.resolved ?? 0}
              restrictedClosedCount={coverage?.restricted_closed ?? 0}
              currentRevisionID={revisionID}
              selectedID={selectedFinding?.occurrence_id ?? null}
              onSelectFinding={(row) => {
                const match = findings.find((item) => item.occurrence_id === row.occurrence_id) ?? null;
                if (match !== null) {
                  selectFinding(match);
                  setDrawerOpen(true);
                }
              }}
              onCreateRepair={(row) => {
                if (projectID === null) return;
                const patchArtID = verifiedPatches[row.occurrence_id] ?? row.latest_patch_art_id ?? "";
                void AuditService.CreateRepairTicket(projectID, row.occurrence_id, patchArtID, "local-operator")
                  .then((ticket) => {
                    toast.success(`已生成修复单 ${ticket?.task_id.slice(-6) ?? ""} 并交接 Coding Worktree`);
                    useWorkspaceStore.getState().setNav("coding");
                    useLayoutStore.setState((cur) => ({ workOpen: true, inspectorTab: "diff", diffVersion: cur.diffVersion + 1 }));
                    return refreshAfterAction(row.occurrence_id);
                  })
                  .catch((err: unknown) => setError(describeError(err)));
              }}
              onSubmitVerify={(row) => {
                if (projectID === null) return;
                void AuditService.SubmitRepairForVerification(projectID, row.occurrence_id, "local-operator", "提交验证")
                  .then(() => {
                    toast.success("已提交修复，进入验证中状态");
                    return refreshAfterAction(row.occurrence_id);
                  })
                  .catch((err: unknown) => setError(describeError(err)));
              }}
              onAcceptRepair={(row) => {
                if (projectID === null) return;
                void AuditService.AcceptRepair(projectID, row.occurrence_id, "local-operator", "人工核验并验收")
                  .then(() => {
                    toast.success("验收通过：真实文件与审批哈希一致，已标为已解决");
                    return refreshAfterAction(row.occurrence_id);
                  })
                  .catch((err: unknown) => setError(describeError(err)));
              }}
            />
          )}

          <FindingDrawer
            open={drawerOpen}
            onOpenChange={setDrawerOpen}
            finding={selectedFinding}
            detail={blindDetail}
            loading={loadingDetail}
            onOpenWorkbench={() => setTab("review")}
          />

          {tab === "review" &&
            (selectedFinding === null ? (
              emptyHint("在「问题总览」点选一条安全问题，再点抽屉里的「进入盲复核工作台」，即可开始 Hunter 与独立证伪者的对抗复核。")
            ) : (
              <BlindReviewWorkbench
                key={selectedFinding.occurrence_id}
                title={blindDetail?.title ?? selectedFinding.title}
                filePath={blindDetail?.file_path ?? selectedFinding.file_path}
                startLine={blindDetail?.start_line ?? selectedFinding.start_line}
                endLine={blindDetail?.end_line ?? selectedFinding.end_line}
                evidenceLevel={blindDetail?.evidence_level ?? selectedFinding.evidence_level}
                disposition={blindDetail?.disposition ?? selectedFinding.disposition}
                validity={blindDetail?.validity ?? selectedFinding.validity}
                hunterClaim={
                  blindDetail?.hunter_claim ??
                  `${selectedFinding.vuln_class} (${selectedFinding.file_path}:${selectedFinding.start_line}-${selectedFinding.end_line})`
                }
                codeSlice={blindDetail?.code_slice ?? ""}
                reviews={blindDetail?.reviews ?? []}
                loadingDetail={loadingDetail}
                onHumanDecide={(decision, reason) => {
                  if (projectID === null) return;
                  void AuditService.RecordHumanBlindDecision(projectID, selectedFinding.occurrence_id, "local-operator", decision, reason)
                    .then(() => {
                      toast.success(decision === "support" ? "人工裁决支持，已晋升 E2" : "已记录驳回裁决");
                      return refreshAfterAction(selectedFinding.occurrence_id);
                    })
                    .catch((err: unknown) => setError(describeError(err)));
                }}
                onConfirmFinding={(reason) => {
                  if (projectID === null) return;
                  void AuditService.ConfirmFinding(projectID, selectedFinding.occurrence_id, "local-operator", reason || "人工确认漏洞")
                    .then(() => {
                      toast.success("已确认漏洞");
                      return refreshAfterAction(selectedFinding.occurrence_id);
                    })
                    .catch((err: unknown) => setError(describeError(err)));
                }}
                onExcludeFinding={(reason) => {
                  if (projectID === null) return;
                  void AuditService.ExcludeFinding(projectID, selectedFinding.occurrence_id, "local-operator", reason)
                    .then(() => {
                      toast.success("已排除该问题");
                      return refreshAfterAction(selectedFinding.occurrence_id);
                    })
                    .catch((err: unknown) => setError(describeError(err)));
                }}
                onRestrictedClose={(reason) => {
                  if (projectID === null) return;
                  void AuditService.RestrictedCloseFinding(projectID, selectedFinding.occurrence_id, "local-operator", reason)
                    .then(() => {
                      toast.success("已记录受限关闭");
                      return refreshAfterAction(selectedFinding.occurrence_id);
                    })
                    .catch((err: unknown) => setError(describeError(err)));
                }}
              />
            ))}

          {tab === "proof" &&
            (selectedFinding === null ? (
              emptyHint("先在「问题总览」选一条问题，再来这里跑容器补丁判据。")
            ) : (
              <PatchProofPanel
                occurrenceID={selectedFinding.occurrence_id}
                evidenceLevel={blindDetail?.evidence_level ?? selectedFinding.evidence_level}
                logs={blindDetail?.patch_proof_logs ?? []}
                busy={busy}
                onRun={(input) => handleRunPatchProof(selectedFinding, input)}
              />
            ))}

          {tab === "report" && (
            <div className="space-y-2 rounded-[14px] border border-line bg-card/70 p-6 text-center">
              <FileText className="mx-auto size-6 text-fg-ghost" aria-hidden="true" />
              <h2 className="text-sm font-semibold text-fg">冻结报告尚未接入</h2>
              <p className="mx-auto max-w-md text-xs text-fg-subtle">
                阶段 5 的变体收敛与冻结报告导出还在后端排期。这里不会展示任何占位数据；
                当前可用的真实结果都在「问题总览」「盲复核工作台」与「补丁判据」里。
              </p>
            </div>
          )}
        </div>
      </section>

      {chatOpen && (
        <aside aria-label="审计对话" className="w-[380px] shrink-0 border-l border-line">
          <ChatPanel mode="audit" />
        </aside>
      )}
    </div>
  );
}
