/** describeError 把后端或运行时抛出的错误转成可以显示的文案；后端没给原因时也要说人话。 */
export function describeError(error: unknown): string {
  const text = error instanceof Error ? error.message : String(error);
  return text.trim() === "" ? "后端未返回原因" : text;
}

/** 后端失败阶段与错误码的中文说明；没有登记的代码原样显示。 */
const failureText: Record<string, string> = {
  revision_read_failed: "读取版本清单失败",
  proxy_register_failed: "模型代理登记失败",
  runner_start_failed: "pi-runner 启动失败",
  prompt_failed: "模型请求失败",
  prompt_timeout: "模型请求超时",
  runner_exited: "pi-runner 异常退出",
  runner_shutdown_failed: "pi-runner 退出异常",
  event_write_failed: "事件写入失败",
  MODEL_HTTP_429: "模型供应商限流（HTTP 429）",
  MODEL_ERROR: "模型请求出错",
};

/** failureLabel 把一条失败事件里的错误码翻译成中文。 */
export function failureLabel(code: string): string {
  return failureText[code] ?? code;
}

/** SendPrompt 的已知拒绝原因 → 中文。密钥缺失最常见，单独给出可以照做的指引。 */
const sendFailures: readonly (readonly [RegExp, string])[] = [
  [/configure a key/, "还没有可用的模型或密钥，请先到「设置」页配置。"],
  [/already has an active prompt/, "这个会话还有进行中的提问，请等它结束或先停止。"],
  [/session has active or pending tasks/, "该会话仍有进行中或待审批的任务，请先停止或处理审批。"],
  [/session is archived/, "该会话已归档，请新建或切换到其他会话。"],
  [/chat is closed/, "应用正在关闭，暂时不能发送提问。"],
  [/prompt is empty/, "提问内容不能为空。"],
];

/** sendFailure 把发送被拒的原因换成中文；没登记的原因带上原文，方便排查。 */
export function sendFailure(error: unknown): string {
  const text = describeError(error);
  for (const [pattern, label] of sendFailures) {
    if (pattern.test(text)) {
      return label;
    }
  }
  return "发送失败：" + text;
}

/** 工具被拒绝的稳定代码（与 Go 端 toolRefusals 表一一对应）→ 中文。 */
const toolReasonText: Record<string, string> = {
  path_denied: "路径不在允许范围或属于禁读文件",
  root_changed: "项目根目录已变更，请重新打开项目",
  revision_mismatch: "文件与当前版本快照不一致，请重新扫描版本",
  not_a_file: "不是可读取的文件",
  not_found: "文件或目录不存在",
  binary_file: "二进制文件不支持读取",
  too_large: "文件超过单次读取大小上限",
  permission_denied: "没有读取权限",
  cancelled: "读取已取消",
  bad_arguments: "参数不正确",
  unavailable: "工作区暂时不可用",
};

/** toolReasonLabel 把工具拒绝原因的代码翻译成中文。 */
export function toolReasonLabel(reason: string): string {
  return toolReasonText[reason] ?? (reason === "" ? "已被工作区规则拒绝" : reason);
}

/** 一轮问答的结束原因 → 中文：界面上不该出现 max_turns 这样的内部词。 */
const finishText: Record<string, string> = {
  end_turn: "已完成",
  max_turns: "已达到单次提问的步数上限",
  max_tokens: "已达到单次回答的长度上限",
  error: "模型出错",
  aborted: "被中止",
  cancelled: "已取消",
  interrupted: "应用上次退出时这个问题还没答完",
};

/** finishLabel 把结束原因翻译成中文；没有记录结束原因时说明不知道原因。 */
export function finishLabel(reason: string): string {
  return finishText[reason] ?? "原因未知";
}
