import { test } from "node:test";
import assert from "node:assert/strict";
import { mentionQuery } from "../src/lib/mention.ts";

test("mentionQuery 找到光标前正在输入的 @ 引用", () => {
  assert.deepEqual(mentionQuery("看看 @src/a.ts 的", 12), { start: 3, query: "src/a.ts" });
});

test("mentionQuery 只取最后一个 @", () => {
  assert.deepEqual(mentionQuery("@a @b", 5), { start: 3, query: "b" });
});

test("mentionQuery 遇到空格就认为引用已经结束", () => {
  assert.equal(mentionQuery("看看 @src/a.ts 的实现", 16), null);
});

test("mentionQuery 没有 @ 时返回 null", () => {
  assert.equal(mentionQuery("普通问题", 4), null);
});
