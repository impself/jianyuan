/**
 * 审计领域的中文语义状态映射：后端枚举一律翻译成「中文徽章 + 图标 + 语义色」，
 * 绝不把 pending / confirmed / restricted_closed 这类原始枚举裸露给用户。
 * 未知取值统一回退为「待确认」并保留原值在 title 里，方便排查后端新增状态。
 */

export type Tone = "neutral" | "accent" | "ok" | "warn" | "bad";

export interface StatusMeta {
  /** 中文标签 */
  label: string;
  /** 语义色 */
  tone: Tone;
  /** lucide 图标名（由 StatusBadge 解析） */
  icon: string;
  /** 悬停解释 */
  hint?: string;
}

const fallback = (raw: string): StatusMeta => ({ label: "待确认", tone: "neutral", icon: "CircleDashed", hint: `未知状态：${raw}` });

function table(map: Record<string, StatusMeta>): (raw: string) => StatusMeta {
  return (raw) => map[raw] ?? fallback(raw);
}

/** 问题处置状态（disposition） */
export const dispositionMeta = table({
  pending: { label: "待裁决", tone: "warn", icon: "Clock", hint: "盲复核尚未给出结论，等待人工或自动裁决" },
  confirmed: { label: "已确认", tone: "bad", icon: "ShieldAlert", hint: "已确认为真实漏洞，可转 Coding 修复" },
  excluded: { label: "已排除", tone: "neutral", icon: "CircleSlash", hint: "经复核判定不成立" },
  fixing: { label: "修复中", tone: "accent", icon: "Wrench", hint: "已交接 Coding 工作台生成补丁" },
  verifying: { label: "验证中", tone: "accent", icon: "FlaskConical", hint: "补丁已提交，等待容器判据验证" },
  resolved: { label: "已解决", tone: "ok", icon: "CircleCheck", hint: "验收通过并已关单" },
  restricted_closed: { label: "受限关闭", tone: "warn", icon: "Lock", hint: "证据不足但风险不可忽略，单独统计，不计入已解决" },
});

/** 证据阶梯（E0–E4） */
export const evidenceMeta = table({
  E0: { label: "E0 待核验", tone: "neutral", icon: "CircleDashed", hint: "仅有静态信号，尚未经源码核验" },
  E1: { label: "E1 静态命中", tone: "warn", icon: "ScanSearch", hint: "静态规则命中，缺调用链证据" },
  E2: { label: "E2 源码核验", tone: "accent", icon: "FileSearch", hint: "已核验源码与污点链" },
  E3: { label: "E3 复现已证", tone: "ok", icon: "FlaskConical", hint: "容器内 PoC 已真实复现" },
  E4: { label: "E4 根因证实", tone: "ok", icon: "Award", hint: "补丁判据四步全通过，根因已证实" },
});

/** 严重度 */
export const severityMeta = table({
  critical: { label: "严重", tone: "bad", icon: "OctagonAlert" },
  high: { label: "高危", tone: "bad", icon: "TriangleAlert" },
  medium: { label: "中危", tone: "warn", icon: "AlertTriangle" },
  low: { label: "低危", tone: "neutral", icon: "Info" },
  info: { label: "提示", tone: "neutral", icon: "Info" },
});

/** 变更性质 */
export const changeKindMeta = table({
  new: { label: "新增", tone: "bad", icon: "Sparkles" },
  existing: { label: "存量", tone: "warn", icon: "History" },
  variant: { label: "变体", tone: "accent", icon: "GitBranchPlus" },
  unknown: { label: "未判定", tone: "neutral", icon: "CircleDashed" },
});

/** 有效性 */
export const validityMeta = table({
  valid: { label: "有效", tone: "ok", icon: "CircleCheck" },
  needs_recheck: { label: "待复核", tone: "warn", icon: "CircleHelp", hint: "源码核验未通过，须先复核位置与文件哈希" },
  invalid: { label: "无效", tone: "neutral", icon: "CircleSlash" },
  uncertain: { label: "存疑", tone: "warn", icon: "CircleHelp" },
});

/** 盲复核轮次结论 */
export const verdictMeta = table({
  support: { label: "支持", tone: "ok", icon: "ThumbsUp" },
  reject: { label: "证伪", tone: "bad", icon: "ThumbsDown" },
  abstain: { label: "存疑", tone: "warn", icon: "CircleHelp" },
  insufficient: { label: "材料不足", tone: "warn", icon: "CircleHelp" },
});

/** 审计任务运行状态 */
export const taskStateMeta = table({
  queued: { label: "排队中", tone: "neutral", icon: "Clock" },
  running: { label: "运行中", tone: "accent", icon: "Loader" },
  paused: { label: "已暂停", tone: "warn", icon: "Pause" },
  partial: { label: "部分完成", tone: "warn", icon: "CircleHelp", hint: "存在跳过、缺验证材料或失败工作项，可补料继续" },
  done: { label: "已完成", tone: "ok", icon: "CircleCheck" },
  completed: { label: "已完成", tone: "ok", icon: "CircleCheck" },
  failed: { label: "失败", tone: "bad", icon: "TriangleAlert" },
  cancelled: { label: "已取消", tone: "neutral", icon: "CircleSlash" },
});

/** 补丁判据结果 */
export const patchProofMeta = table({
  proved: { label: "判据通过", tone: "ok", icon: "Award" },
  repro_only: { label: "仅复现", tone: "warn", icon: "FlaskConical" },
  blocked: { label: "被阻断", tone: "warn", icon: "Lock" },
  failed: { label: "失败", tone: "bad", icon: "TriangleAlert" },
  rejected: { label: "已驳回", tone: "bad", icon: "CircleSlash" },
});

/** 工作项状态（兼容后端 queued/completed 与历史 pending/done） */
export const workItemStateMeta = table({
  queued: { label: "排队中", tone: "neutral", icon: "Clock" },
  pending: { label: "待处理", tone: "neutral", icon: "Clock" },
  running: { label: "狩猎中", tone: "accent", icon: "Loader" },
  completed: { label: "已完成", tone: "ok", icon: "CircleCheck" },
  done: { label: "已完成", tone: "ok", icon: "CircleCheck" },
  skipped: { label: "已跳过", tone: "neutral", icon: "CircleSlash" },
  failed: { label: "失败", tone: "bad", icon: "TriangleAlert" },
});

/** 审计场景 */
export const sceneMeta: Record<string, string> = {
  audit_full: "全项目审计",
  audit_change: "变更审计",
  audit_business: "业务专项",
  audit_recheck: "历史复查",
};

/** A/B/C 风险档位 */
export const tierMeta = table({
  A: { label: "A 档 · 高危", tone: "bad", icon: "Flame" },
  B: { label: "B 档 · 中危", tone: "warn", icon: "AlertTriangle" },
  C: { label: "C 档 · 常规", tone: "neutral", icon: "CircleDashed" },
});

/** Worktree 审批任务状态（后端只会列出 waiting_approval 与 shelved，其余取值仅作兜底） */
export const worktreeStateMeta = table({
  waiting_approval: { label: "待审批", tone: "accent", icon: "FileDiff", hint: "持有写锁，等待你逐 Hunk 审批" },
  shelved: { label: "已暂存", tone: "warn", icon: "Archive", hint: "草案已打包暂存并释放写锁" },
  running: { label: "生成中", tone: "accent", icon: "Loader" },
  completed: { label: "已完成", tone: "ok", icon: "CircleCheck" },
  partial: { label: "部分完成", tone: "warn", icon: "CircleHelp" },
  failed: { label: "失败", tone: "bad", icon: "TriangleAlert" },
  cancelled: { label: "已取消", tone: "neutral", icon: "CircleSlash" },
});

/** 分级评审档位：改动风险分级决定评审深度 */
export const reviewTierMeta = table({
  tier1: { label: "一档 · 免 AI 评审", tone: "ok", icon: "ShieldCheck", hint: "小而确定性的改动，只跑确定性检查" },
  tier2: { label: "二档 · 轻量评审", tone: "warn", icon: "ShieldHalf", hint: "中等风险，交由轻量 AI 评审" },
  tier3: { label: "三档 · 完整评审", tone: "bad", icon: "ShieldAlert", hint: "高风险改动，交由完整 AI 评审" },
});

/** 实际执行的评审深度 */
export const reviewDepthMeta = table({
  none: { label: "未跑 AI 评审", tone: "neutral", icon: "CircleDashed" },
  lightweight: { label: "轻量评审", tone: "accent", icon: "Sparkles" },
  full: { label: "完整评审", tone: "accent", icon: "Sparkles" },
});

/** 评审结论 */
export const reviewVerdictMeta = table({
  approve: { label: "评审通过", tone: "ok", icon: "ThumbsUp" },
  warn: { label: "有告警", tone: "warn", icon: "AlertTriangle" },
  request_changes: { label: "要求修改", tone: "bad", icon: "ThumbsDown" },
});

/** 高风险改动触发类别 */
export const riskCategoryMeta = table({
  auth: { label: "认证鉴权", tone: "bad", icon: "KeyRound" },
  crypto: { label: "密码学", tone: "bad", icon: "ShieldCheck" },
  payment: { label: "支付资金", tone: "bad", icon: "CreditCard" },
  sql: { label: "SQL 拼接", tone: "bad", icon: "Database" },
  cmd_exec: { label: "命令执行", tone: "bad", icon: "Terminal" },
  memory_unsafe: { label: "内存安全", tone: "bad", icon: "Cpu" },
});

/**
 * Semgrep 旁路跳过原因：已知枚举翻成中文；
 * 未知取值原样保留（多半是容器运行器的报错文本，翻译反而会丢信息）。
 */
export function semgrepSkipLabel(reason: string): string {
  switch (reason) {
    case "semgrep_disabled":
      return "未启用";
    case "container_runtime_unavailable":
      return "无容器运行时";
    default:
      return reason;
  }
}
