import { Children, createElement, isValidElement } from "react";
import type { ReactNode } from "react";
import ReactMarkdown from "react-markdown";
import type { Components } from "react-markdown";
import remarkGfm from "remark-gfm";

export type CodeBlockRenderer = (language: string, code: string) => ReactNode;

function makePre(renderCodeBlock?: CodeBlockRenderer): NonNullable<Components["pre"]> {
  return ({ children }) => {
    const code = Children.toArray(children)[0];
    const props = isValidElement<{ className?: string; children?: ReactNode }>(code) ? code.props : undefined;
    const language = props?.className?.replace(/^language-/, "") || "代码";
    const text = typeof props?.children === "string" ? props.children : "";
    if (renderCodeBlock !== undefined) {
      return createElement("div", null, renderCodeBlock(language, text));
    }
    const lines = text.replace(/\n$/, "").split("\n").length;
    return createElement(
      "div",
      { className: "prism-code-body overflow-hidden rounded-[12px] border border-line shadow-[var(--prism-specular)]" },
      createElement(
        "div",
        { className: "flex items-center justify-between border-b border-line bg-pill px-3.5 py-1.5 font-mono text-[11px] text-fg-faint" },
        createElement("span", null, language),
        createElement("span", { className: "tabular-nums text-fg-ghost" }, `${lines} 行`),
      ),
      createElement("pre", { className: "overflow-x-auto px-4 py-3 font-mono text-[12.5px] leading-[22px]" }, children),
    );
  };
}

export function MarkdownContent({
  text,
  openLink,
  renderCodeBlock,
}: {
  text: string;
  openLink: (href: string) => void;
  renderCodeBlock?: CodeBlockRenderer;
}) {
  return createElement(
    "div",
    { className: "answer-markdown min-w-0 space-y-3.5 text-[14px] leading-[1.68]" },
    createElement(
      ReactMarkdown,
      {
        remarkPlugins: [remarkGfm],
        disallowedElements: ["img"],
        urlTransform: (url) => (/^(https?:\/\/|mailto:)\S+$/i.test(url) ? url : undefined),
        components: {
          h4: "h3",
          h5: "h3",
          h6: "h3",
          pre: makePre(renderCodeBlock),
          a: ({ href, children }) =>
            href === undefined || href === ""
              ? createElement("span", null, children)
              : createElement(
                  "a",
                  {
                    href,
                    onClick(event) {
                      event.preventDefault();
                      openLink(href);
                    },
                  },
                  children,
                ),
          table: ({ children }) =>
            createElement(
              "div",
              { className: "prism-surface overflow-x-auto rounded-[12px] border border-line" },
              createElement("table", null, children),
            ),
        },
      },
      text,
    ),
  );
}
