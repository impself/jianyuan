import assert from "node:assert/strict";
import { test } from "node:test";
import { redactPath, redactText } from "../src/lib/redact.ts";

test("redactPath 在开启时遮罩 Windows 与 POSIX 绝对路径前缀", () => {
  assert.equal(redactPath("D:\\desktop\\jobs\\projects\\yuanjian", true), "…/projects/yuanjian");
  assert.equal(redactPath("/Users/alice/work/repo", true), "…/work/repo");
  assert.equal(redactPath("src/App.tsx", true), "src/App.tsx");
  assert.equal(redactPath("D:\\projects\\yuanjian", false), "D:\\projects\\yuanjian");
});

test("redactText 遮罩常见密钥前缀与 Bearer Token", () => {
  const sample = "Authorization: Bearer abcdefghijklmnopqrstuv and key sk-1234567890abcdef";
  const masked = redactText(sample, true);
  assert.match(masked, /Bearer ••••••/);
  assert.match(masked, /sk-1••••••/);
  assert.doesNotMatch(masked, /abcdefghijklmnopqrstuv/);
  assert.equal(redactText(sample, false), sample);
});
