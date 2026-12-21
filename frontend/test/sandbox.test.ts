import assert from "node:assert/strict";
import test from "node:test";

import {
  executionStatusLabel,
  executionStatusTone,
  formatContainerBadge,
  normalizeTerminalNewlines,
} from "../src/lib/sandbox.ts";

test("formatContainerBadge renders Docker, Podman and unavailable states", () => {
  const docker = formatContainerBadge({ backend: "docker", binary: "C:/docker.exe", version: "29.3.0", reason: "" });
  assert.equal(docker.ready, true);
  assert.equal(docker.label, "Docker 29.3.0 就绪");

  const podman = formatContainerBadge({ backend: "podman", binary: "C:/podman.exe", version: "", reason: "" });
  assert.equal(podman.ready, true);
  assert.equal(podman.label, "Podman 就绪");

  const none = formatContainerBadge({ backend: "none", binary: "", version: "", reason: "daemon stopped" });
  assert.equal(none.ready, false);
  assert.equal(none.label, "容器未启用");
  assert.match(none.hint, /daemon stopped/);
});

test("executionStatus helpers and CRLF normalization", () => {
  assert.equal(executionStatusTone("passed"), "ok");
  assert.equal(executionStatusTone("blocked"), "warn");
  assert.equal(executionStatusTone("failed"), "bad");
  assert.equal(executionStatusLabel("timeout"), "超时");
  assert.equal(normalizeTerminalNewlines("a\nb\r\nc\n"), "a\r\nb\r\nc\r\n");
});
