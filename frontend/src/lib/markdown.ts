/**
 * 回答正文的轻量 Markdown 解析器：只认模型最常输出的写法——段落、标题、列表、引用、分隔线、围栏代码块、表格，
 * 以及行内的代码、加粗、斜体、链接。HTML 标签一律当普通文字，不解释也不执行。
 * 解析结果是纯数据，渲染在 components/Markdown.tsx；流式回答里写了一半的内容（比如还没闭合的代码围栏）同样能解析。
 */

/** Inline 是行内元素。 */
export type Inline =
  | { kind: "text"; text: string }
  | { kind: "code"; text: string }
  | { kind: "strong"; children: Inline[] }
  | { kind: "em"; children: Inline[] }
  | { kind: "link"; text: string; href: string };

export type Align = "left" | "center" | "right";

/** Block 是段落级元素；列表每一项的内容又是一组 Block。 */
export type Block =
  | { kind: "paragraph"; children: Inline[] }
  | { kind: "heading"; level: 1 | 2 | 3; children: Inline[] }
  | { kind: "code"; lang: string; text: string }
  | { kind: "list"; ordered: boolean; start: number; items: Block[][] }
  | { kind: "quote"; children: Block[] }
  | { kind: "table"; align: Align[]; header: Inline[][]; rows: Inline[][][] }
  | { kind: "rule" };

const fenceOpen = /^ {0,3}(`{3,}|~{3,})\s*([\w+#.-]*)\s*$/;
const headingLine = /^ {0,3}(#{1,6})\s+(.+?)\s*#*\s*$/;
const ruleLine = /^ {0,3}([-*_])(?:\s*\1){2,}\s*$/;
const quoteLine = /^ {0,3}>\s?(.*)$/;
const bulletLine = /^ {0,3}[-*+]\s+(.*)$/;
const orderLine = /^ {0,3}(\d{1,9})[.)]\s+(.*)$/;
const linkText = /^\[([^\]\n]+)\]\(([^)\s]+)\)/;
/** inlineWindow 是行内向前找配对标记（链接的右括号、强调的结束符）的范围：一段强调或一个链接不会比它更长；
 * 有了上限，满篇没有配对的方括号或星号也不会让解析变成平方级。 */
const inlineWindow = 4096;

const isBlank = (line: string): boolean => line.trim() === "";
const isSpace = (char: string | undefined): boolean => char === undefined || /\s/.test(char);
const isAlnum = (char: string | undefined): boolean => char !== undefined && /[0-9A-Za-z]/.test(char);

/** itemContent 报告一行是不是这种列表的项；是就返回它的内容（标记之后的最后一个捕获组）。 */
function itemContent(line: string, ordered: boolean): string | null {
  return (ordered ? orderLine : bulletLine).exec(line)?.at(-1) ?? null;
}

/** startsBlock 报告一行能不能打断段落、另起一个块（表格除外：它要看下一行才知道）。 */
function startsBlock(line: string): boolean {
  return fenceOpen.test(line) || headingLine.test(line) || ruleLine.test(line) || quoteLine.test(line) || bulletLine.test(line) || orderLine.test(line);
}

/** splitCells 把一行表格拆成单元格，去掉首尾的竖线。 */
function splitCells(line: string): string[] {
  return line.trim().replace(/^\|/, "").replace(/\|$/, "").split("|").map((cell) => cell.trim());
}

/** tableAlign 把表格的分隔行读成每一列的对齐方式；不是分隔行（或只有一列都没有竖线）时返回 null。 */
function tableAlign(line: string): Align[] | null {
  if (!line.includes("|") || splitCells(line).some((cell) => !/^:?-+:?$/.test(cell))) {
    return null;
  }
  return splitCells(line).map((cell) => (/^:-+:$/.test(cell) ? "center" : /^-+:$/.test(cell) ? "right" : "left"));
}

type Taker = (lines: string[], start: number, blocks: Block[]) => number;

/** takeFence 读取一个围栏代码块。还没写完的围栏没有结束行，内容读到末尾为止。 */
const takeFence: Taker = (lines, start, blocks) => {
  const open = fenceOpen.exec(lines[start] ?? "") ?? [];
  const mark = open[1] ?? "```";
  const body: string[] = [];
  let i = start + 1;
  for (; i < lines.length; i += 1) {
    const line = (lines[i] ?? "").trimStart();
    if (line.startsWith(mark) && /^(`+|~+)\s*$/.test(line)) {
      i += 1; // 跳过结束围栏
      break;
    }
    body.push(lines[i] ?? "");
  }
  blocks.push({ kind: "code", lang: open[2] ?? "", text: body.join("\n") });
  return i;
};

/** takeList 读取一个列表：连续的同种列表项，外加并进当前项的续行（缩进行、空行后的缩进行、段落的惰性续行）。 */
const takeList: Taker = (lines, start, blocks) => {
  const first = lines[start] ?? "";
  const ordered = orderLine.test(first);
  const items: string[][] = [];
  let current: string[] | null = null;
  let i = start;
  // 续行要缩进到第一项内容的位置才算属于这一项；并进来时去掉这段缩进，下一级的列表因此能被递归识别。
  const indent = first.length - (itemContent(first, ordered)?.length ?? first.length);
  const indented = (line: string): boolean => (line.match(/^ */)?.[0].length ?? 0) >= indent;
  const dedent = (line: string): string => line.replace(new RegExp(`^ {0,${indent}}`), "");
  while (i < lines.length) {
    const line = lines[i] ?? "";
    // 缩进到内容位置的行是当前项的续行（哪怕它看起来又是一个列表项，那是下一级的列表）；并进来时去掉缩进。
    if (current !== null && !isBlank(line) && indented(line)) {
      current.push(dedent(line));
      i += 1;
      continue;
    }
    const content = itemContent(line, ordered);
    if (content !== null) {
      current = [content];
      items.push(current);
      i += 1;
      continue;
    }
    // 空行之后如果紧跟一个缩进的续行，它仍属于当前这一项；否则列表到此为止。
    if (isBlank(line)) {
      const after = lines[i + 1] ?? "";
      if (current !== null && !isBlank(after) && indented(after)) {
        current.push("", dedent(after));
        i += 2;
        continue;
      }
      break;
    }
    // 没缩进却起了别的块（另一种列表、标题、围栏、引用、分隔线）：不属于这一项。
    if (startsBlock(line)) {
      break;
    }
    // 没缩进的普通行是段落的惰性续行，原样并进。
    current?.push(line);
    i += 1;
  }
  const firstNumber = Number(orderLine.exec(lines[start] ?? "")?.[1]);
  blocks.push({ kind: "list", ordered, start: firstNumber || 1, items: items.map(parseBlocks) });
  return i;
};

/** takeTable 从表头的下一行（分隔行）开始读取表格。 */
function takeTable(lines: string[], start: number, blocks: Block[], header: string[], align: Align[]): number {
  const rows: Inline[][][] = [];
  let i = start + 1; // 跳过分隔行
  for (; i < lines.length && !isBlank(lines[i] ?? "") && (lines[i] ?? "").includes("|"); i += 1) {
    rows.push(splitCells(lines[i] ?? "").map(parseInline));
  }
  blocks.push({ kind: "table", align, header: header.map(parseInline), rows });
  return i;
}

/** takeParagraph 读取一个段落。段落只有一行、下一行正好是表格的分隔行时，这两行其实是一个表格的表头。 */
const takeParagraph: Taker = (lines, start, blocks) => {
  const paragraph: string[] = [lines[start] ?? ""];
  let i = start + 1;
  for (; i < lines.length; i += 1) {
    const line = lines[i] ?? "";
    if (isBlank(line) || startsBlock(line)) {
      break;
    }
    const align = paragraph.length === 1 ? tableAlign(line) : null;
    if (align !== null) {
      return takeTable(lines, i, blocks, splitCells(paragraph[0] ?? ""), align);
    }
    paragraph.push(line);
  }
  blocks.push({ kind: "paragraph", children: parseInline(paragraph.join("\n")) });
  return i;
};

/** parseBlocks 把若干行解析成块。 */
function parseBlocks(lines: string[]): Block[] {
  const blocks: Block[] = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i] ?? "";
    if (isBlank(line)) {
      i += 1;
      continue;
    }
    const heading = headingLine.exec(line);
    if (fenceOpen.test(line)) {
      i = takeFence(lines, i, blocks);
    } else if (heading !== null) {
      blocks.push({ kind: "heading", level: Math.min(3, heading[1]?.length ?? 1) as 1 | 2 | 3, children: parseInline(heading[2] ?? "") });
      i += 1;
    } else if (ruleLine.test(line)) {
      blocks.push({ kind: "rule" });
      i += 1;
    } else if (quoteLine.test(line)) {
      const quoted: string[] = [];
      for (; i < lines.length && quoteLine.test(lines[i] ?? ""); i += 1) {
        quoted.push(quoteLine.exec(lines[i] ?? "")?.[1] ?? "");
      }
      blocks.push({ kind: "quote", children: parseBlocks(quoted) });
    } else if (bulletLine.test(line) || orderLine.test(line)) {
      i = takeList(lines, i, blocks);
    } else {
      i = takeParagraph(lines, i, blocks);
    }
  }
  return blocks;
}

/** safeHref 只放行网页与邮件地址：javascript: 这类协议不能成为可点击的链接。 */
const safeHref = (href: string): boolean => /^(https?:\/\/|mailto:)\S+$/i.test(href);

/** closingMarker 找强调的结束标记：它前面不能是空白；下划线后面也不能紧跟字母数字（否则是标识符的一部分）。 */
function closingMarker(text: string, open: number, char: string, width: number): number {
  const marker = char.repeat(width);
  for (let at = open + width; at < Math.min(text.length, open + width + inlineWindow); at += 1) {
    if (!text.startsWith(marker, at) || isSpace(text[at - 1])) {
      continue;
    }
    if (char === "_" && width === 1 && isAlnum(text[at + 1])) {
      continue;
    }
    return at;
  }
  return -1;
}

/** closingBackticks 找与开始围栏同样长度的反引号串。 */
function closingBackticks(text: string, from: number, run: number): number {
  for (let at = text.indexOf("`", from); at !== -1; at = text.indexOf("`", at + 1)) {
    if ((text.slice(at).match(/^`+/)?.[0].length ?? 1) === run) {
      return at;
    }
  }
  return -1;
}

/** parseInline 解析行内元素。 */
export function parseInline(text: string): Inline[] {
  const out: Inline[] = [];
  let plain = "";
  const flush = (): void => {
    if (plain !== "") {
      out.push({ kind: "text", text: plain });
      plain = "";
    }
  };
  let i = 0;
  while (i < text.length) {
    const char = text[i] ?? "";
    const next = text[i + 1];

    // 反斜杠转义标点：\* 就是普通的星号。
    if (char === "\\" && next !== undefined && /[!-/:-@[-`{-~]/.test(next)) {
      plain += next;
      i += 2;
      continue;
    }

    if (char === "`") {
      const run = text.slice(i).match(/^`+/)?.[0].length ?? 1;
      const close = closingBackticks(text, i + run, run);
      if (close !== -1) {
        flush();
        out.push({ kind: "code", text: text.slice(i + run, close) });
        i = close + run;
        continue;
      }
    }

    // 强调：开始标记后面、结束标记前面都不能是空白；下划线还要在单词边界上，snake_case 里没有斜体。
    if (char === "*" || char === "_") {
      const width = next === char ? 2 : 1;
      const canOpen = !isSpace(text[i + width]) && (char === "*" || width === 2 || !isAlnum(text[i - 1]));
      const close = canOpen ? closingMarker(text, i, char, width) : -1;
      if (close !== -1) {
        flush();
        out.push({ kind: width === 2 ? "strong" : "em", children: parseInline(text.slice(i + width, close)) });
        i = close + width;
        continue;
      }
    }

    if (char === "[") {
      const match = linkText.exec(text.slice(i, i + inlineWindow));
      if (match !== null && safeHref(match[2] ?? "")) {
        flush();
        out.push({ kind: "link", text: match[1] ?? "", href: match[2] ?? "" });
        i += match[0].length;
        continue;
      }
    }

    if (char === "h" || char === "H") {
      // 裸露的网址也是链接；句末的标点不算地址的一部分。
      const href = /^https?:\/\/[^\s<>()[\]"'`]+/i.exec(text.slice(i))?.[0].replace(/[.,;:!?]+$/, "") ?? "";
      if (href !== "") {
        flush();
        out.push({ kind: "link", text: href, href });
        i += href.length;
        continue;
      }
    }

    plain += char;
    i += 1;
  }
  flush();
  return out;
}

/** parseMarkdown 把一段回答解析成块。 */
export function parseMarkdown(text: string): Block[] {
  return parseBlocks(text.replace(/\r\n?/g, "\n").split("\n"));
}
