import assert from "node:assert/strict";
import { test } from "node:test";
import { builtinSlashCommands, filterSlashCommands, slashQuery } from "../src/lib/slash.ts";

test("slashQuery 识别行首或空白后的命令片段", () => {
  assert.deepEqual(slashQuery("/ov", 3), { start: 0, query: "ov" });
  assert.deepEqual(slashQuery("请执行 /auth", 9), { start: 4, query: "auth" });
  assert.equal(slashQuery("path/to/file.ts", 15), null);
  assert.equal(slashQuery("/cmd arg", 8), null);
});

test("filterSlashCommands 按触发词与说明筛选命令", () => {
  const items = builtinSlashCommands("audit");
  const matched = filterSlashCommands(items, "auth");
  assert.equal(matched.length, 1);
  assert.equal(matched[0]?.trigger, "/auth");
  assert.equal(filterSlashCommands(items, "").length, items.length);
});
