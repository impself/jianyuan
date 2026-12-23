import type { PatchProofSpec } from "../../bindings/yuanjian/internal/audit";

function formatParseError(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function readStringRecord(value: unknown, label: string): { files: Record<string, string> | null; error: string | null } {
  if (!isRecord(value)) {
    return { files: null, error: `${label} 必须为 {"相对路径": "修复后全文"} 对象` };
  }
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(value)) {
    if (typeof v !== "string" || k.trim() === "") {
      return { files: null, error: `${label} 条目 ${k} 必须是有效的字符串内容` };
    }
    out[k.trim()] = v;
  }
  return { files: Object.keys(out).length > 0 ? out : null, error: null };
}

function readOptionalStringArray(value: unknown, label: string): { list: string[] | null; error: string | null } {
  if (value === undefined || value === null) return { list: null, error: null };
  if (!Array.isArray(value)) return { list: null, error: `${label} 必须为字符串数组` };
  const out: string[] = [];
  for (const item of value) {
    if (typeof item !== "string" || item.trim() === "") {
      return { list: null, error: `${label} 中的每一项必须为非空字符串` };
    }
    out.push(item);
  }
  return { list: out.length > 0 ? out : null, error: null };
}

export function parsePatchFilesJSON(raw: string): { files: Record<string, string> | null; error: string | null } {
  const trimmed = raw.trim();
  if (trimmed === "") return { files: null, error: null };
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch (err) {
    return { files: null, error: "补丁文件 JSON 解析失败：" + formatParseError(err) };
  }
  return readStringRecord(parsed, "补丁文件 JSON");
}

/** 支持单/双引号与反斜杠转义的轻量命令行切分（防止 `-c "print('a b')"` 被空格误拆）。 */
export function splitShellArgs(raw: string): string[] {
  const args: string[] = [];
  let cur = "";
  let quote: "'" | '"' | null = null;
  let inToken = false;
  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i];
    if (ch === undefined) break;
    if (quote !== null) {
      if (ch === "\\" && quote === '"' && i + 1 < raw.length) {
        cur += raw[++i];
      } else if (ch === quote) {
        quote = null;
      } else {
        cur += ch;
      }
      inToken = true;
      continue;
    }
    if (ch === "'" || ch === '"') {
      quote = ch;
      inToken = true;
    } else if (/\s/.test(ch)) {
      if (inToken) {
        args.push(cur);
        cur = "";
        inToken = false;
      }
    } else {
      cur += ch;
      inToken = true;
    }
  }
  if (inToken) args.push(cur);
  return args;
}

export function parsePatchProofSpecsJSON(raw: string): { specs: Record<string, PatchProofSpec> | null; error: string | null } {
  const trimmed = raw.trim();
  if (trimmed === "") return { specs: null, error: null };
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch (err) {
    return { specs: null, error: "阶段 4 验证材料 JSON 解析失败：" + formatParseError(err) };
  }
  if (!isRecord(parsed)) {
    return { specs: null, error: '阶段 4 验证材料 JSON 必须为 {"occurrence_id": { ... }} 对象' };
  }
  const out: Record<string, PatchProofSpec> = {};
  for (const [rawKey, entry] of Object.entries(parsed)) {
    const key = rawKey.trim();
    if (key === "") {
      return { specs: null, error: "阶段 4 验证材料的 occurrence_id 键不能为空" };
    }
    if (key === "*") {
      return { specs: null, error: '禁止使用通配符 "*"，请将每份验证材料精确绑定到具体 occurrence_id' };
    }
    if (!isRecord(entry)) {
      return { specs: null, error: `问题 ${key} 的验证材料必须为 JSON 对象` };
    }
    const occField = typeof entry.OccurrenceID === "string" ? entry.OccurrenceID.trim() : "";
    if (occField !== "" && occField !== key) {
      return { specs: null, error: `问题 ${key} 的 OccurrenceID (${occField}) 与对象键不一致` };
    }
    const pocCmd = readOptionalStringArray(entry.PoCCommand, `${key}.PoCCommand`);
    if (pocCmd.error !== null) return { specs: null, error: pocCmd.error };
    if (pocCmd.list === null) {
      return { specs: null, error: `问题 ${key} 缺少必填的 PoCCommand 非空字符串数组` };
    }
    const marker = typeof entry.ExpectedPoCMarker === "string" ? entry.ExpectedPoCMarker.trim() : "";
    if (marker === "") {
      return { specs: null, error: `问题 ${key} 缺少必填的 ExpectedPoCMarker 漏洞复现标记` };
    }
    const buildCmd = readOptionalStringArray(entry.BuildCommand, `${key}.BuildCommand`);
    if (buildCmd.error !== null) return { specs: null, error: buildCmd.error };
    const baselineCmd = readOptionalStringArray(entry.BaselineTestCmd, `${key}.BaselineTestCmd`);
    if (baselineCmd.error !== null) return { specs: null, error: baselineCmd.error };
    let patchFiles: Record<string, string> | null = null;
    if (entry.PatchFiles !== undefined && entry.PatchFiles !== null) {
      const parsedPatch = readStringRecord(entry.PatchFiles, `${key}.PatchFiles`);
      if (parsedPatch.error !== null) return { specs: null, error: parsedPatch.error };
      patchFiles = parsedPatch.files;
    }
    const timeoutVal =
      typeof entry.Timeout === "number" && Number.isFinite(entry.Timeout) && entry.Timeout >= 0
        ? entry.Timeout
        : 60_000_000_000;
    out[key] = {
      OccurrenceID: key,
      ProjectID: "",
      TaskID: "",
      RevisionID: "",
      Image: typeof entry.Image === "string" ? entry.Image.trim() : "",
      BuildCommand: buildCmd.list,
      BuildArtifactRel: typeof entry.BuildArtifactRel === "string" ? entry.BuildArtifactRel.trim() : "",
      BaselineTestCmd: baselineCmd.list,
      PoCFileRel: typeof entry.PoCFileRel === "string" ? entry.PoCFileRel.trim() : "",
      PoCContent: typeof entry.PoCContent === "string" ? entry.PoCContent : "",
      PoCCommand: pocCmd.list,
      ExpectedPoCMarker: marker,
      PatchFiles: patchFiles,
      Timeout: timeoutVal,
    };
  }
  return { specs: Object.keys(out).length > 0 ? out : null, error: null };
}
