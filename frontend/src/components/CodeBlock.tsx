import { useEffect, useState } from "react";
import { Check, Copy } from "lucide-react";
import { toast } from "sonner";

import { resolveLang, tokenizeCode } from "../lib/highlight";
import type { HighlightToken } from "../lib/highlight";
import { useLayoutStore } from "../stores/useLayoutStore";

interface Props {
  language: string;
  code: string;
}

/**
 * CodeBlock：VS Code 同源 Shiki 语法高亮 + 光学圆角头栏 + 一键复制反馈。
 * 全程采用 React JSX 渲染 Token，零 dangerouslySetInnerHTML。
 */
export function CodeBlock({ language, code }: Props) {
  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const [tokens, setTokens] = useState<HighlightToken[][] | null>(null);
  const [copied, setCopied] = useState(false);

  const normalized = resolveLang(language);
  const cleanCode = code.replace(/\n$/, "");
  const lineCount = cleanCode === "" ? 1 : cleanCode.split("\n").length;

  useEffect(() => {
    let active = true;
    void tokenizeCode(cleanCode, normalized, resolvedTheme)
      .then((result) => {
        if (active) setTokens(result);
      })
      .catch(() => {
        if (active) setTokens(null);
      });
    return () => {
      active = false;
    };
  }, [cleanCode, normalized, resolvedTheme]);

  const copyCode = async (): Promise<void> => {
    try {
      await navigator.clipboard.writeText(cleanCode);
      setCopied(true);
      toast.success("代码已复制到剪贴板");
      setTimeout(() => setCopied(false), 1600);
    } catch {
      toast.error("复制失败，请手动选中复制");
    }
  };

  return (
    <div className="prism-code-body overflow-hidden rounded-[12px] border border-line shadow-[var(--prism-specular)]">
      <div className="flex items-center justify-between border-b border-line bg-pill px-3.5 py-1.5 font-mono text-[11px] text-fg-faint">
        <span className="flex items-center gap-2">
          <span className="font-medium text-fg-subtle">{language || "代码"}</span>
          <span className="num text-fg-ghost">{lineCount} 行</span>
        </span>
        <button
          type="button"
          onClick={() => void copyCode()}
          aria-label="复制代码"
          className="inline-flex h-6 items-center gap-1 rounded-[6px] px-2 font-sans text-[11px] text-fg-subtle transition-colors hover:bg-hover hover:text-fg"
        >
          {copied ? (
            <>
              <Check className="size-3 text-ok" aria-hidden="true" />
              <span className="text-ok">已复制</span>
            </>
          ) : (
            <>
              <Copy className="size-3" aria-hidden="true" />
              <span>复制</span>
            </>
          )}
        </button>
      </div>
      <pre className="overflow-x-auto px-4 py-3 font-mono text-[12.5px] leading-[22px]">
        <code>
          {tokens !== null
            ? tokens.map((line, lineIdx) => (
                <span key={lineIdx} className="block">
                  {line.length === 0
                    ? "\n"
                    : line.map((tok, tokIdx) => (
                        <span key={tokIdx} style={tok.color ? { color: tok.color } : undefined}>
                          {tok.content}
                        </span>
                      ))}
                </span>
              ))
            : cleanCode}
        </code>
      </pre>
    </div>
  );
}
