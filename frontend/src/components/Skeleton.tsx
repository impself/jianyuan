import { join } from "./ui";

/** Skeleton 是低噪音的骨架占位块，遵循 1px 极简表面层级与 reduced-motion。 */
export function Skeleton({ className }: { className?: string }) {
  return <div aria-hidden="true" className={join("animate-pulse rounded-[4px] bg-hover motion-reduce:animate-none", className)} />;
}

/** WorkbenchSkeleton 在应用启动阶段替代单行裸文本，保持四区结构稳定无 CLS。 */
export function WorkbenchSkeleton() {
  return (
    <div role="status" aria-label="正在加载工作台" className="mx-auto flex h-full max-w-3xl flex-col gap-5 px-6 py-8">
      <div className="space-y-2">
        <Skeleton className="h-6 w-32" />
        <Skeleton className="h-4 w-80 max-w-full" />
      </div>
      <div className="space-y-3 rounded-[6px] border border-line bg-card p-4">
        <Skeleton className="h-8 w-36" />
        <Skeleton className="h-8 w-full" />
      </div>
      <div className="space-y-2.5 rounded-[6px] border border-line p-4">
        <Skeleton className="h-4 w-24" />
        <Skeleton className="h-4 w-full" />
        <Skeleton className="h-4 w-5/6" />
        <Skeleton className="h-4 w-2/3" />
      </div>
    </div>
  );
}

/** CodePreviewSkeleton 在读取源码预览时占位，保持行号网格对齐。 */
export function CodePreviewSkeleton() {
  const widths = ["w-1/3", "w-2/3", "w-1/2", "w-5/6", "w-3/5", "w-3/4", "w-2/5", "w-4/5", "w-1/2", "w-2/3"];
  return (
    <div role="status" aria-label="正在读取文件" className="space-y-2 px-3 py-2">
      {widths.map((width, index) => (
        <div key={index} className="grid grid-cols-[3.5rem_minmax(0,1fr)] items-center gap-3">
          <Skeleton className="ml-auto h-3.5 w-6" />
          <Skeleton className={join("h-3.5", width)} />
        </div>
      ))}
    </div>
  );
}
