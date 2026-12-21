import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";

import { MarkdownContent } from "../src/lib/markdown.ts";

function render(text: string): string {
  return renderToStaticMarkup(createElement(MarkdownContent, { text, openLink: () => assert.fail("render must not open a link") }));
}

test("链接保留目标地址里的成对括号", () => {
  assert.match(render("[文档](https://example.test/guide(topic))"), /href="https:\/\/example\.test\/guide\(topic\)"/);
});

test("禁止渲染原生 HTML、外部图片和未放行的链接协议", () => {
  const markup = render("<script>alert(1)</script>\n\n![图片](https://example.test/p.png)\n\n[链接](file:///C:/a.txt) [此处](javascript:alert(1))");
  assert.doesNotMatch(markup, /<script|<img|href="(?:file|javascript):/);
  assert.match(markup, /&lt;script&gt;/);
  assert.match(markup, /链接/);
});

test("裸露的网址和邮件链接可用，句末标点留在正文", () => {
  const markup = render("https://example.test/guide. [邮箱](mailto:a@example.test)");
  assert.match(markup, /href="https:\/\/example\.test\/guide"/);
  assert.match(markup, /<\/a>\./);
  assert.match(markup, /href="mailto:a@example\.test"/);
});

test("表格保留对齐和转义的竖线", () => {
  const markup = render("| 列名 | 数值 |\n| --- | ---: |\n| a\\|b | 2 |");
  assert.match(markup, /<table>/);
  assert.match(markup, /a\|b/);
  assert.match(markup, /text-align:right/);
});

test("流式输出尚未写完的代码围栏也显示语言和正文", () => {
  const markup = render("```go\npackage main\nfunc main() { *a* }");
  assert.match(markup, />go<\/span>/);
  assert.match(markup, />2 行<\/span>/);
  assert.match(markup, /package main\nfunc main\(\) \{ \*a\* \}/);
  assert.doesNotMatch(markup, /<em>/);
});

test("保留段落换行、标题层级和常用行内样式", () => {
  const markup = render("# 一级\n\n#### 四级\n\n第一行\n第二行\n\n`read_file` **重要** *轻* \\* snake_case_name");
  assert.match(markup, /<h1>一级<\/h1>[\s\S]*<h3>四级<\/h3>/);
  assert.match(markup, /<p>第一行\n第二行<\/p>/);
  assert.match(markup, /<code>read_file<\/code> <strong>重要<\/strong> <em>轻<\/em> \* snake_case_name/);
});

test("列表保留子项、起始编号及缩进后的内容", () => {
  const markup = render("- 第一项\n  接着写\n- 第二项\n  - 子项\n\n3. 步骤一\n\n   说明\n\n   ```\n   code\n   ```\n\n4. 步骤二");
  assert.match(markup, /<ul>[\s\S]*第一项\n接着写[\s\S]*<ul>[\s\S]*<li>子项<\/li>/);
  assert.match(markup, /<ol start="3">[\s\S]*步骤一[\s\S]*<p>说明<\/p>[\s\S]*<code>code\n<\/code>[\s\S]*步骤二/);
});

test("引用和分隔线保留，空白回答不渲染段落", () => {
  assert.match(render("> 引用\n\n---"), /<blockquote>[\s\S]*<p>引用<\/p>[\s\S]*<hr/);
  assert.doesNotMatch(render("\r\n\n"), /<p>/);
});

test("大量未闭合标记可以及时渲染", () => {
  const brackets = "[".repeat(20_000);
  const stars = "a *b".repeat(20_000);
  const started = performance.now();
  assert.ok(render(brackets).includes(brackets));
  assert.ok(render(stars).includes(stars));
  assert.ok(performance.now() - started < 5_000);
});
