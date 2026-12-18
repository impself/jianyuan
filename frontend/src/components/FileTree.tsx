import { useMemo, useState } from "react";
import { ChevronDown, ChevronRight, Folder, Search, X } from "lucide-react";

import { buildTree } from "../lib/fileTree";
import type { FileNode } from "../lib/fileTree";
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
  active: string | null;
  onToggle: (path: string) => void;
  onOpen: (path: string) => void;
}

function Branch({ node, depth, toggled, active, onToggle, onOpen }: BranchProps) {
  // 顶层目录默认展开，更深的目录默认收起；toggled 记录用户手动改过的那些。
  const open = (depth === 0) !== toggled.has(node.path);
  const indent = { paddingLeft: `${depth * 12 + 8}px` };
  if (node.isFile) {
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
  return (
    <div>
      <button type="button" style={indent} onClick={() => onToggle(node.path)} aria-expanded={open} className={join(rowClass, "h-6 py-0.5")}>
        {open ? (
          <ChevronDown className="size-4 shrink-0 text-fg-faint" aria-hidden="true" />
        ) : (
          <ChevronRight className="size-4 shrink-0 text-fg-faint" aria-hidden="true" />
        )}
        <Folder className={join("size-4 shrink-0", open ? "text-brass-300" : "text-fg-subtle")} aria-hidden="true" />
        <span className="truncate">{node.name}</span>
      </button>
      {open &&
        node.children.map((child) => (
          <Branch key={child.path} node={child} depth={depth + 1} toggled={toggled} active={active} onToggle={onToggle} onOpen={onOpen} />
        ))}
    </div>
  );
}

interface Props {
  files: readonly string[];
  /** active 是当前打开的文件，在树里标出来；没有打开任何文件时是 null。 */
  active: string | null;
  onOpen: (path: string) => void;
}

/** FileTree 是只读文件树：点击文件在工作区里打开它，不会打开编辑器，也不会改动任何文件。 */
export function FileTree({ files, active, onOpen }: Props) {
  const tree = useMemo(() => buildTree(files), [files]);
  const [toggled, setToggled] = useState<ReadonlySet<string>>(() => new Set());
  const [query, setQuery] = useState("");
  const matches = useMemo(() => {
    const needle = query.trim().toLowerCase();
    return needle === "" ? null : files.filter((path) => path.toLowerCase().includes(needle)).slice(0, maxMatches);
  }, [files, query]);

  const toggle = (path: string): void => {
    setToggled((current) => {
      const next = new Set(current);
      if (!next.delete(path)) {
        next.add(path);
      }
      return next;
    });
  };

  return (
    <div aria-label="文件树" className="flex min-h-0 flex-1 flex-col">
      <div className="shrink-0 p-2">
        <div className="relative">
          <Search className="pointer-events-none absolute top-1/2 left-2 size-3.5 -translate-y-1/2 text-fg-faint" aria-hidden="true" />
          <input
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            aria-label="筛选文件"
            placeholder="筛选文件"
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
        {files.length === 0 ? (
          <p className="px-3 py-2 text-[13px] text-fg-faint">当前版本清单里没有可读文件。</p>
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
          tree.map((node) => (
            <Branch key={node.path} node={node} depth={0} toggled={toggled} active={active} onToggle={toggle} onOpen={onOpen} />
          ))
        )}
      </div>
    </div>
  );
}
