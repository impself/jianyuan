import { useState } from "react";
import { PanelLeftClose, PanelLeftOpen } from "lucide-react";

import { ChatPanel } from "../components/ChatPanel";
import { FileTree } from "../components/FileTree";
import { Button } from "../components/ui";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

/** CodingView 是编码工作台：左侧可折叠的只读文件树，中间是流式对话。源码查看与 Diff 审批留给阶段 2。 */
export function CodingView() {
  const files = useWorkspaceStore((store) => store.files);
  const projectID = useWorkspaceStore((store) => store.project?.ProjectID);
  const appendMention = useWorkspaceStore((store) => store.appendMention);
  const [treeOpen, setTreeOpen] = useState(true);
  return (
    <div className="flex h-full">
      <aside aria-label="只读文件树" className="flex w-64 shrink-0 flex-col border-r border-ink-800 bg-ink-900">
        {treeOpen ? (
          <>
            <div className="flex h-11 shrink-0 items-center gap-2 border-b border-ink-800 px-2">
              <span className="pl-1 text-xs font-semibold">文件</span>
              <span className="font-mono text-[11px] text-paper-500">{files.length}</span>
              <Button variant="ghost" size="icon" className="ml-auto" onClick={() => setTreeOpen(false)} aria-label="收起文件树" title="收起文件树">
                <PanelLeftClose className="size-4" />
              </Button>
            </div>
            {/* 换了项目就换一棵树：上一个项目的折叠状态与筛选词不该带过来。 */}
            <FileTree key={projectID ?? "none"} files={files} onPick={(path) => appendMention("coding", path)} />
          </>
        ) : (
          <Button variant="ghost" size="icon" className="mt-1.5 self-center" onClick={() => setTreeOpen(true)} aria-label="展开文件树" title="展开文件树">
            <PanelLeftOpen className="size-4" />
          </Button>
        )}
      </aside>
      <div className="min-w-0 flex-1">
        <ChatPanel mode="coding" />
      </div>
    </div>
  );
}
