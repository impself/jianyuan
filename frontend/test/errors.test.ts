import { test } from "node:test";
import assert from "node:assert/strict";
import { describeError, failureLabel, finishLabel, sendFailure, toolReasonLabel } from "../src/lib/errors.ts";

test("failureLabel 翻译已登记的错误码，没登记的原样显示", () => {
  assert.equal(failureLabel("runner_start_failed"), "pi-runner 启动失败");
  assert.equal(failureLabel("MODEL_HTTP_429"), "模型供应商限流（HTTP 429）");
  assert.equal(failureLabel("some_new_code"), "some_new_code");
});

test("toolReasonLabel 翻译稳定代码，没登记的原样显示", () => {
  assert.equal(toolReasonLabel("path_denied"), "路径不在允许范围或属于禁读文件");
  assert.equal(toolReasonLabel("binary_file"), "二进制文件不支持读取");
  assert.equal(toolReasonLabel("not_a_file"), "不是可读取的文件");
  assert.equal(toolReasonLabel(""), "已被工作区规则拒绝");
  assert.equal(toolReasonLabel("something_new"), "something_new");
});

test("sendFailure 把后端的拒绝原因换成中文，没登记的保留原文", () => {
  assert.equal(
    sendFailure(new Error('secrets: not found: configure a key for "zhipu" in settings')),
    "还没有可用的模型或密钥，请先到「设置」页配置。",
  );
  assert.equal(
    sendFailure(new Error("app: chat is closed or the session already has an active prompt")),
    "这个会话还有进行中的提问，请等它结束或先停止。",
  );
  assert.equal(sendFailure("something odd"), "发送失败：something odd");
});

test("finishLabel 不把内部词直接露给用户", () => {
  assert.equal(finishLabel("max_turns"), "已达到单次提问的步数上限");
  assert.equal(finishLabel("interrupted"), "应用上次退出时这个问题还没答完");
  assert.equal(finishLabel(""), "原因未知");
});

test("describeError 保留 Error 的消息，其余转成字符串", () => {
  assert.equal(describeError(new Error("boom")), "boom");
  assert.equal(describeError("plain"), "plain");
});
