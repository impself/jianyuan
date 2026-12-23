import { useState } from "react";
import { CircleCheck, Code2, Folder, FolderGit2, FolderOpen, RefreshCw, ShieldAlert } from "lucide-react";

import type { Project } from "../../bindings/yuanjian/internal/store";
import { BentoGrid, BentoItem } from "../fx/Bento";
import { Metal } from "../fx/Metal";
import { SlidingNumber } from "../fx/SlidingNumber";
import { Button, Chip, Field, PageHeader, SectionCard, Spinner, monoAreaClass, monoFieldClass } from "../components/ui";
import { redactPath } from "../lib/redact";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

function toLines(paths: string[] | null): string {
  return (paths ?? []).join("\n");
}

function fromLines(text: string): string[] {
  return text
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line !== "");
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

/** ProjectsView：项目指挥中心 —— 便当盒式概览 + 双核直达入口 + 读取范围与最近项目。 */
export function ProjectsView() {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const fileCount = useWorkspaceStore((store) => store.files.length);
  const recent = useWorkspaceStore((store) => store.recent);
  const busy = useWorkspaceStore((store) => store.busy);
  const openFolder = useWorkspaceStore((store) => store.openFolder);
  const openPath = useWorkspaceStore((store) => store.openPath);
  const refreshRevision = useWorkspaceStore((store) => store.refreshRevision);
  const updateScope = useWorkspaceStore((store) => store.updateScope);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const privacyMode = useLayoutStore((store) => store.privacyMode);
  const [path, setPath] = useState("");
  const locked = revision === null ? "" : new Date(revision.CreatedAt).toLocaleString("zh-CN", { hour12: false });
  const commit = (revision?.CommitOID ?? "").slice(0, 7);

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-4xl flex-col gap-5 px-6 py-7">
        <PageHeader
          title="项目指挥中心"
          description="打开本地文件夹或 Git 仓库，按需浏览文件。锁定版本时才生成文件清单。"
        />

        <BentoGrid>
          <BentoItem span={4} className="justify-between">
            <span className="text-[11px] font-medium tracking-wide text-fg-faint">当前工作区</span>
            {project === null ? (
              <p className="text-sm text-fg-subtle">尚未打开项目。打开后，编码与审计两个工作台会挂载在它下面。</p>
            ) : (
              <>
                <h2 className="font-display text-xl font-semibold tracking-tight text-fg">{project.Name}</h2>
                <p className="truncate font-mono text-[11px] text-fg-faint">{redactPath(project.RootPath, privacyMode)}</p>
                <div className="mt-1 flex flex-wrap items-center gap-2 text-[11px] text-fg-subtle">
                  <Chip tone={project.IsGitRepo ? "accent" : "neutral"}>{project.IsGitRepo ? "Git 仓库" : "普通文件夹"}</Chip>
                  {revision !== null && (
                    <span className="num">
                      {revision.GitBranch ?? "游离 HEAD"}@{commit || "无提交"}
                    </span>
                  )}
                  <span className="num text-fg-ghost">{locked === "" ? "尚未锁定版本" : `锁定于 ${locked}`}</span>
                </div>
              </>
            )}
          </BentoItem>

          <BentoItem span={2} className="justify-between">
            <span className="text-[11px] font-medium tracking-wide text-fg-faint">已浏览文件</span>
            <SlidingNumber value={fileCount} className="font-display text-[30px] leading-none font-semibold text-fg" />
            <Button size="small" disabled={busy || project === null} onClick={() => void refreshRevision()}>
              <RefreshCw className="size-3" aria-hidden="true" />
              {revision === null ? "锁定版本" : "重新扫描"}
            </Button>
          </BentoItem>

          <BentoItem span={2} className="justify-between">
            <span className="text-[11px] font-medium tracking-wide text-fg-faint">双核直达</span>
            <div className="flex flex-col gap-1.5">
              <Button variant="secondary" size="small" disabled={project === null} onClick={() => setNav("coding")}>
                <Code2 className="size-3.5" aria-hidden="true" />
                编码工作台
              </Button>
              <Button variant="secondary" size="small" disabled={project === null} onClick={() => setNav("audit")}>
                <ShieldAlert className="size-3.5" aria-hidden="true" />
                安全审计
              </Button>
            </div>
          </BentoItem>

          <BentoItem span={4}>
            <span className="text-[11px] font-medium tracking-wide text-fg-faint">打开项目</span>
            <div className="mt-1 flex flex-wrap items-center gap-2">
              <Metal variant="button" accent disabled={busy}>
                <Button variant="primary" size="small" disabled={busy} onClick={() => void openFolder()}>
                  <FolderOpen className="size-3.5" aria-hidden="true" />
                  打开文件夹
                </Button>
              </Metal>
              <form
                className="flex min-w-0 flex-1 gap-2"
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
                <Button type="submit" size="small" className="h-8 px-3" disabled={busy || path.trim() === ""}>
                  打开
                </Button>
              </form>
            </div>
            {busy && (
              <p role="status" className="mt-2 flex items-center gap-1.5 text-xs text-fg-subtle">
                <Spinner />
                正在处理项目，请稍候…
              </p>
            )}
          </BentoItem>
        </BentoGrid>

        {project !== null && (
          <SectionCard title="读取范围" description="模型只能读取允许范围内、且不在禁读名单里的文件。">
            <ScopeEditor
              key={`${project.ProjectID}:${project.UpdatedAt}`}
              project={project}
              onSave={(allowed, denied) => void updateScope(allowed, denied)}
            />
          </SectionCard>
        )}

        <SectionCard title="最近项目" description="打开已有工作区，按需读取目录和文件。">
          {recent.length === 0 ? (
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
                        <span className="block truncate font-mono text-[11px] text-fg-faint">
                          {redactPath(item.RootPath, privacyMode)}
                        </span>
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
          )}
        </SectionCard>
      </div>
    </div>
  );
}
