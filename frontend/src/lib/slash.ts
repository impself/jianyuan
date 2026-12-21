export interface SlashCommandItem {
  id: string;
  trigger: string;
  label: string;
  description: string;
  /** prompt：填充到输入框的模板；action：直接触发工作台动作（如打开设置/切换模式）。 */
  kind: "prompt" | "action";
  template?: string;
}

export interface SlashQuery {
  start: number;
  query: string;
}

/**
 * slashQuery 识别行首或空白后正在输入的 `/命令` 片段，用于控制台补全。
 */
export function slashQuery(text: string, caret: number): SlashQuery | null {
  const before = text.slice(0, caret);
  const match = /(?:^|\s)(\/[^\s/]*)$/.exec(before);
  if (match === null || match[1] === undefined) {
    return null;
  }
  const token = match[1];
  const start = before.length - token.length;
  return { start, query: token.slice(1) };
}

/** filterSlashCommands 按命令名与说明筛选候选列表。 */
export function filterSlashCommands(items: readonly SlashCommandItem[], query: string): SlashCommandItem[] {
  const needle = query.trim().toLowerCase();
  if (needle === "") {
    return [...items];
  }
  return items.filter(
    (item) =>
      item.trigger.toLowerCase().includes(needle) ||
      item.label.toLowerCase().includes(needle) ||
      item.description.toLowerCase().includes(needle),
  );
}

/** 工作台内置的只读会话快捷命令与模板（严禁虚构不存在的后端 Skill）。 */
export function builtinSlashCommands(mode: "coding" | "audit"): readonly SlashCommandItem[] {
  if (mode === "audit") {
    return [
      { id: "audit-inputs", trigger: "/inputs", label: "梳理外部输入入口", description: "定位 HTTP/CLI/文件/IPC 外部输入点", kind: "prompt", template: "梳理这个项目所有处理外部输入的入口位置，并标注对应文件路径与行号。" },
      { id: "audit-auth", trigger: "/auth", label: "审查认证与权限", description: "核查身份认证、会话与越权校验", kind: "prompt", template: "审查身份认证、令牌校验与权限边界实现，列出可疑路径与依据。" },
      { id: "audit-exec", trigger: "/exec", label: "查找命令与 SQL 拼接", description: "排查命令执行、SQL/路径逃逸风险", kind: "prompt", template: "查找项目中存在命令执行、SQL 拼接或文件路径拼接的位置，说明防护是否到位。" },
      { id: "switch-coding", trigger: "/coding", label: "切换到编码工作台", description: "零开销切换到独立编码会话", kind: "action" },
      { id: "open-settings", trigger: "/settings", label: "打开设置", description: "配置模型、密钥与查看真实用量", kind: "action" },
    ];
  }
  return [
    { id: "code-overview", trigger: "/overview", label: "概览仓库结构", description: "总结目录职责、入口与核心模块", kind: "prompt", template: "概览这个项目的目录结构、入口点与各核心模块的职责。" },
    { id: "code-deps", trigger: "/deps", label: "梳理主要依赖", description: "汇总运行期依赖与关键版本", kind: "prompt", template: "这个项目使用了哪些主要依赖？说明各自承担的角色。" },
    { id: "code-tests", trigger: "/tests", label: "识别测试缺口", description: "分析最值得补充测试的高风险模块", kind: "prompt", template: "结合当前文件清单与实现，列出最值得优先补充测试的模块及原因。" },
    { id: "switch-audit", trigger: "/audit", label: "切换到审计工作台", description: "零开销切换到独立安全审计会话", kind: "action" },
    { id: "open-settings", trigger: "/settings", label: "打开设置", description: "配置模型、密钥与查看真实用量", kind: "action" },
  ];
}
