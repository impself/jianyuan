import { test } from "node:test";
import assert from "node:assert/strict";
import { describeError, failureLabel, toolReasonLabel } from "../src/lib/errors.ts";

test("failureLabel 翻译已登记的错误码，没登记的原样显示", () => {
  assert.equal(failureLabel("runner_start_failed"), "pi-runner 启动失败");
  assert.equal(failureLabel("MODEL_HTTP_429"), "模型供应商限流（HTTP 429）");
  assert.equal(failureLabel("some_new_code"), "some_new_code");
});

test("toolReasonLabel 翻译常见工作区拒绝原因", () => {
  assert.equal(toolReasonLabel("workspace: path denied"), "路径不在允许范围或属于禁读文件");
  assert.equal(toolReasonLabel("workspace: binary file"), "二进制文件不支持读取");
});

test("describeError 保留 Error 的消息，其余转成字符串", () => {
  assert.equal(describeError(new Error("boom")), "boom");
  assert.equal(describeError("plain"), "plain");
});
