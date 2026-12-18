import type { ComponentType } from "react";
import { Braces, File, FileCog, FileCode, FileText } from "lucide-react";

import { join } from "./ui";

interface Glyph {
  icon: ComponentType<{ className?: string }>;
  /** color 是按扩展名给的类型色：一眼能分出源码、配置与文档。 */
  color: string;
}

const source = (color: string): Glyph => ({ icon: FileCode, color });
const script: Glyph = { icon: Braces, color: "text-yellow-400" };
const config: Glyph = { icon: FileCog, color: "text-fg-subtle" };
const document: Glyph = { icon: FileText, color: "text-fg-subtle" };
const image: Glyph = { icon: File, color: "text-violet-400" };

const glyphs: Record<string, Glyph> = {
  ts: script,
  tsx: script,
  js: script,
  jsx: script,
  mjs: script,
  cjs: script,
  json: { icon: Braces, color: "text-yellow-300" },
  go: source("text-sky-300"),
  py: source("text-green-400"),
  rs: source("text-orange-400"),
  java: source("text-orange-300"),
  c: source("text-blue-400"),
  h: source("text-blue-400"),
  cpp: source("text-blue-400"),
  sh: source("text-green-300"),
  html: source("text-amber-400"),
  css: source("text-amber-400"),
  scss: source("text-pink-400"),
  vue: source("text-emerald-400"),
  yml: config,
  yaml: config,
  toml: config,
  ini: config,
  md: document,
  txt: document,
  svg: image,
  png: image,
};

const plain: Glyph = { icon: File, color: "text-fg-faint" };

/** FileGlyph 按扩展名给文件配一个带类型色的小图标；不认识的扩展名用普通文件图标。 */
export function FileGlyph({ path, className }: { path: string; className?: string }) {
  const glyph = glyphs[path.slice(path.lastIndexOf(".") + 1).toLowerCase()] ?? plain;
  return <glyph.icon className={join(className, glyph.color)} aria-hidden="true" />;
}
