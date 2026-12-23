import { useCallback, useEffect, useState } from "react";
import { BookOpen, Container, RefreshCw, Search, ShieldCheck, Terminal } from "lucide-react";
import { toast } from "sonner";

import { KnowledgeService, SandboxService } from "../../bindings/yuanjian/internal/app";
import type { Entry, Snippet } from "../../bindings/yuanjian/internal/knowledge";
import type { RuntimeInfo, SkillDocument } from "../../bindings/yuanjian/internal/sandbox";
import { Banner, Button, Chip, PageHeader, SectionCard, fieldClass, join, monoFieldClass } from "../components/ui";
import { describeError } from "../lib/errors";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

/** ExtensionsView：独立的「知识与 Skill」管理页，集中承载 L2–L4 知识库、SKILL.md 安全校验与容器/Semgrep 工具。 */
export function ExtensionsView() {
  const project = useWorkspaceStore((store) => store.project);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);
  const projectID = project?.ProjectID ?? null;

  const [runtime, setRuntime] = useState<RuntimeInfo | null>(null);
  const [runtimeBusy, setRuntimeBusy] = useState(false);
  const [semgrepRulePath, setSemgrepRulePath] = useState("");
  const [skillPath, setSkillPath] = useState("");
  const [skillResult, setSkillResult] = useState<SkillDocument | null>(null);
  const [skillError, setSkillError] = useState<string | null>(null);

  const [activeEntries, setActiveEntries] = useState<Entry[]>([]);
  const [pendingEntries, setPendingEntries] = useState<Entry[]>([]);
  const [searchQuery, setSearchQuery] = useState("");
  const [searchHits, setSearchHits] = useState<Snippet[] | null>(null);
  const [message, setMessage] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    setRuntimeBusy(true);
    void SandboxService.DetectRuntime()
      .then((info) => {
        if (!cancelled) setRuntime(info);
      })
      .catch(() => {
        if (!cancelled) setRuntime(null);
      })
      .finally(() => {
        if (!cancelled) setRuntimeBusy(false);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const loadKnowledge = useCallback(async () => {
    if (projectID === null) {
      setActiveEntries([]);
      setPendingEntries([]);
      setSearchHits(null);
      return;
    }
    try {
      const [actives, pendings] = await Promise.all([
        KnowledgeService.ListActiveKnowledge(projectID),
        KnowledgeService.ListPendingKnowledge(projectID),
      ]);
      setActiveEntries(actives ?? []);
      setPendingEntries((pendings ?? []).filter((e) => e.project_id === projectID && e.status === "candidate"));
    } catch (cause) {
      setError(describeError(cause));
    }
  }, [projectID]);

  useEffect(() => {
    void loadKnowledge();
  }, [loadKnowledge]);

  const refreshRuntime = async (): Promise<void> => {
    setRuntimeBusy(true);
    setError(null);
    try {
      setRuntime(await SandboxService.DetectRuntime());
    } catch (cause) {
      setError(describeError(cause));
    } finally {
      setRuntimeBusy(false);
    }
  };

  const inspectSkill = async (): Promise<void> => {
    if (skillPath.trim() === "") return;
    setSkillError(null);
    setSkillResult(null);
    try {
      setSkillResult(await SandboxService.InspectSkill(skillPath.trim()));
    } catch (cause) {
      setSkillError(describeError(cause));
    }
  };

  const runSemgrep = async (): Promise<void> => {
    if (project === null || semgrepRulePath.trim() === "") return;
    setError(null);
    setMessage(null);
    try {
      const res = await SandboxService.ScanLocalRules(project.ProjectID, semgrepRulePath.trim());
      const info = res?.skipped_reason
        ? `Semgrep 已跳过：${res.skipped_reason}`
        : `Semgrep 完成：命中 ${(res?.signals ?? []).length} 条`;
      toast.success(info);
      setMessage(info);
      setTerminalOpen(true);
    } catch (cause) {
      setError(describeError(cause));
    }
  };

  const runSearch = async (): Promise<void> => {
    if (projectID === null || searchQuery.trim() === "") {
      setSearchHits(null);
      return;
    }
    setError(null);
    try {
      const hits = await KnowledgeService.SearchKnowledge(projectID, null, searchQuery.trim(), 12);
      setSearchHits(hits ?? []);
    } catch (cause) {
      setError(describeError(cause));
    }
  };

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-4xl flex-col gap-5 px-6 py-7">
        <PageHeader
          title="知识与 Skill"
          description="管理项目 L2–L4 离线知识库、校验只读 SKILL.md，以及配置容器化 Semgrep 规则扫描。"
        />

        {error !== null && <Banner tone="bad">{error}</Banner>}
        {message !== null && <Banner tone="ok">{message}</Banner>}

        <SectionCard
          title="L2–L4 离线知识库"
          description="知识原件以 Markdown 保存，SQLite FTS5 仅作离线可重建索引。编码工作台可进一步新建与批量审批候选知识。"
          actions={
            <div className="flex items-center gap-1.5">
              <Button size="small" disabled={projectID === null} onClick={() => void loadKnowledge()}>
                <RefreshCw className="size-3" aria-hidden="true" />
                刷新
              </Button>
              <Button size="small" variant="secondary" disabled={projectID === null} onClick={() => setNav("coding")}>
                <BookOpen className="size-3" aria-hidden="true" />
                去编码页审批
              </Button>
            </div>
          }
        >
          {project === null ? (
            <p className="text-[13px] text-fg-subtle">先打开一个项目，即可查看并离线检索该项目的 L2–L4 知识条目。</p>
          ) : (
            <div className="space-y-3 text-xs">
              <div className="flex flex-wrap items-center gap-2">
                <Chip tone="ok">已生效 {activeEntries.length} 条</Chip>
                <Chip tone={pendingEntries.length > 0 ? "warn" : "neutral"}>待审批候选 {pendingEntries.length} 条</Chip>
                <span className="text-fg-faint">当前项目：{project.Name}</span>
              </div>

              <form
                className="flex gap-2"
                onSubmit={(event) => {
                  event.preventDefault();
                  void runSearch();
                }}
              >
                <input
                  className={join(fieldClass, "flex-1")}
                  value={searchQuery}
                  onChange={(event) => setSearchQuery(event.target.value)}
                  placeholder="离线全文检索已生效知识（支持中英文）"
                  aria-label="检索知识库"
                />
                <Button type="submit" size="small" className="h-9 px-3">
                  <Search className="size-3.5" aria-hidden="true" />
                  搜索
                </Button>
              </form>

              {searchHits !== null ? (
                searchHits.length === 0 ? (
                  <p className="text-fg-faint">未找到与「{searchQuery}」匹配的已生效知识。</p>
                ) : (
                  <ul className="divide-y divide-line rounded-[10px] border border-line">
                    {searchHits.map((hit) => (
                      <li key={hit.entry_id} className="space-y-0.5 px-3 py-2">
                        <div className="flex items-center gap-2">
                          <Chip tone="accent">{hit.layer}</Chip>
                          <span className="font-medium text-fg">{hit.title}</span>
                        </div>
                        <p className="line-clamp-2 text-[11px] text-fg-subtle">{hit.body}</p>
                      </li>
                    ))}
                  </ul>
                )
              ) : activeEntries.length === 0 ? (
                <p className="text-fg-faint">当前项目还没有已生效的知识条目。</p>
              ) : (
                <ul className="divide-y divide-line rounded-[10px] border border-line">
                  {activeEntries.slice(0, 8).map((entry) => (
                    <li key={entry.entry_id} className="flex items-center gap-2 px-3 py-2">
                      <Chip tone="accent">{entry.layer}</Chip>
                      <span className="min-w-0 flex-1 truncate font-medium text-fg">{entry.title}</span>
                      <span className="font-mono text-[10.5px] text-fg-ghost">{entry.status}</span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}
        </SectionCard>

        <SectionCard
          title="Skill 只读安全检查（SKILL.md）"
          description="导入的 SKILL.md 默认只读，严禁自动加载项目目录内的可执行扩展；可在此预检风险与脚本引用。"
          actions={
            <Button size="small" disabled={skillPath.trim() === ""} onClick={() => void inspectSkill()}>
              <ShieldCheck className="size-3" aria-hidden="true" />
              校验 Skill
            </Button>
          }
        >
          <div className="space-y-2 text-xs">
            <input
              className={monoFieldClass}
              value={skillPath}
              onChange={(event) => setSkillPath(event.target.value)}
              placeholder="输入 SKILL.md 文件路径"
              aria-label="SKILL.md 路径"
            />
            {skillError !== null && (
              <p role="alert" className="text-bad">
                {skillError}
              </p>
            )}
            {skillResult !== null && (
              <div className="space-y-1 rounded-[10px] border border-line bg-pill/50 p-3">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="font-medium text-fg">{skillResult.name || "未命名 Skill"}</span>
                  <Chip tone={skillResult.has_scripts ? "warn" : "ok"}>
                    {skillResult.has_scripts
                      ? `含脚本引用（${(skillResult.script_files ?? []).length} 个，需受控隔离）`
                      : "纯只读说明"}
                  </Chip>
                  <Chip tone="neutral">只读={skillResult.read_only ? "是" : "否"}</Chip>
                </div>
                <p className="font-mono text-[10.5px] text-fg-ghost">{skillResult.path}</p>
                {(skillResult.script_files ?? []).length > 0 && (
                  <p className="font-mono text-[10.5px] text-warn">
                    检测到脚本：{(skillResult.script_files ?? []).join(", ")}
                  </p>
                )}
              </div>
            )}
          </div>
        </SectionCard>

        <SectionCard
          title="容器隔离与 Semgrep 扫描"
          description="所有终端、编译、单测、PoC、补丁判据与 Semgrep 均经 Go 校验授权并在 Docker / Podman 隔离容器执行；无容器时明确拒绝外部执行。"
          actions={
            <div className="flex items-center gap-1.5">
              <Button size="small" disabled={runtimeBusy} onClick={() => void refreshRuntime()}>
                <RefreshCw className="size-3" aria-hidden="true" />
                重新探测
              </Button>
              <Button size="small" variant="secondary" onClick={() => setTerminalOpen(true)}>
                <Terminal className="size-3" aria-hidden="true" />
                打开终端抽屉
              </Button>
            </div>
          }
        >
          <div className="space-y-3 text-xs">
            <div className="flex flex-wrap items-center gap-2">
              <Container className="size-4 text-accent" aria-hidden="true" />
              <Chip tone={runtime !== null && runtime.backend !== "none" ? "ok" : "warn"}>
                {runtime === null ? "探测中…" : runtime.backend === "none" ? "无可用容器（降级只读）" : `${runtime.backend} 可用`}
              </Chip>
              {runtime?.version && <span className="font-mono text-fg-subtle">{runtime.version}</span>}
              {runtime?.reason && <span className="text-warn">{runtime.reason}</span>}
            </div>
            {project !== null && (
              <div className="flex flex-wrap items-center gap-2">
                <input
                  className={join(monoFieldClass, "min-w-[220px] flex-1")}
                  value={semgrepRulePath}
                  onChange={(event) => setSemgrepRulePath(event.target.value)}
                  placeholder="本地 Semgrep 规则路径（例如 rules/security.yml）"
                  aria-label="本地 Semgrep 规则路径"
                />
                <Button
                  size="small"
                  variant="secondary"
                  disabled={semgrepRulePath.trim() === ""}
                  onClick={() => void runSemgrep()}
                >
                  容器运行 Semgrep
                </Button>
              </div>
            )}
          </div>
        </SectionCard>
      </div>
    </div>
  );
}
