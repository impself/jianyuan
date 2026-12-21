import { AlertTriangle, Check, ShieldAlert, X } from "lucide-react";

import { Button, Chip, join } from "./ui";

export interface ApprovalRequest {
  id: string;
  title: string;
  kind: "write" | "command" | "patch";
  scope: string;
  command?: string;
  diffSummary?: string;
  state: "pending" | "approved" | "denied";
}

const kindLabel: Record<ApprovalRequest["kind"], string> = {
  write: "文件写入",
  command: "命令执行",
  patch: "补丁合入",
};

interface Props {
  request: ApprovalRequest;
  onApprove?: (id: string) => void;
  onDeny?: (id: string) => void;
  onInspect?: (id: string) => void;
}

/**
 * ApprovalCard 参照 shadcn/ui AI Elements 的 Confirmation（Item + Button）设计模式。
 * 供阶段 2/3 接入真实审批闸门事件时直接渲染，不展示虚假数据。
 */
export function ApprovalCard({ request, onApprove, onDeny, onInspect }: Props) {
  const pending = request.state === "pending";
  return (
    <section
      role={pending ? "alertdialog" : "status"}
      aria-label={`人工审批：${request.title}`}
      className={join(
        "rounded-[6px] border px-3 py-2.5 text-[13px]",
        pending ? "border-warn/40 bg-warn-soft" : request.state === "approved" ? "border-ok/30 bg-ok-soft" : "border-bad/35 bg-bad-soft",
      )}
    >
      <div className="flex flex-wrap items-center gap-2">
        {pending ? (
          <ShieldAlert className="size-4 shrink-0 text-warn" aria-hidden="true" />
        ) : request.state === "approved" ? (
          <Check className="size-4 shrink-0 text-ok" aria-hidden="true" />
        ) : (
          <AlertTriangle className="size-4 shrink-0 text-bad" aria-hidden="true" />
        )}
        <span className="font-medium text-fg">{request.title}</span>
        <Chip tone={pending ? "warn" : request.state === "approved" ? "ok" : "bad"}>{kindLabel[request.kind]}</Chip>
        <span className="ml-auto text-xs text-fg-subtle">
          {pending ? "等待人工确认" : request.state === "approved" ? "已批准" : "已拒绝"}
        </span>
      </div>
      <div className="mt-2 space-y-1.5 text-xs text-fg-subtle">
        <p className="truncate font-mono">影响范围：{request.scope}</p>
        {request.command !== undefined && (
          <pre className="overflow-x-auto rounded-[4px] border border-line bg-side px-2.5 py-1.5 font-mono text-[12px] text-fg">
            {request.command}
          </pre>
        )}
        {request.diffSummary !== undefined && <p className="font-mono text-fg-subtle">Diff 摘要：{request.diffSummary}</p>}
      </div>
      {pending && (
        <div className="mt-2.5 flex flex-wrap items-center gap-2">
          <Button variant="primary" size="small" onClick={() => onApprove?.(request.id)}>
            <Check className="size-3.5" aria-hidden="true" />
            批准执行
          </Button>
          <Button variant="danger" size="small" onClick={() => onDeny?.(request.id)}>
            <X className="size-3.5" aria-hidden="true" />
            拒绝
          </Button>
          {onInspect !== undefined && (
            <Button variant="ghost" size="small" onClick={() => onInspect(request.id)}>
              在检查器查看
            </Button>
          )}
        </div>
      )}
    </section>
  );
}
