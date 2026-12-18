import assert from "node:assert/strict";
import { test } from "node:test";
import { parseInline, parseMarkdown } from "../src/lib/markdown.ts";

const paragraph = (text: string) => ({ kind: "paragraph", children: [{ kind: "text", text }] });

test("parseMarkdown 段落与标题：空行分段，段内换行保留，标题到三级封顶", () => {
  assert.deepEqual(parseMarkdown("# 一级\n\n## 二级\n#### 四级\n\n第一行\n第二行\n"), [
    { kind: "heading", level: 1, children: [{ kind: "text", text: "一级" }] },
    { kind: "heading", level: 2, children: [{ kind: "text", text: "二级" }] },
    { kind: "heading", level: 3, children: [{ kind: "text", text: "四级" }] },
    paragraph("第一行\n第二行"),
  ]);
  assert.deepEqual(parseMarkdown(""), []);
  assert.deepEqual(parseMarkdown("\r\n\n"), []);
});

test("parseMarkdown 围栏代码块：内容不做行内解析，没写完的围栏读到末尾", () => {
  assert.deepEqual(parseMarkdown("```go\nfunc main() { *x** }\n```\r\n之后\r\n```ts\nconst a = 1;"), [
    { kind: "code", lang: "go", text: "func main() { *x** }" },
    paragraph("之后"),
    { kind: "code", lang: "ts", text: "const a = 1;" },
  ]);
});

test("parseMarkdown 列表：续行并入当前项，下一级列表递归识别，有序列表保留起始编号", () => {
  assert.deepEqual(parseMarkdown("- 第一项\n  接着写\n- 第二项\n  - 子项\n\n3. 步骤一\n4. 步骤二"), [
    {
      kind: "list",
      ordered: false,
      start: 1,
      items: [[paragraph("第一项\n接着写")], [paragraph("第二项"), { kind: "list", ordered: false, start: 1, items: [[paragraph("子项")]] }]],
    },
    { kind: "list", ordered: true, start: 3, items: [[paragraph("步骤一")], [paragraph("步骤二")]] },
  ]);
});

test("parseMarkdown 空行之后的缩进续行仍属于当前项：成为同一项里新的段落，缩进里的代码围栏也是", () => {
  assert.deepEqual(parseMarkdown("1. 步骤：\n\n   说明\n\n   ```\n   code\n   ```\n\n之后的段落"), [
    {
      kind: "list",
      ordered: true,
      start: 1,
      items: [[paragraph("步骤："), paragraph("说明"), { kind: "code", lang: "", text: "code" }]],
    },
    paragraph("之后的段落"),
  ]);
});

test("parseInline 代码、加粗、斜体与转义；下划线在单词里不算强调；HTML 标签是普通文字", () => {
  assert.deepEqual(parseInline("用 `read_file` 读 **重要** 和 *轻*，\\* 不是标记，snake_case_name 不变，<img src=x> 是文字"), [
    { kind: "text", text: "用 " },
    { kind: "code", text: "read_file" },
    { kind: "text", text: " 读 " },
    { kind: "strong", children: [{ kind: "text", text: "重要" }] },
    { kind: "text", text: " 和 " },
    { kind: "em", children: [{ kind: "text", text: "轻" }] },
    { kind: "text", text: "，* 不是标记，snake_case_name 不变，<img src=x> 是文字" },
  ]);
  assert.deepEqual(parseInline("**没闭合 和 *星号"), [{ kind: "text", text: "**没闭合 和 *星号" }]);
  assert.deepEqual(parseInline("5 * 3 ** 2"), [{ kind: "text", text: "5 * 3 ** 2" }]);
});

test("parseInline 链接：只放行网页与邮件地址，裸网址去掉句末标点", () => {
  assert.deepEqual(parseInline("见 [文档](https://example.com/a)、[邮件](mailto:a@b.c) 和 [坏链接](javascript:alert(1))，https://example.com/x."), [
    { kind: "text", text: "见 " },
    { kind: "link", text: "文档", href: "https://example.com/a" },
    { kind: "text", text: "、" },
    { kind: "link", text: "邮件", href: "mailto:a@b.c" },
    { kind: "text", text: " 和 [坏链接](javascript:alert(1))，" },
    { kind: "link", text: "https://example.com/x", href: "https://example.com/x" },
    { kind: "text", text: "." },
  ]);
});

test("parseInline 满篇没有配对的方括号与星号只按普通文字处理，并且很快解析完", { timeout: 5000 }, () => {
  const brackets = "[".repeat(20000);
  assert.deepEqual(parseInline(brackets), [{ kind: "text", text: brackets }]);
  const stars = "a *b".repeat(20000);
  assert.deepEqual(parseInline(stars), [{ kind: "text", text: stars }]);
});

test("parseMarkdown 表格：读出表头、对齐方式与单元格里的行内标记", () => {
  assert.deepEqual(parseMarkdown("| 文件 | 行数 |\n|:---|---:|\n| `a.go` | 12 |\n\n后面"), [
    {
      kind: "table",
      align: ["left", "right"],
      header: [
        [{ kind: "text", text: "文件" }],
        [{ kind: "text", text: "行数" }],
      ],
      rows: [
        [
          [{ kind: "code", text: "a.go" }],
          [{ kind: "text", text: "12" }],
        ],
      ],
    },
    paragraph("后面"),
  ]);
});

test("parseMarkdown 引用、分隔线；段落后面的单行短横线是分隔线，不是表格", () => {
  assert.deepEqual(parseMarkdown("> 引用\n\n---\n\n标题\n---\n"), [
    { kind: "quote", children: [paragraph("引用")] },
    { kind: "rule" },
    paragraph("标题"),
    { kind: "rule" },
  ]);
});
