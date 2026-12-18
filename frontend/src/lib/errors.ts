/** describeError 把后端或运行时抛出的错误转成可以显示的文案。 */
export function describeError(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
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
};

/** failureLabel 把一条失败事件里的错误码翻译成中文。 */
export function failureLabel(code: string): string {
  return failureText[code] ?? code;
}

/** 把后端返回的工具拒绝/失败稳定原因转成可读中文。 */
export function toolReasonLabel(reason: string): string {
  const lower = reason.toLowerCase();
  if (lower.includes("registered root has changed")) return "项目根目录已变更，请重新打开项目";
  if (lower.includes("not match the selected revision")) return "文件与当前版本快照不一致，请重新扫描版本";
  if (lower.includes("path denied")) return "路径不在允许范围或属于禁读文件";
  if (lower.includes("binary file")) return "二进制文件不支持读取";
  if (lower.includes("file too large")) return "文件超过单次读取大小上限";
  if (lower.includes("does not exist") || lower.includes("not exist")) return "文件或目录不存在";
  if (lower.includes("permission denied")) return "没有读取权限";
  return reason || "已被工作区规则拒绝";
}
