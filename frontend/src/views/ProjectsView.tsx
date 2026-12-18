import { useState } from "react";
import { CircleCheck, Folder, FolderGit2, FolderOpen, RefreshCw } from "lucide-react";

import type { Project } from "../../bindings/yuanjian/internal/store";
import { Button, Chip, Field, PageHeader, SectionCard, Spinner, monoAreaClass, monoFieldClass } from "../components/ui";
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

interface ScopeEditorProps {
  project: Project;
  onSave: (allowed: string[], denied: string[]) => void;
}

/** ScopeEditor 编辑允许与禁读的相对路径（每行一条）。外层用 key 让它随项目变化重置。 */
function ScopeEditor({ project, onSave }: ScopeEditorProps) {
  const [allowed, setAllowed] = useState(() => toLines(project.AllowedPaths));
  const [denied, setDenied] = useState(() => toLines(project.DeniedPaths));
  return (
    <div className="grid gap-4 md:grid-cols-2">
      <Field label="允许读取的路径" htmlFor="scope-allowed" hint="每行一条相对路径；留空表示整个项目。">
        <textarea id="scope-allowed" value={allowed} onChange={(event) => setAllowed(event.target.value)} rows={4} spellCheck={false} className={monoAreaClass} />
      </Field>
      <Field label="禁读的路径" htmlFor="scope-denied" hint="每行一条相对路径。.git 始终禁读，不必填写。">
        <textarea id="scope-denied" value={denied} onChange={(event) => setDenied(event.target.value)} rows={4} spellCheck={false} className={monoAreaClass} />
      </Field>
      <div className="md:col-span-2">
        <Button variant="primary" onClick={() => onSave(fromLines(allowed), fromLines(denied))}>
          <RefreshCw className="size-3.5" aria-hidden="true" />
          保存读取范围并重新扫描
        </Button>
      </div>
    </div>
  );
}

/** ProjectsView 打开文件夹、切换最近项目，并维护读取范围。 */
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
  const [path, setPath] = useState("");
  const locked = revision === null ? "" : new Date(revision.CreatedAt).toLocaleString("zh-CN", { hour12: false });

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-3xl flex-col gap-6 px-8 py-8">
        <PageHeader
          title="项目"
          description="打开一个本地文件夹或 Git 仓库。源鉴只读扫描并锁定一份文件版本清单：不会在普通文件夹里创建 .git，也不修改任何项目文件。"
        />

        <section aria-label="打开项目" className="rounded-xl border border-line bg-card p-5">
          <div className="flex flex-wrap items-center gap-3">
            <Button variant="primary" disabled={busy} onClick={() => void openFolder()}>
              <FolderOpen className="size-4" aria-hidden="true" />
              打开文件夹
            </Button>
            <span className="text-[13px] text-fg-subtle">也可以直接粘贴文件夹路径</span>
          </div>
          <form
            className="mt-4 flex gap-2"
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
            <Button type="submit" disabled={busy || path.trim() === ""}>
              打开
            </Button>
          </form>
          {busy && (
            <p role="status" className="mt-3 flex items-center gap-1.5 text-[13px] text-fg-subtle">
              <Spinner />
              正在扫描文件清单，请稍候…
            </p>
          )}
        </section>

        {project !== null && (
          <>
            <SectionCard
              title="当前项目"
              description="重新扫描会按当前读取范围锁定一份新的文件版本，之后的对话都读这一版。"
              actions={
                <Button disabled={busy} onClick={() => void refreshRevision()}>
                  <RefreshCw className="size-3.5" aria-hidden="true" />
                  重新扫描版本
                </Button>
              }
            >
              <dl className="grid grid-cols-[5.5rem_minmax(0,1fr)] gap-x-4 gap-y-2 text-[13px]">
                <dt className="text-fg-subtle">根目录</dt>
                <dd className="truncate font-mono text-fg">{project.RootPath}</dd>
                <dt className="text-fg-subtle">类型</dt>
                <dd className="text-fg">{project.IsGitRepo ? "Git 仓库" : "普通文件夹"}</dd>
                <dt className="text-fg-subtle">版本</dt>
                <dd className="text-fg">已锁定 {fileCount} 个可读文件 · {locked}</dd>
              </dl>
            </SectionCard>

            <SectionCard title="读取范围" description="模型只能读取允许范围内、且不在禁读名单里的文件。">
              <ScopeEditor
                key={`${project.ProjectID}:${project.UpdatedAt}`}
                project={project}
                onSave={(allowed, denied) => void updateScope(allowed, denied)}
              />
            </SectionCard>
          </>
        )}

        <SectionCard title="最近项目" description="重新打开会核对目录是否还在，并扫描出一份新的文件版本。">
          {recent.length === 0 ? (
            <p className="text-[13px] text-fg-subtle">还没有登记过项目。</p>
          ) : (
            <ul className="-mx-2 flex flex-col gap-1">
              {recent.map((item) => {
                const current = item.ProjectID === project?.ProjectID;
                const ItemIcon = item.IsGitRepo ? FolderGit2 : Folder;
                return (
                  <li key={item.ProjectID}>
                    <button
                      type="button"
                      disabled={busy}
                      onClick={() => void openPath(item.RootPath)}
                      className="flex w-full items-center gap-3 rounded-lg border border-transparent px-3 py-2 text-left transition-colors duration-150 hover:border-line hover:bg-card disabled:opacity-50 motion-reduce:transition-none"
                    >
                      <ItemIcon className="size-4 shrink-0 text-fg-subtle" aria-hidden="true" />
                      <span className="min-w-0 flex-1">
                        <span className="block truncate text-[13px] font-medium text-fg">{item.Name}</span>
                        <span className="block truncate font-mono text-[11px] text-fg-faint">{item.RootPath}</span>
                      </span>
                      {current ? (
                        <Chip tone="ok">
                          <CircleCheck className="size-3" aria-hidden="true" />
                          当前项目
                        </Chip>
                      ) : (
                        <Chip>{item.IsGitRepo ? "Git 仓库" : "普通文件夹"}</Chip>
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
