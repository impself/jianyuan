import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  ArrowRight,
  BookOpen,
  ChevronDown,
  CircleCheck,
  Code2,
  FileText,
  Folder,
  FolderGit2,
  FolderOpen,
  GitBranch,
  Lock,
  RefreshCw,
  Settings,
  ShieldAlert,
  SlidersHorizontal,
} from "lucide-react";

import {
  AuditService,
  CodingService,
  EditService,
  KnowledgeService,
  ProjectService,
  ReportService,
} from "../../bindings/yuanjian/internal/app";
import type { CoverageSignalSummary, WorktreeTaskSummary } from "../../bindings/yuanjian/internal/app";
import type { AuditTaskSummary, FindingItemView } from "../../bindings/yuanjian/internal/audit";
import type { Entry } from "../../bindings/yuanjian/internal/knowledge";
import type { ReportSummary } from "../../bindings/yuanjian/internal/reports";
import type { Project } from "../../bindings/yuanjian/internal/store";
import { Markdown } from "../components/Markdown";
import { Banner, Button, Chip, Field, PageHeader, SectionCard, Spinner, join, monoAreaClass, monoFieldClass } from "../components/ui";
import { relativeTime } from "../lib/format";
import { redactPath } from "../lib/redact";
import { taskStateMeta } from "../lib/status";
import { useLayoutStore } from "../stores/useLayoutStore";
import { isModelUsable, useWorkspaceStore } from "../stores/useWorkspaceStore";

const readmeCandidates = ["README.md", "README.zh-CN.md", "readme.md", "README.rst", "README.txt"] as const;

const layerLabels: Record<string, string> = {
  L2: "L2 规范",
  L3: "L3 决策",
  L4: "L4 教训",
};

const gateLabels: Record<string, string> = {
  personal: "personal · 个人轻量",
  team: "team · 团队协同",
  strict: "strict · 严格发布",
};

const languageByExt: Record<string, string> = {
  py: "Python",
  ts: "TypeScript",
  tsx: "TypeScript",
  js: "JavaScript",
  jsx: "JavaScript",
  mjs: "JavaScript",
  cjs: "JavaScript",
  go: "Go",
  c: "C",
  h: "C/C++",
  cc: "C++",
  cpp: "C++",
  hpp: "C++",
  rs: "Rust",
  java: "Java",
  kt: "Kotlin",
  cs: "C#",
  rb: "Ruby",
  php: "PHP",
  sql: "SQL",
  md: "Markdown",
  json: "JSON",
  yml: "YAML",
  yaml: "YAML",
  toml: "TOML",
  html: "HTML",
  css: "CSS",
  sh: "Shell",
  ps1: "PowerShell",
};

const langBarColors = ["bg-accent", "bg-ok", "bg-warn", "bg-fg-subtle", "bg-fg-ghost"] as const;

interface LanguageSlice {
  name: string;
  count: number;
  percent: number;
  color: string;
}

interface ReadmeState {
  path: string;
  content: string;
  truncated: boolean;
  isMarkdown: boolean;
}

interface ProjectOverviewData {
  readme: ReadmeState | null;
  activeKnowledge: Entry[];
  pendingKnowledge: Entry[];
  auditTasks: AuditTaskSummary[];
  findings: FindingItemView[];
  worktreeTasks: WorktreeTaskSummary[];
  reports: ReportSummary[];
  coverage: CoverageSignalSummary | null;
  partialError: string | null;
}

function toLines(paths: string[] | null): string {
  return (paths ?? []).join("\n");
}

function fromLines(text: string): string[] {
  return text
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line !== "");
}

function pickReadmeFile(files: readonly string[]): string | null {
  const topLevel = new Map<string, string>();
  for (const file of files) {
    const normalized = file.replace(/\\/g, "/");
    if (!normalized.includes("/")) {
      topLevel.set(normalized.toLowerCase(), normalized);
    }
  }
  for (const candidate of readmeCandidates) {
    const hit = topLevel.get(candidate.toLowerCase());
    if (hit !== undefined) return hit;
  }
  return null;
}

function summarizeLanguages(files: readonly string[]): LanguageSlice[] {
  if (files.length === 0) return [];
  const counts = new Map<string, number>();
  for (const file of files) {
    const base = file.replace(/\\/g, "/").split("/").pop() ?? "";
    const dot = base.lastIndexOf(".");
    const ext = dot > 0 ? base.slice(dot + 1).toLowerCase() : "";
    const name = languageByExt[ext] ?? "其他";
    counts.set(name, (counts.get(name) ?? 0) + 1);
  }
  const sorted = [...counts.entries()].sort((a, b) => b[1] - a[1]);
  const top = sorted.slice(0, 4);
  const restCount = sorted.slice(4).reduce((sum, [, count]) => sum + count, 0);
  if (restCount > 0) {
    top.push(["其他", restCount]);
  }
  return top.map(([name, count], idx) => ({
    name,
    count,
    percent: Math.round((count / files.length) * 100),
    color: langBarColors[idx] ?? "bg-fg-ghost",
  }));
}

function emptyOverview(): ProjectOverviewData {
  return {
    readme: null,
    activeKnowledge: [],
    pendingKnowledge: [],
    auditTasks: [],
    findings: [],
    worktreeTasks: [],
    reports: [],
    coverage: null,
    partialError: null,
  };
}

function ScopeEditor({ project, onSave }: { project: Project; onSave: (allowed: string[], denied: string[]) => void }) {
  const [allowed, setAllowed] = useState(() => toLines(project.AllowedPaths));
  const [denied, setDenied] = useState(() => toLines(project.DeniedPaths));
  return (
    <div className="grid gap-4 md:grid-cols-2">
      <Field label="允许读取的路径" htmlFor="scope-allowed" hint="每行一条相对路径；留空表示整个项目。">
        <textarea
          id="scope-allowed"
          value={allowed}
          onChange={(event) => setAllowed(event.target.value)}
          rows={4}
          spellCheck={false}
          className={monoAreaClass}
        />
      </Field>
      <Field label="禁读的路径" htmlFor="scope-denied" hint="每行一条相对路径。.git 始终禁读，不必填写。">
        <textarea
          id="scope-denied"
          value={denied}
          onChange={(event) => setDenied(event.target.value)}
          rows={4}
          spellCheck={false}
          className={monoAreaClass}
        />
      </Field>
      <div className="md:col-span-2">
        <Button variant="primary" size="small" onClick={() => onSave(fromLines(allowed), fromLines(denied))}>
          <RefreshCw className="size-3.5" aria-hidden="true" />
          保存读取范围并重新扫描
        </Button>
      </div>
    </div>
  );
}

/** ProjectsView：未打开项目时呈现 3 步快速开始引导；打开后呈现项目简介、知识库、业务概况与读取范围。 */
export function ProjectsView() {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const files = useWorkspaceStore((store) => store.files);
  const recent = useWorkspaceStore((store) => store.recent);
  const busy = useWorkspaceStore((store) => store.busy);
  const modelConfig = useWorkspaceStore((store) => store.modelConfig);
  const providers = useWorkspaceStore((store) => store.providers);
  const openFolder = useWorkspaceStore((store) => store.openFolder);
  const openPath = useWorkspaceStore((store) => store.openPath);
  const refreshRevision = useWorkspaceStore((store) => store.refreshRevision);
  const updateScope = useWorkspaceStore((store) => store.updateScope);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const privacyMode = useLayoutStore((store) => store.privacyMode);

  const [path, setPath] = useState("");
  const [overview, setOverview] = useState<ProjectOverviewData>(emptyOverview);
  const [loadingOverview, setLoadingOverview] = useState(false);
  const [readmeExpanded, setReadmeExpanded] = useState(false);
  const reqSeqRef = useRef(0);

  const projectID = project?.ProjectID ?? null;
  const revisionID = revision?.RevisionID ?? null;
  const readmePath = useMemo(() => pickReadmeFile(files), [files]);
  const languages = useMemo(() => summarizeLanguages(files), [files]);
  const modelReady = isModelUsable(modelConfig, providers);
  const locked = revision === null ? "" : new Date(revision.CreatedAt).toLocaleString("zh-CN", { hour12: false });
  const commit = (revision?.CommitOID ?? "").slice(0, 7);

  const loadOverview = useCallback(async () => {
    const seq = ++reqSeqRef.current;
    if (projectID === null) {
      setOverview(emptyOverview());
      setLoadingOverview(false);
      return;
    }
    setLoadingOverview(true);
    const failed: string[] = [];

    const [
      readmeRes,
      activeKnRes,
      pendingKnRes,
      auditTasksRes,
      findingsRes,
      worktreeRes,
      reportsRes,
      coverageRes,
    ] = await Promise.allSettled([
      readmePath !== null ? ProjectService.ReadFile(projectID, readmePath) : Promise.resolve(null),
      KnowledgeService.ListActiveKnowledge(projectID),
      KnowledgeService.ListPendingKnowledge(projectID),
      AuditService.ListAuditTasks(projectID),
      revisionID !== null ? AuditService.ListFindings(projectID, revisionID, "") : Promise.resolve([]),
      EditService.ListWorktreeTasks(projectID),
      ReportService.ListReports(projectID),
      CodingService.GetCoverageSignalSummary(projectID),
    ]);

    if (seq !== reqSeqRef.current) return;

    let readme: ReadmeState | null = null;
    if (readmeRes.status === "fulfilled" && readmeRes.value !== null && readmeRes.value.code === "" && readmeRes.value.content.trim() !== "") {
      readme = {
        path: readmeRes.value.path,
        content: readmeRes.value.content,
        truncated: readmeRes.value.truncated,
        isMarkdown: readmeRes.value.path.toLowerCase().endsWith(".md"),
      };
    }

    const activeKnowledge = activeKnRes.status === "fulfilled" ? (activeKnRes.value ?? []) : (failed.push("已生效知识"), []);
    const pendingKnowledge =
      pendingKnRes.status === "fulfilled"
        ? (pendingKnRes.value ?? []).filter((entry) => entry.project_id === projectID && entry.status === "candidate")
        : (failed.push("待审批知识"), []);
    const auditTasks = auditTasksRes.status === "fulfilled" ? (auditTasksRes.value ?? []) : (failed.push("审计任务"), []);
    const findings = findingsRes.status === "fulfilled" ? (findingsRes.value ?? []) : (failed.push("问题列表"), []);
    const worktreeTasks = worktreeRes.status === "fulfilled" ? (worktreeRes.value ?? []) : (failed.push("待审批修改"), []);
    const reports = reportsRes.status === "fulfilled" ? (reportsRes.value ?? []) : (failed.push("冻结报告"), []);
    const coverage = coverageRes.status === "fulfilled" ? coverageRes.value : (failed.push("覆盖率信号"), null);

    setOverview({
      readme,
      activeKnowledge,
      pendingKnowledge,
      auditTasks,
      findings,
      worktreeTasks,
      reports,
      coverage,
      partialError: failed.length > 0 ? `部分摘要读取失败：${failed.join("、")}` : null,
    });
    setLoadingOverview(false);
  }, [projectID, revisionID, readmePath]);

  useEffect(() => {
    setReadmeExpanded(false);
    void loadOverview();
  }, [loadOverview]);

  const knowledgeByLayer = useMemo(() => {
    const counts = { L2: 0, L3: 0, L4: 0 };
    for (const entry of overview.activeKnowledge) {
      if (entry.layer === "L2") counts.L2 += 1;
      else if (entry.layer === "L3") counts.L3 += 1;
      else if (entry.layer === "L4") counts.L4 += 1;
    }
    return counts;
  }, [overview.activeKnowledge]);

  const waitingApprovalCount = overview.worktreeTasks.filter((task) => task.state === "waiting_approval").length;
  const shelvedCount = overview.worktreeTasks.filter((task) => task.state === "shelved").length;
  const latestAudit = overview.auditTasks[0] ?? null;
  const latestReport = overview.reports[0] ?? null;
  const openFindingsCount = overview.findings.filter(
    (item) => item.disposition === "pending" || item.disposition === "confirmed" || item.disposition === "fixing" || item.disposition === "verifying",
  ).length;
  const resolvedFindingsCount = overview.findings.filter((item) => item.disposition === "resolved").length;

  const openProjectForm = (
    <div className="flex flex-wrap items-center gap-2">
      <Button variant={project === null ? "primary" : "secondary"} size={project === null ? "default" : "small"} disabled={busy} onClick={() => void openFolder()}>
        <FolderOpen className="size-4" aria-hidden="true" />
        打开文件夹
      </Button>
      <form
        className="flex min-w-[220px] flex-1 gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          void openPath(path);
        }}
      >
        <input
          aria-label="文件夹路径"
          value={path}
          onChange={(event) => setPath(event.target.value)}
          placeholder={"D:\\projects\\my-service"}
          spellCheck={false}
          className={monoFieldClass}
        />
        <Button type="submit" size={project === null ? "default" : "small"} className={project === null ? "h-9 px-3.5" : "h-9 px-3"} disabled={busy || path.trim() === ""}>
          打开
        </Button>
      </form>
    </div>
  );

  const recentList =
    recent.length === 0 ? (
      <p className="text-[13px] text-fg-subtle">还没有登记过项目。</p>
    ) : (
      <ul className="divide-y divide-line">
        {recent.map((item) => {
          const current = item.ProjectID === project?.ProjectID;
          const ItemIcon = item.IsGitRepo ? FolderGit2 : Folder;
          return (
            <li key={item.ProjectID}>
              <button
                type="button"
                disabled={busy}
                onClick={() => void openPath(item.RootPath)}
                className="flex w-full items-center gap-3 px-1 py-2 text-left transition-colors hover:bg-hover disabled:opacity-50"
              >
                <ItemIcon className="size-4 shrink-0 text-fg-subtle" aria-hidden="true" />
                <span className="min-w-0 flex-1">
                  <span className="block truncate text-[13px] font-medium text-fg">{item.Name}</span>
                  <span className="block truncate font-mono text-[11px] text-fg-faint">{redactPath(item.RootPath, privacyMode)}</span>
                </span>
                {current ? (
                  <Chip tone="ok">
                    <CircleCheck className="size-3" aria-hidden="true" />
                    当前
                  </Chip>
                ) : (
                  <Chip>{item.IsGitRepo ? "Git" : "目录"}</Chip>
                )}
              </button>
            </li>
          );
        })}
      </ul>
    );

  if (project === null) {
    const steps = [
      { num: "1", title: "打开项目", desc: "选择本地代码文件夹或 Git 仓库", done: false },
      { num: "2", title: "锁定版本快照", desc: "固定当前代码清单，确保审计与对比一致", done: false },
      {
        num: "3",
        title: "选择工作方式",
        desc: modelReady ? "编码改代码走审批，或一键做安全审计" : "先配置模型 API Key 后再启动对话或审计",
        done: false,
      },
    ];
    return (
      <div className="h-full overflow-y-auto">
        <div className="mx-auto flex max-w-4xl flex-col gap-5 px-6 py-7">
          <PageHeader title="项目简介" description="按下面 3 步快速开始：打开本地项目后，可在此查看项目说明、知识库与业务概况。" />
          <ol aria-label="快速开始步骤" className="grid gap-3 md:grid-cols-3">
            {steps.map((step) => (
              <li key={step.num} className="flex flex-col gap-1.5 rounded-[12px] border border-line bg-card px-4 py-3.5">
                <div className="flex items-center gap-2">
                  <span className="num flex size-5 shrink-0 items-center justify-center rounded-full bg-accent-soft text-[11px] font-semibold text-accent">
                    {step.num}
                  </span>
                  <span className="text-[13px] font-semibold text-fg">{step.title}</span>
                </div>
                <p className="text-xs leading-4 text-fg-subtle">{step.desc}</p>
              </li>
            ))}
          </ol>
          <SectionCard title="打开本地项目" description="可以直接打开文件夹，或粘贴本地路径回车打开。">
            <div className="space-y-3">
              {openProjectForm}
              {busy && (
                <p role="status" className="flex items-center gap-1.5 text-xs text-fg-subtle">
                  <Spinner />
                  正在处理项目，请稍候…
                </p>
              )}
            </div>
          </SectionCard>
          <SectionCard title="最近项目" description="打开已有工作区，按需读取目录和文件。">
            {recentList}
          </SectionCard>
        </div>
      </div>
    );
  }

  const allowedCount = (project.AllowedPaths ?? []).filter((item) => item.trim() !== "").length;
  const deniedCount = (project.DeniedPaths ?? []).filter((item) => item.trim() !== "").length;

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-4xl flex-col gap-5 px-6 py-7">
        <div className="flex items-start justify-between gap-4">
          <div className="min-w-0 flex-1">
            <PageHeader
              title={project.Name}
              description={`${redactPath(project.RootPath, privacyMode)}${locked !== "" ? ` · 快照锁定于 ${locked}` : " · 尚未锁定版本快照"}`}
            />
          </div>
          <div className="flex shrink-0 items-center gap-1.5 pt-1">
            <Button size="small" disabled={busy || loadingOverview} onClick={() => void loadOverview()}>
              <RefreshCw className={join("size-3.5", loadingOverview && "animate-spin")} aria-hidden="true" />
              刷新
            </Button>
            <Button size="small" variant="secondary" disabled={busy} onClick={() => void refreshRevision()}>
              {revision === null ? <Lock className="size-3.5" aria-hidden="true" /> : <RefreshCw className="size-3.5" aria-hidden="true" />}
              {revision === null ? "锁定版本" : "重新扫描"}
            </Button>
          </div>
        </div>

        {(revision === null || !modelReady) && (
          <Banner
            tone="warn"
            action={
              <div className="flex items-center gap-1.5">
                {revision === null && (
                  <Button size="small" disabled={busy} onClick={() => void refreshRevision()}>
                    锁定版本
                  </Button>
                )}
                {!modelReady && (
                  <Button size="small" onClick={() => setNav("settings")}>
                    <Settings className="size-3" aria-hidden="true" />
                    配置模型
                  </Button>
                )}
              </div>
            }
          >
            {revision === null && !modelReady
              ? "尚未锁定版本快照且未配置模型 API Key。建议先锁定版本并完成模型配置，再进入编码修改或安全审计。"
              : revision === null
                ? "尚未锁定版本快照。锁定后可固定代码清单，并解锁安全审计与基线对比。"
                : "尚未配置可用模型 API Key。只读浏览项目简介与知识库不受影响，发起对话或审计前需先配置。"}
          </Banner>
        )}

        {overview.partialError !== null && <Banner tone="warn">{overview.partialError}</Banner>}

        {/* 项目名片 + 语言构成 + README 说明 */}
        <SectionCard
          title="项目说明"
          description="基于当前工作区元数据与根目录 README 实时读取，不触发模型调用。"
          actions={
            <div className="flex flex-wrap items-center gap-1.5">
              <Button size="small" variant={revision !== null ? "primary" : "secondary"} onClick={() => setNav("coding")}>
                <Code2 className="size-3.5" aria-hidden="true" />
                编码工作台
              </Button>
              <Button size="small" variant="secondary" onClick={() => setNav("audit")}>
                <ShieldAlert className="size-3.5" aria-hidden="true" />
                安全审计
              </Button>
            </div>
          }
        >
          <div className="space-y-4">
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <Chip tone={project.IsGitRepo ? "accent" : "neutral"}>
                {project.IsGitRepo ? <GitBranch className="size-3" aria-hidden="true" /> : <Folder className="size-3" aria-hidden="true" />}
                {project.IsGitRepo ? "Git 仓库" : "普通目录"}
              </Chip>
              <Chip tone={revision !== null ? "ok" : "warn"}>
                {revision !== null ? `已锁定 · ${revision.GitBranch ?? "游离 HEAD"}${commit !== "" ? `@${commit}` : ""}` : "未锁定版本"}
              </Chip>
              <Chip>{files.length} 个文件</Chip>
              <Chip tone="accent">{gateLabels[project.GatePreset] ?? project.GatePreset}</Chip>
            </div>

            {languages.length > 0 && (
              <div className="space-y-2">
                <div className="flex h-2 w-full overflow-hidden rounded-full bg-pill" aria-label="代码语言占比">
                  {languages.map((slice) => (
                    <div
                      key={slice.name}
                      className={join("h-full transition-all", slice.color)}
                      style={{ width: `${Math.max(slice.percent, 3)}%` }}
                      title={`${slice.name}：${slice.count} 个文件（${slice.percent}%）`}
                    />
                  ))}
                </div>
                <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-[11px] text-fg-subtle">
                  {languages.map((slice) => (
                    <span key={slice.name} className="inline-flex items-center gap-1.5">
                      <span className={join("size-2 rounded-full", slice.color)} aria-hidden="true" />
                      <span>{slice.name}</span>
                      <span className="num text-fg-ghost">
                        {slice.count} ({slice.percent}%)
                      </span>
                    </span>
                  ))}
                </div>
              </div>
            )}

            <div className="border-t border-line pt-4">
              {overview.readme === null ? (
                <div className="flex items-start gap-2.5 text-xs text-fg-subtle">
                  <FileText className="mt-0.5 size-4 shrink-0 text-fg-ghost" aria-hidden="true" />
                  <p>
                    根目录暂未发现可读的 <code className="font-mono text-fg">README.md</code>（或在当前读取范围之外）。添加项目说明文件后，这里会自动渲染业务背景与结构摘要。
                  </p>
                </div>
              ) : (
                <div className="space-y-2">
                  <div className="flex items-center justify-between gap-2 text-[11px] text-fg-faint">
                    <span className="inline-flex items-center gap-1.5 font-mono">
                      <FileText className="size-3.5 text-accent" aria-hidden="true" />
                      {overview.readme.path}
                      {overview.readme.truncated && "（仅展示前段内容）"}
                    </span>
                    {overview.readme.content.length > 420 && (
                      <button
                        type="button"
                        onClick={() => setReadmeExpanded((prev) => !prev)}
                        className="text-accent transition-opacity hover:opacity-80"
                      >
                        {readmeExpanded ? "收起" : "展开全文"}
                      </button>
                    )}
                  </div>
                  <div
                    className={join(
                      "rounded-[10px] border border-line bg-pill/35 px-4 py-3 text-[13px] leading-6",
                      !readmeExpanded && overview.readme.content.length > 420 && "max-h-60 overflow-hidden",
                    )}
                  >
                    {overview.readme.isMarkdown ? (
                      <Markdown text={overview.readme.content} />
                    ) : (
                      <pre className="whitespace-pre-wrap font-mono text-xs text-fg-subtle">{overview.readme.content}</pre>
                    )}
                  </div>
                </div>
              )}
            </div>
          </div>
        </SectionCard>

        {/* 项目知识库 */}
        <SectionCard
          title="项目知识库（L2–L4）"
          description="沉淀该项目的架构规范、业务决策与历史教训，以 Markdown 为原件并支持离线 FTS5 检索。"
          actions={
            <div className="flex flex-wrap items-center gap-1.5">
              <Button size="small" onClick={() => setNav("extensions")}>
                <BookOpen className="size-3.5" aria-hidden="true" />
                检索与校验
              </Button>
              <Button size="small" variant="secondary" onClick={() => setNav("coding")}>
                去编码页管理
              </Button>
            </div>
          }
        >
          <div className="space-y-3 text-xs">
            <div className="flex flex-wrap items-center gap-2">
              <Chip tone="ok">已生效 {overview.activeKnowledge.length} 条</Chip>
              <Chip tone={overview.pendingKnowledge.length > 0 ? "warn" : "neutral"}>待审批候选 {overview.pendingKnowledge.length} 条</Chip>
              <span className="text-fg-ghost">
                L2 规范 {knowledgeByLayer.L2} · L3 决策 {knowledgeByLayer.L3} · L4 教训 {knowledgeByLayer.L4}
              </span>
            </div>

            {overview.activeKnowledge.length === 0 ? (
              <p className="rounded-[10px] border border-dashed border-line px-3.5 py-3 text-fg-subtle">
                当前项目还没有已生效的知识条目。你可以在「编码工作台」右下角打开知识抽屉新建，或把带 Frontmatter 的 Markdown 放入{" "}
                <code className="font-mono text-fg">.yuanjian/knowledge/</code> 或 <code className="font-mono text-fg">docs/</code> 后扫描登记。
              </p>
            ) : (
              <ul className="divide-y divide-line rounded-[10px] border border-line">
                {overview.activeKnowledge.slice(0, 6).map((entry) => (
                  <li key={entry.entry_id} className="flex items-center gap-2.5 px-3 py-2">
                    <Chip tone="accent">{layerLabels[entry.layer] ?? entry.layer}</Chip>
                    <span className="min-w-0 flex-1 truncate font-medium text-fg">{entry.title}</span>
                    {(entry.bindings ?? []).length > 0 && (
                      <span className="num shrink-0 text-[10.5px] text-fg-ghost">绑定 {(entry.bindings ?? []).length} 处源码</span>
                    )}
                    <span className="num shrink-0 text-[10.5px] text-fg-faint">{relativeTime(entry.updated_at)}</span>
                  </li>
                ))}
              </ul>
            )}

            {overview.pendingKnowledge.length > 0 && (
              <div className="flex items-center justify-between gap-2 rounded-[10px] border border-warn/30 bg-warn-soft/30 px-3 py-2">
                <span className="text-warn">有 {overview.pendingKnowledge.length} 条待审批候选知识，审批生效后会参与上下文检索。</span>
                <Button size="small" onClick={() => setNav("coding")}>
                  前往审批
                  <ArrowRight className="size-3" aria-hidden="true" />
                </Button>
              </div>
            )}
          </div>
        </SectionCard>

        {/* 业务与质量概况 */}
        <SectionCard title="业务与质量概况" description="汇总当前项目的待审批代码改动、安全审计进度、冻结报告与交付门禁状态。">
          <div className="grid gap-3 sm:grid-cols-2">
            <button
              type="button"
              onClick={() => setNav("coding")}
              className="flex flex-col gap-1.5 rounded-[10px] border border-line bg-pill/30 p-3.5 text-left transition-colors hover:border-accent-border hover:bg-hover"
            >
              <div className="flex items-center justify-between text-xs text-fg-subtle">
                <span className="font-medium text-fg">代码修改与审批</span>
                <Code2 className="size-3.5 text-accent" aria-hidden="true" />
              </div>
              <div className="num font-display text-xl font-semibold text-fg">
                {waitingApprovalCount} <span className="font-sans text-xs font-normal text-fg-subtle">项待审批</span>
              </div>
              <p className="text-[11px] text-fg-faint">
                {shelvedCount > 0 ? `另有 ${shelvedCount} 项暂存草案待恢复` : "当前无暂存草案"}
              </p>
            </button>

            <button
              type="button"
              onClick={() => setNav("audit")}
              className="flex flex-col gap-1.5 rounded-[10px] border border-line bg-pill/30 p-3.5 text-left transition-colors hover:border-accent-border hover:bg-hover"
            >
              <div className="flex items-center justify-between text-xs text-fg-subtle">
                <span className="font-medium text-fg">安全审计</span>
                <ShieldAlert className="size-3.5 text-accent" aria-hidden="true" />
              </div>
              <div className="num font-display text-xl font-semibold text-fg">
                {revision === null ? "—" : openFindingsCount}{" "}
                <span className="font-sans text-xs font-normal text-fg-subtle">
                  {revision === null ? "需先锁定版本" : "个待处理/修复中问题"}
                </span>
              </div>
              <p className="text-[11px] text-fg-faint">
                {latestAudit !== null
                  ? `最近任务：${taskStateMeta(latestAudit.state).label}（${latestAudit.done_items}/${latestAudit.total_items}）`
                  : "尚未运行安全审计"}
                {resolvedFindingsCount > 0 ? ` · 已解决 ${resolvedFindingsCount}` : ""}
              </p>
            </button>

            <button
              type="button"
              onClick={() => setNav("audit")}
              className="flex flex-col gap-1.5 rounded-[10px] border border-line bg-pill/30 p-3.5 text-left transition-colors hover:border-accent-border hover:bg-hover"
            >
              <div className="flex items-center justify-between text-xs text-fg-subtle">
                <span className="font-medium text-fg">冻结报告</span>
                <FileText className="size-3.5 text-accent" aria-hidden="true" />
              </div>
              <div className="num font-display text-xl font-semibold text-fg">
                {overview.reports.length} <span className="font-sans text-xs font-normal text-fg-subtle">份已发布</span>
              </div>
              <p className="text-[11px] text-fg-faint">
                {latestReport !== null
                  ? `最新 v${latestReport.version} · 正式 ${latestReport.formal_count} / 待定 ${latestReport.pending_count}（${relativeTime(latestReport.published_at)}）`
                  : "审计收敛后可发布不可变冻结报告"}
              </p>
            </button>

            <button
              type="button"
              onClick={() => setNav("settings")}
              className="flex flex-col gap-1.5 rounded-[10px] border border-line bg-pill/30 p-3.5 text-left transition-colors hover:border-accent-border hover:bg-hover"
            >
              <div className="flex items-center justify-between text-xs text-fg-subtle">
                <span className="font-medium text-fg">门禁与测试覆盖</span>
                <SlidersHorizontal className="size-3.5 text-accent" aria-hidden="true" />
              </div>
              <div className="font-display text-base font-semibold text-fg">
                {gateLabels[project.GatePreset] ?? project.GatePreset}
              </div>
              <p className="text-[11px] text-fg-faint">
                {overview.coverage !== null
                  ? `已导入覆盖率信号：${overview.coverage.file_count} 文件 / ${overview.coverage.symbol_count} 符号`
                  : "未导入测试覆盖率信号（可在设置调整门禁）"}
              </p>
            </button>
          </div>
        </SectionCard>

        {/* 读取范围默认折叠，保留全部配置能力 */}
        <details className="group rounded-[12px] border border-line bg-card shadow-[var(--prism-shadow-card)]">
          <summary className="flex cursor-pointer list-none items-center justify-between gap-3 px-4 py-3 text-sm font-semibold text-fg select-none">
            <span className="flex items-center gap-2">
              <SlidersHorizontal className="size-4 text-fg-subtle" aria-hidden="true" />
              <span>读取范围与访问边界</span>
              <span className="text-xs font-normal text-fg-faint">
                允许 {allowedCount === 0 ? "全部" : `${allowedCount} 条规则`} · 禁读 {deniedCount} 条规则
              </span>
            </span>
            <ChevronDown className="size-4 text-fg-faint transition-transform group-open:rotate-180" aria-hidden="true" />
          </summary>
          <div className="border-t border-line px-4 py-4">
            <ScopeEditor
              key={`${project.ProjectID}:${project.UpdatedAt}`}
              project={project}
              onSave={(allowed, denied) => void updateScope(allowed, denied)}
            />
          </div>
        </details>

        <SectionCard title="切换或打开其他项目" description="可以直接打开本地目录、粘贴路径或从最近项目中切换。">
          <div className="space-y-4">
            {openProjectForm}
            {busy && (
              <p role="status" className="flex items-center gap-1.5 text-xs text-fg-subtle">
                <Spinner />
                正在处理项目，请稍候…
              </p>
            )}
            <div className="border-t border-line pt-3">{recentList}</div>
          </div>
        </SectionCard>
      </div>
    </div>
  );
}
