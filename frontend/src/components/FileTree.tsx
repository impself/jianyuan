import { useEffect, useMemo, useState } from "react";
import { ChevronDown, ChevronRight, Folder, Search, X } from "lucide-react";

import type { DirectoryListing, FileNode } from "../lib/fileTree";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { FileGlyph } from "./FileGlyph";
import { fieldLook, join } from "./ui";

/** maxMatches 是筛选结果一次列出的上限，避免大仓库一次渲染上万行。 */
const maxMatches = 200;

const rowClass =
  "flex w-full items-center gap-1.5 rounded-sm pr-2 text-left text-[13px] transition-colors duration-100 hover:bg-hover motion-reduce:transition-none";

interface BranchProps {
  node: FileNode;
  depth: number;
  toggled: ReadonlySet<string>;
  directories: ReadonlyMap<string, DirectoryListing>;
  active: string | null;
  onToggle: (path: string) => void;
  onOpen: (path: string) => void;
}

function Branch({ node, depth, toggled, directories, active, onToggle, onOpen }: BranchProps) {
  const open = toggled.has(node.path);
  const indent = { paddingLeft: `${depth * 12 + 8}px` };
  if (!node.isDirectory) {
    return (
      <button
        type="button"
        style={indent}
        onClick={() => onOpen(node.path)}
        title={node.path}
        aria-current={active === node.path ? "true" : undefined}
        className={join(rowClass, "h-6 py-0.5", active === node.path && "bg-hover")}
      >
        <FileGlyph path={node.path} className="size-4 shrink-0" />
        <span className="truncate">{node.name}</span>
      </button>
    );
  }
  const listing = directories.get(node.path);
  return (
    <div>
      <button type="button" style={indent} onClick={() => onToggle(node.path)} aria-expanded={open} className={join(rowClass, "h-6 py-0.5")}>
        {open ? (
          <ChevronDown className="size-4 shrink-0 text-fg-faint" aria-hidden="true" />
        ) : (
          <ChevronRight className="size-4 shrink-0 text-fg-faint" aria-hidden="true" />
        )}
        <Folder className={join("size-4 shrink-0", open ? "text-warn" : "text-fg-subtle")} aria-hidden="true" />
        <span className="truncate">{node.name}</span>
      </button>
      {open && (listing?.status === "ready" && listing.entries.length > 0 ? (
        listing.entries.map((child) => (
          <Branch key={child.path} node={child} depth={depth + 1} toggled={toggled}
            directories={directories} active={active} onToggle={onToggle} onOpen={onOpen} />
        ))
      ) : <DirectoryStatus listing={listing} />)}
    </div>
  );
}

function DirectoryStatus({ listing }: { listing: DirectoryListing | undefined }) {
  const message = listing?.status === "error" ? listing.message
    : listing?.status === "ready" ? "这个目录没有可读条目。" : "正在读取目录…";
  return <p role={listing?.status === "error" ? "alert" : "status"} className="px-3 py-2 text-[13px] text-fg-faint">{message}</p>;
}

interface Props {
  /** active 是当前打开的文件，在树里标出来；没有打开任何文件时是 null。 */
  active: string | null;
  onOpen: (path: string) => void;
}

/** FileTree 是只读文件树：点击文件在工作区里打开它，不会打开编辑器，也不会改动任何文件。 */
export function FileTree({ active, onOpen }: Props) {
  const files = useWorkspaceStore((store) => store.files);
  const directories = useWorkspaceStore((store) => store.directories);
  const browseEpoch = useWorkspaceStore((store) => store.browseEpoch);
  const loadDirectory = useWorkspaceStore((store) => store.loadDirectory);
  const [toggled, setToggled] = useState<ReadonlySet<string>>(() => new Set());
  const [query, setQuery] = useState("");
  const root = directories.get(".");
  // 浏览代次（锁定版本 / 换项目 / 改读取范围）变化后目录清单会被清空：
  // 按当前展开的路径重新拉一遍，否则树会永远停在「正在读取目录…」。
  // loadDirectory 对 ready / loading 的路径直接返回，所以展开折叠时不会重复发请求。
  useEffect(() => {
    void loadDirectory(".");
    for (const path of toggled) void loadDirectory(path);
  }, [loadDirectory, browseEpoch, toggled]);
  const matches = useMemo(() => {
    const needle = query.trim().toLowerCase();
    return needle === "" ? null : files.filter((path) => path.toLowerCase().includes(needle)).slice(0, maxMatches);
  }, [files, query]);

  const toggle = (path: string): void => {
    const next = new Set(toggled);
    if (!next.delete(path)) {
      next.add(path);
      void loadDirectory(path);
    }
    setToggled(next);
  };

  return (
    <div aria-label="文件树" className="flex min-h-0 flex-1 flex-col">
      <div className="shrink-0 p-2">
        <div className="relative">
          <Search className="pointer-events-none absolute top-1/2 left-2 size-3.5 -translate-y-1/2 text-fg-faint" aria-hidden="true" />
          <input
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            aria-label="筛选已浏览文件"
            placeholder="筛选已浏览文件"
            spellCheck={false}
            className={join(fieldLook, "h-7 pr-7 pl-7 text-xs")}
          />
          {query !== "" && (
            <button
              type="button"
              onClick={() => setQuery("")}
              aria-label="清除筛选"
              className="absolute top-1/2 right-1.5 -translate-y-1/2 text-fg-subtle hover:text-fg"
            >
              <X className="size-3.5" aria-hidden="true" />
            </button>
          )}
        </div>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto py-1">
        {root?.status !== "ready" || root.entries.length === 0 ? (
          <DirectoryStatus listing={root} />
        ) : matches !== null ? (
          <>
            {matches.length === 0 && <p className="px-3 py-2 text-[13px] text-fg-faint">没有匹配的文件。</p>}
            {matches.map((path) => (
              <button
                key={path}
                type="button"
                onClick={() => onOpen(path)}
                title={path}
                className={join(rowClass, "h-6 px-2 py-0.5 font-mono text-xs", active === path && "bg-hover")}
              >
                <FileGlyph path={path} className="size-4 shrink-0" />
                <span className="truncate">{path}</span>
              </button>
            ))}
            {matches.length === maxMatches && <p className="px-3 pt-2 text-xs text-fg-faint">只列出前 {maxMatches} 个匹配，请缩小范围。</p>}
          </>
        ) : (
          root.entries.map((node) => (
            <Branch key={node.path} node={node} depth={0} toggled={toggled}
              directories={directories} active={active} onToggle={toggle} onOpen={onOpen} />
          ))
        )}
      </div>
    </div>
  );
}
