import { createHighlighterCore } from "shiki/core";
import type { HighlighterCore, LanguageRegistration, ThemeRegistrationRaw } from "shiki/core";
import { createJavaScriptRegexEngine } from "shiki/engine/javascript";

export interface HighlightToken {
  content: string;
  color: string | undefined;
}

const langLoaders: Record<string, () => Promise<{ default: LanguageRegistration[] }>> = {
  go: () => import("shiki/langs/go.mjs"),
  ts: () => import("shiki/langs/typescript.mjs"),
  typescript: () => import("shiki/langs/typescript.mjs"),
  mts: () => import("shiki/langs/typescript.mjs"),
  cts: () => import("shiki/langs/typescript.mjs"),
  tsx: () => import("shiki/langs/tsx.mjs"),
  js: () => import("shiki/langs/javascript.mjs"),
  javascript: () => import("shiki/langs/javascript.mjs"),
  mjs: () => import("shiki/langs/javascript.mjs"),
  cjs: () => import("shiki/langs/javascript.mjs"),
  jsx: () => import("shiki/langs/jsx.mjs"),
  py: () => import("shiki/langs/python.mjs"),
  python: () => import("shiki/langs/python.mjs"),
  c: () => import("shiki/langs/c.mjs"),
  h: () => import("shiki/langs/c.mjs"),
  cpp: () => import("shiki/langs/cpp.mjs"),
  cc: () => import("shiki/langs/cpp.mjs"),
  hpp: () => import("shiki/langs/cpp.mjs"),
  rs: () => import("shiki/langs/rust.mjs"),
  rust: () => import("shiki/langs/rust.mjs"),
  java: () => import("shiki/langs/java.mjs"),
  json: () => import("shiki/langs/json.mjs"),
  yaml: () => import("shiki/langs/yaml.mjs"),
  yml: () => import("shiki/langs/yaml.mjs"),
  toml: () => import("shiki/langs/toml.mjs"),
  sql: () => import("shiki/langs/sql.mjs"),
  sh: () => import("shiki/langs/bash.mjs"),
  bash: () => import("shiki/langs/bash.mjs"),
  shell: () => import("shiki/langs/bash.mjs"),
  ps1: () => import("shiki/langs/powershell.mjs"),
  powershell: () => import("shiki/langs/powershell.mjs"),
  html: () => import("shiki/langs/html.mjs"),
  xml: () => import("shiki/langs/xml.mjs"),
  css: () => import("shiki/langs/css.mjs"),
  scss: () => import("shiki/langs/scss.mjs"),
  md: () => import("shiki/langs/markdown.mjs"),
  markdown: () => import("shiki/langs/markdown.mjs"),
  diff: () => import("shiki/langs/diff.mjs"),
  dockerfile: () => import("shiki/langs/dockerfile.mjs"),
};

/** 按文件扩展名或围栏标识规范化语言名 */
export function resolveLang(input: string): string | null {
  const key = input.trim().toLowerCase().replace(/^\./, "");
  return key in langLoaders ? key : null;
}

/** 从文件路径提取扩展名用于源码高亮 */
export function langFromPath(path: string): string | null {
  const base = path.slice(path.lastIndexOf("/") + 1).toLowerCase();
  if (base === "dockerfile") return "dockerfile";
  const dot = base.lastIndexOf(".");
  if (dot < 0) return null;
  return resolveLang(base.slice(dot + 1));
}

let corePromise: Promise<HighlighterCore> | null = null;
const loadedLangs = new Set<string>();

async function getHighlighter(): Promise<HighlighterCore> {
  if (corePromise === null) {
    corePromise = (async () => {
      const [darkTheme, lightTheme] = await Promise.all([
        import("shiki/themes/vitesse-dark.mjs"),
        import("shiki/themes/vitesse-light.mjs"),
      ]);
      return createHighlighterCore({
        themes: [darkTheme.default as ThemeRegistrationRaw, lightTheme.default as ThemeRegistrationRaw],
        langs: [],
        engine: createJavaScriptRegexEngine({ forgiving: true }),
      });
    })();
  }
  return corePromise;
}

/**
 * tokenizeCode 使用 Shiki（VS Code 同源 TextMate 语法，纯 JS 正则引擎，零 WASM）返回按行的 Token 数组。
 * 调用方用 React JSX 渲染，绝不使用 dangerouslySetInnerHTML。
 */
export async function tokenizeCode(
  code: string,
  langInput: string | null,
  theme: "dark" | "light",
): Promise<HighlightToken[][] | null> {
  if (langInput === null || code.length === 0 || code.length > 160_000) {
    return null;
  }
  const loader = langLoaders[langInput];
  if (loader === undefined) {
    return null;
  }
  const hl = await getHighlighter();
  if (!loadedLangs.has(langInput)) {
    const mod = await loader();
    await hl.loadLanguage(mod.default);
    loadedLangs.add(langInput);
  }
  const loadedId = hl.getLoadedLanguages().find((name) => name === langInput) ?? hl.getLoadedLanguages().at(-1);
  if (loadedId === undefined) return null;

  // Shiki 注册后的规范语言 ID（如 ts → typescript、py → python）
  const canonical = canonicalLangId(langInput);
  const langToUse = hl.getLoadedLanguages().includes(canonical) ? canonical : loadedId;

  const result = hl.codeToTokensBase(code, {
    lang: langToUse,
    theme: theme === "dark" ? "vitesse-dark" : "vitesse-light",
  });
  return result.map((line) => line.map((token) => ({ content: token.content, color: token.color })));
}

const canonicalMap: Record<string, string> = {
  ts: "typescript",
  mts: "typescript",
  cts: "typescript",
  js: "javascript",
  mjs: "javascript",
  cjs: "javascript",
  py: "python",
  h: "c",
  cc: "cpp",
  hpp: "cpp",
  rs: "rust",
  yml: "yaml",
  sh: "shellscript",
  bash: "shellscript",
  shell: "shellscript",
  ps1: "powershell",
  md: "markdown",
};

function canonicalLangId(input: string): string {
  return canonicalMap[input] ?? input;
}
