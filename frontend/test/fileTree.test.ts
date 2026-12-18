import { test } from "node:test";
import assert from "node:assert/strict";
import { basename, buildTree } from "../src/lib/fileTree.ts";

test("buildTree 把扁平路径拼成目录树，目录在前、同类按名称排序", () => {
  assert.deepEqual(buildTree(["src/b.ts", "docs/readme.md", "src/a.ts"]), [
    {
      name: "docs",
      path: "docs",
      isFile: false,
      children: [{ name: "readme.md", path: "docs/readme.md", isFile: true, children: [] }],
    },
    {
      name: "src",
      path: "src",
      isFile: false,
      children: [
        { name: "a.ts", path: "src/a.ts", isFile: true, children: [] },
        { name: "b.ts", path: "src/b.ts", isFile: true, children: [] },
      ],
    },
  ]);
});

test("buildTree 让同名但类型不同的条目各占一个节点", () => {
  const tree = buildTree(["api", "api/handler.ts"]);
  assert.deepEqual(
    tree.map((node) => [node.name, node.isFile]),
    [
      ["api", false],
      ["api", true],
    ],
  );
});

test("buildTree 对空清单返回空数组", () => {
  assert.deepEqual(buildTree([]), []);
});

test("basename 取最后一段：顶层文件、嵌套文件与没有目录的路径", () => {
  assert.equal(basename("README.md"), "README.md");
  assert.equal(basename("src/internal/app/main.go"), "main.go");
});
