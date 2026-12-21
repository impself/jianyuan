/**
 * 隐私脱敏模式下的文本遮罩工具：用于在截图分享或录屏时隐藏本机绝对路径、用户名与常见密钥片段。
 */

const secretPatterns: readonly RegExp[] = [
  /\b(?:sk|pk|ghp|gho|glpat|xoxb|xoxp|AKIA)[-_A-Za-z0-9]{12,}\b/g,
  /Bearer\s+[A-Za-z0-9._\-]{16,}/gi,
];

/** redactPath 隐藏本机绝对路径前缀，保留末两级目录与文件名便于排障定位。 */
export function redactPath(path: string, enabled: boolean): string {
  if (!enabled || path === "") {
    return path;
  }
  const normalized = path.replaceAll("\\", "/");
  const isWindowsAbs = /^[A-Za-z]:\//.test(normalized);
  const isPosixAbs = normalized.startsWith("/");
  if (!isWindowsAbs && !isPosixAbs) {
    return path;
  }
  const parts = normalized.split("/").filter(Boolean);
  if (parts.length <= 2) {
    return isWindowsAbs ? "<drive>/…" : "/…";
  }
  return `…/${parts.slice(-2).join("/")}`;
}

/** redactText 在脱敏模式下遮罩常见密钥前缀与 Bearer Token。 */
export function redactText(text: string, enabled: boolean): string {
  if (!enabled || text === "") {
    return text;
  }
  let output = text;
  for (const pattern of secretPatterns) {
    output = output.replace(pattern, (match) => {
      if (match.toLowerCase().startsWith("bearer ")) {
        return "Bearer ••••••";
      }
      return `${match.slice(0, 4)}••••••`;
    });
  }
  return output;
}
