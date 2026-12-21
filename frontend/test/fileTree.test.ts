import { test } from "node:test";
import assert from "node:assert/strict";
import { basename, directoryNodes } from "../src/lib/fileTree.ts";

test("目录条目只包含当前一级，目录在前、同类按名称排序", () => {
  assert.deepEqual(directoryNodes("src", [
    { name: "b.ts", is_dir: false },
    { name: "a.ts", is_dir: false },
    { name: "util", is_dir: true },
  ]), [
    { name: "util", path: "src/util", isDirectory: true },
    { name: "a.ts", path: "src/a.ts", isDirectory: false },
    { name: "b.ts", path: "src/b.ts", isDirectory: false },
  ]);
});

test("根目录的文件相对项目根路径，空目录返回空数组", () => {
  assert.deepEqual(directoryNodes(".", [{ name: "main.go", is_dir: false }]),
    [{ name: "main.go", path: "main.go", isDirectory: false }]);
  assert.deepEqual(directoryNodes(".", []), []);
});

test("拒绝目录响应中的跨层名称与错误类型", () => {
  for (const name of ["..", "src/file.go", "src\\file.go", ""]) {
    assert.throws(() => directoryNodes(".", [{ name, is_dir: true }]), /无效的目录条目/);
  }
  assert.throws(() => directoryNodes(".", [{ name: "file.go", is_dir: 0 }]), /无效的目录条目/);
});

test("basename 取最后一段：顶层文件、嵌套文件与没有目录的路径", () => {
  assert.equal(basename("README.md"), "README.md");
  assert.equal(basename("src/internal/app/main.go"), "main.go");
});
