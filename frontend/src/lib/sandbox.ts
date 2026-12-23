import type { RuntimeInfo } from "../../bindings/yuanjian/internal/sandbox";

export interface ContainerBadge {
  ready: boolean;
  label: string;
  /** 窄顶栏用的短标签：只留运行时名，就绪与否交给图标与颜色表达。 */
  short: string;
  hint: string;
}

/** 格式化顶部与终端抽屉的容器状态徽章（Docker/Podman 就绪 或 容器未启用）。 */
export function formatContainerBadge(info: RuntimeInfo | null): ContainerBadge {
  if (info === null || info.backend === "none" || info.backend === "") {
    return {
      ready: false,
      label: "容器未启用",
      short: "容器",
      hint: info?.reason ? `容器不可用：${info.reason}（保留只读审计与 Worktree 编辑）` : "正在探测 Docker / Podman 运行时…",
    };
  }
  const name = info.backend === "docker" ? "Docker" : info.backend === "podman" ? "Podman" : info.backend;
  const label = info.version ? `${name} ${info.version} 就绪` : `${name} 就绪`;
  return {
    ready: true,
    label,
    short: name,
    hint: `容器隔离后端：${label}（${info.binary}）`,
  };
}

export function executionStatusTone(status: string): "ok" | "warn" | "bad" | "accent" | "neutral" {
  switch (status) {
    case "passed":
      return "ok";
    case "blocked":
    case "timeout":
      return "warn";
    case "failed":
      return "bad";
    case "running":
      return "accent";
    default:
      return "neutral";
  }
}

export function executionStatusLabel(status: string): string {
  switch (status) {
    case "passed":
      return "通过";
    case "failed":
      return "失败";
    case "blocked":
      return "已阻止";
    case "timeout":
      return "超时";
    case "running":
      return "运行中";
    case "unknown":
      return "未知";
    default:
      return status;
  }
}

/** xterm.js 需要 CRLF 才能让每行回到第 0 列；已为 CRLF 的行不会重复插入 \r。 */
export function normalizeTerminalNewlines(text: string): string {
  return text.replace(/\r?\n/g, "\r\n");
}
