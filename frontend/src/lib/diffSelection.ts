import type { DiffFileView } from "../../bindings/yuanjian/internal/app";
import type { Hunk } from "../../bindings/yuanjian/internal/gitws";

export interface GroupedHunks {
  feature: Hunk[];
  cleanup: Hunk[];
}

export interface DiffErrorInfo {
  kind: "conflict" | "hash" | "lease" | "generic";
  message: string;
}

/** 按 feature（功能修改）与 cleanup（伴随清理）拆开全部 Hunk，保持各自独立勾选。 */
export function groupHunks(files: readonly DiffFileView[]): GroupedHunks {
  const feature: Hunk[] = [];
  const cleanup: Hunk[] = [];
  for (const file of files) {
    for (const hunk of file.hunks ?? []) {
      if (hunk.group === "cleanup") {
        cleanup.push(hunk);
      } else {
        feature.push(hunk);
      }
    }
  }
  return { feature, cleanup };
}

export function collectAllHunkIDs(files: readonly DiffFileView[]): string[] {
  const ids: string[] = [];
  for (const file of files) {
    for (const hunk of file.hunks ?? []) {
      ids.push(hunk.id);
    }
  }
  return ids;
}

export function toggleHunkSelection(selected: readonly string[], id: string, checked: boolean): string[] {
  const next = new Set(selected);
  if (checked) {
    next.add(id);
  } else {
    next.delete(id);
  }
  return [...next];
}

export function toggleGroupSelection(selected: readonly string[], hunks: readonly Hunk[], checked: boolean): string[] {
  const next = new Set(selected);
  for (const hunk of hunks) {
    if (checked) {
      next.add(hunk.id);
    } else {
      next.delete(hunk.id);
    }
  }
  return [...next];
}

const extensionLanguage: ReadonlyMap<string, string> = new Map([
  ["go", "go"],
  ["ts", "typescript"],
  ["tsx", "typescript"],
  ["js", "javascript"],
  ["jsx", "javascript"],
  ["mjs", "javascript"],
  ["cjs", "javascript"],
  ["py", "python"],
  ["c", "c"],
  ["h", "c"],
  ["cc", "cpp"],
  ["cpp", "cpp"],
  ["cxx", "cpp"],
  ["hpp", "cpp"],
  ["java", "java"],
  ["json", "json"],
  ["md", "markdown"],
  ["yaml", "yaml"],
  ["yml", "yaml"],
  ["sql", "sql"],
  ["html", "html"],
  ["htm", "html"],
  ["css", "css"],
  ["xml", "xml"],
  ["sh", "shell"],
  ["ps1", "powershell"],
  ["toml", "ini"],
]);

export function monacoLanguage(path: string): string {
  const name = path.split("/").at(-1) ?? path;
  const dot = name.lastIndexOf(".");
  if (dot < 0) return "plaintext";
  const ext = name.slice(dot + 1).toLowerCase();
  return extensionLanguage.get(ext) ?? "plaintext";
}

/** 识别后端防冲突、选区哈希失效与写锁占用错误，给出清晰中文处置指引。 */
export function classifyDiffError(raw: string): DiffErrorInfo {
  const lower = raw.toLowerCase();
  if (lower.includes("base file modified")) {
    return {
      kind: "conflict",
      message: "检测到原文件在审批期间已被修改，已中止落盘并完整保留你的原文件与 Worktree 草案。",
    };
  }
  if (lower.includes("base revision changed")) {
    return {
      kind: "conflict",
      message: "草案暂存期间项目基线版本已变化，已拒绝自动恢复并保持草案为暂存状态，请先核对新基线。",
    };
  }
  if (lower.includes("worktree preview changed")) {
    return {
      kind: "hash",
      message: "候选改动已更新，请刷新预览并重新核对选区。",
    };
  }
  if (lower.includes("selection hash mismatch")) {
    return {
      kind: "hash",
      message: "勾选内容已发生变化，旧审批摘要已失效。请重新核对勾选并等待选区摘要更新后再应用。",
    };
  }
  if (lower.includes("worktree lease is already held")) {
    return {
      kind: "lease",
      message: "当前项目已有其他任务持有独占写锁，请先审批或点击「保存草案并释放写锁」后再继续。",
    };
  }
  return { kind: "generic", message: raw };
}
