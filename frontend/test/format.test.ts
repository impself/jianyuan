import assert from "node:assert/strict";
import { test } from "node:test";
import { formatBytes, relativeTime } from "../src/lib/format.ts";

const minute = 60_000;

test("formatBytes 在 1 KB 以下显示整数 B，以上显示一位小数的 KB", () => {
  assert.equal(formatBytes(0), "0 B");
  assert.equal(formatBytes(1023), "1023 B");
  assert.equal(formatBytes(1536), "1.5 KB");
});

test("relativeTime 按分钟、小时、天递进，不到一分钟算刚刚", () => {
  const now = Date.UTC(2026, 11, 18, 12, 0, 0);
  assert.equal(relativeTime(now - 30_000, now), "刚刚");
  assert.equal(relativeTime(now - 5 * minute, now), "5 分钟前");
  assert.equal(relativeTime(now - 3 * 60 * minute, now), "3 小时前");
  assert.equal(relativeTime(now - 2 * 24 * 60 * minute, now), "2 天前");
});

test("relativeTime 超过一周显示当天的月与日；来自将来或时钟回拨的时间按刚刚处理", () => {
  const now = Date.UTC(2026, 11, 18, 12, 0, 0);
  assert.equal(relativeTime(new Date(2026, 10, 1).getTime(), now), "11/1");
  assert.equal(relativeTime(now + minute, now), "刚刚");
});
