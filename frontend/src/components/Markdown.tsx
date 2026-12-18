import { useMemo } from "react";
import type { ReactNode } from "react";
import { Browser } from "@wailsio/runtime";

import { describeError } from "../lib/errors";
import type { Block, Inline } from "../lib/markdown";
import { parseMarkdown } from "../lib/markdown";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { join } from "./ui";

/** openLink 在系统浏览器里打开回答中的链接；打不开就报到界面的错误条上。 */
async function openLink(href: string): Promise<void> {
  try {
    await Browser.OpenURL(href);
  } catch (error) {
    useWorkspaceStore.setState({ error: "打开链接失败：" + describeError(error) });
  }
}

function renderInline(nodes: readonly Inline[], keyPrefix: string): ReactNode[] {
  return nodes.map((node, index) => {
    const key = `${keyPrefix}-${index}`;
    switch (node.kind) {
      case "text":
        return node.text;
      case "code":
        return (
          <code key={key} className="rounded-md bg-hover px-1.5 py-0.5 font-mono text-[13px]">
            {node.text}
          </code>
        );
      case "strong":
        return (
          <strong key={key} className="font-semibold text-white">
            {renderInline(node.children, key)}
          </strong>
        );
      case "em":
        return <em key={key}>{renderInline(node.children, key)}</em>;
      case "link":
        return (
          <a
            key={key}
            href={node.href}
            className="text-sky-400 underline decoration-fg-faint underline-offset-2 hover:decoration-sky-400"
            onClick={(event) => {
              event.preventDefault();
              void openLink(node.href);
            }}
          >
            {node.text}
          </a>
        );
    }
  });
}

const headingClass: Record<1 | 2 | 3, string> = {
  1: "text-2xl leading-[34px] font-bold",
  2: "text-[22px] leading-8 font-bold",
  3: "text-xl leading-[30px] font-bold",
};

function renderBlock(block: Block, key: string): ReactNode {
  switch (block.kind) {
    case "paragraph":
      return (
        <p key={key} className="whitespace-pre-wrap">
          {renderInline(block.children, key)}
        </p>
      );
    case "heading": {
      const Heading = block.level === 1 ? "h1" : block.level === 2 ? "h2" : "h3";
      return (
        <Heading key={key} className={join("font-bold first:mt-0 last:mb-0", headingClass[block.level])}>
          {renderInline(block.children, key)}
        </Heading>
      );
    }
    case "code":
      return (
        <div key={key} className="overflow-hidden rounded-xl bg-side">
          <div className="flex items-center justify-between px-3.5 py-2 font-mono text-xs text-fg-subtle">
            <span>{block.lang === "" ? "代码" : block.lang}</span>
            <span>{block.text.split("\n").length} 行</span>
          </div>
          <pre className="overflow-x-auto px-4 pb-4 font-mono text-[13px] leading-[22px]">
            <code>{block.text}</code>
          </pre>
        </div>
      );
    case "list": {
      const List = block.ordered ? "ol" : "ul";
      return (
        <List key={key} start={block.ordered ? block.start : undefined} className={join("space-y-1.5 pl-[18px]", block.ordered ? "list-decimal" : "list-disc")}>
          {block.items.map((item, index) => (
            <li key={index}>
              {item.length === 1 && item[0]?.kind === "paragraph"
                ? renderInline(item[0].children, `${key}-${index}`)
                : item.map((child, at) => renderBlock(child, `${key}-${index}-${at}`))}
            </li>
          ))}
        </List>
      );
    }
    case "quote":
      return (
        <blockquote key={key} className="space-y-4 border-l-2 border-fg-faint pl-3.5 text-fg-subtle">
          {block.children.map((child, index) => renderBlock(child, `${key}-${index}`))}
        </blockquote>
      );
    case "table":
      return (
        <div key={key} className="overflow-x-auto rounded-xl border border-line">
          <table className="w-full border-collapse text-sm leading-[25px]">
            <thead>
              <tr>
                {block.header.map((cell, index) => (
                  <th key={index} scope="col" align={block.align[index] ?? "left"} className="border-b border-hover px-4 py-2.5 font-medium">
                    {renderInline(cell, `${key}-h-${index}`)}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {block.rows.map((row, rowIndex) => (
                <tr key={rowIndex} className="border-b border-line last:border-b-0">
                  {row.map((cell, index) => (
                    <td key={index} align={block.align[index] ?? "left"} className="px-4 py-2.5 align-top">
                      {renderInline(cell, `${key}-r-${rowIndex}-${index}`)}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      );
    case "rule":
      return <hr key={key} className="my-4 border-line" />;
  }
}

/** Markdown 渲染一段回答。解析结果是纯数据，这里只负责把它画出来；流式回答里写了一半的内容同样能画。 */
export function Markdown({ text }: { text: string }) {
  const blocks = useMemo(() => parseMarkdown(text), [text]);
  return <div className="min-w-0 space-y-4 text-sm leading-6">{blocks.map((block, index) => renderBlock(block, String(index)))}</div>;
}
