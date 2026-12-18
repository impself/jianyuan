import { useMemo, useState } from "react";
import { ChevronDown, ChevronRight, FileCode, Folder, Search, X } from "lucide-react";

import { buildTree } from "../lib/fileTree";
import type { FileNode } from "../lib/fileTree";
import { fieldLook, join } from "./ui";

/** maxMatches 是筛选结果一次列出的上限，避免大仓库一次渲染上万行。 */
const maxMatches = 200;

const rowClass =
  "flex w-full items-center gap-1.5 py-[3px] pr-2 text-left text-xs transition-colors duration-100 hover:bg-ink-800 motion-reduce:transition-none";

interface BranchProps {
  node: FileNode;
  depth: number;
  toggled: ReadonlySet<string>;
  onToggle: (path: string) => void;
  onPick: (path: string) => void;
}

function Branch({ node, depth, toggled, onToggle, onPick }: BranchProps) {
  // 顶层目录默认展开，更深的目录默认收起；toggled 记录用户手动改过的那些。
  const open = (depth === 0) !== toggled.has(node.path);
  const indent = { paddingLeft: `${depth * 12 + 10}px` };
  if (node.isFile) {
    return (
      <button type="button" style={indent} onClick={() => onPick(node.path)} title={"在输入框里引用 @" + node.path} className={rowClass}>
        <FileCode className="size-3.5 shrink-0 text-paper-500" aria-hidden="true" />
        <span className="truncate font-mono text-paper-300">{node.name}</span>
      </button>
    );
  }
  return (
    <div>
      <button type="button" style={indent} onClick={() => onToggle(node.path)} aria-expanded={open} className={rowClass}>
        {open ? (
          <ChevronDown className="size-3.5 shrink-0 text-paper-500" aria-hidden="true" />
        ) : (
          <ChevronRight className="size-3.5 shrink-0 text-paper-500" aria-hidden="true" />
        )}
        <Folder className={join("size-3.5 shrink-0", open ? "text-brass-300" : "text-paper-500")} aria-hidden="true" />
        <span className="truncate text-paper-50">{node.name}</span>
      </button>
      {open &&
        node.children.map((child) => (
          <Branch key={child.path} node={child} depth={depth + 1} toggled={toggled} onToggle={onToggle} onPick={onPick} />
        ))}
    </div>
  );
}

interface Props {
  files: readonly string[];
  onPick: (path: string) => void;
}

/** FileTree 是只读文件树：点击文件只会把它引用进输入框，不会打开编辑器。 */
export function FileTree({ files, onPick }: Props) {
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
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="shrink-0 border-b border-ink-800 p-2">
        <div className="relative">
          <Search className="pointer-events-none absolute top-1/2 left-2 size-3.5 -translate-y-1/2 text-paper-500" aria-hidden="true" />
          <input
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            aria-label="筛选文件"
            placeholder="筛选文件"
            spellCheck={false}
            className={join(fieldLook, "h-7 bg-ink-850 pr-7 pl-7 text-xs")}
          />
          {query !== "" && (
            <button
              type="button"
              onClick={() => setQuery("")}
              aria-label="清除筛选"
              className="absolute top-1/2 right-1.5 -translate-y-1/2 text-paper-500 hover:text-paper-50"
            >
              <X className="size-3.5" aria-hidden="true" />
            </button>
          )}
        </div>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto py-1">
        {files.length === 0 ? (
          <p className="px-3 py-2 text-xs text-paper-500">当前版本清单里没有可读文件。</p>
        ) : matches !== null ? (
          <>
            {matches.length === 0 && <p className="px-3 py-2 text-xs text-paper-500">没有匹配的文件。</p>}
            {matches.map((path) => (
              <button key={path} type="button" onClick={() => onPick(path)} title={"在输入框里引用 @" + path} className={join(rowClass, "px-3 font-mono text-paper-300")}>
                <FileCode className="size-3.5 shrink-0 text-paper-500" aria-hidden="true" />
                <span className="truncate">{path}</span>
              </button>
            ))}
            {matches.length === maxMatches && (
              <p className="px-3 pt-2 text-[11px] text-paper-500">只列出前 {maxMatches} 个匹配，请缩小范围。</p>
            )}
          </>
        ) : (
          tree.map((node) => (
            <Branch key={node.path} node={node} depth={0} toggled={toggled} onToggle={toggle} onPick={onPick} />
          ))
        )}
      </div>
    </div>
  );
}
