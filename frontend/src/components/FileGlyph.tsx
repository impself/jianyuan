import type { ComponentType } from "react";
import { Braces, File, FileCog, FileCode, FileText } from "lucide-react";

import { join } from "./ui";

interface Glyph {
  icon: ComponentType<{ className?: string }>;
  /** 克制的语义色调：代码用主信号色，配置与文档保持中性灰阶，确保双主题均清晰。 */
  color: string;
}

const code: Glyph = { icon: FileCode, color: "text-accent" };
const script: Glyph = { icon: Braces, color: "text-accent" };
const markup: Glyph = { icon: FileCode, color: "text-warn" };
const config: Glyph = { icon: FileCog, color: "text-fg-subtle" };
const document: Glyph = { icon: FileText, color: "text-fg-subtle" };
const plain: Glyph = { icon: File, color: "text-fg-faint" };

const glyphs: Record<string, Glyph> = {
  ts: script,
  tsx: script,
  js: script,
  jsx: script,
  mjs: script,
  cjs: script,
  json: config,
  go: code,
  py: code,
  rs: code,
  java: code,
  c: code,
  h: code,
  cpp: code,
  sh: code,
  html: markup,
  css: markup,
  scss: markup,
  vue: code,
  yml: config,
  yaml: config,
  toml: config,
  ini: config,
  md: document,
  txt: document,
  svg: plain,
  png: plain,
};

/** FileGlyph 按扩展名给文件配一个克制的单色/双色类型图标。 */
export function FileGlyph({ path, className }: { path: string; className?: string }) {
  const glyph = glyphs[path.slice(path.lastIndexOf(".") + 1).toLowerCase()] ?? plain;
  return <glyph.icon className={join(className, glyph.color)} aria-hidden="true" />;
}
