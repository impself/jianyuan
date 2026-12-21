import { Browser } from "@wailsio/runtime";

import { describeError } from "../lib/errors";
import { MarkdownContent } from "../lib/markdown";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { CodeBlock } from "./CodeBlock";

function openLink(href: string): void {
  void Browser.OpenURL(href).catch((error: unknown) => {
    useWorkspaceStore.setState({ error: "打开链接失败：" + describeError(error) });
  });
}

export function Markdown({ text }: { text: string }) {
  return (
    <MarkdownContent
      text={text}
      openLink={openLink}
      renderCodeBlock={(language, code) => <CodeBlock language={language} code={code} />}
    />
  );
}
