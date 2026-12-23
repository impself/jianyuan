import assert from "node:assert/strict";
import test from "node:test";

import { parsePatchFilesJSON, parsePatchProofSpecsJSON, splitShellArgs } from "../src/lib/patchProof.ts";
import { taskStateMeta, validityMeta, workItemStateMeta } from "../src/lib/status.ts";

test("status maps cover backend queued/completed/partial/needs_recheck enums", () => {
  assert.equal(workItemStateMeta("queued").label, "排队中");
  assert.equal(workItemStateMeta("completed").label, "已完成");
  assert.equal(workItemStateMeta("pending").label, "待处理");
  assert.equal(workItemStateMeta("done").label, "已完成");
  assert.equal(taskStateMeta("partial").label, "部分完成");
  assert.equal(validityMeta("needs_recheck").label, "待复核");
});

test("parsePatchProofSpecsJSON validates strict keys and forbids wildcard", () => {
  assert.deepEqual(parsePatchProofSpecsJSON("  "), { specs: null, error: null });

  const wildcard = parsePatchProofSpecsJSON(JSON.stringify({ "*": { PoCCommand: ["python3"], ExpectedPoCMarker: "M" } }));
  assert.equal(wildcard.specs, null);
  assert.match(wildcard.error ?? "", /通配符/);

  const mismatch = parsePatchProofSpecsJSON(
    JSON.stringify({ occA: { OccurrenceID: "occB", PoCCommand: ["python3"], ExpectedPoCMarker: "M" } }),
  );
  assert.equal(mismatch.specs, null);
  assert.match(mismatch.error ?? "", /不一致/);

  const missingCmd = parsePatchProofSpecsJSON(JSON.stringify({ occA: { ExpectedPoCMarker: "M" } }));
  assert.equal(missingCmd.specs, null);
  assert.match(missingCmd.error ?? "", /PoCCommand/);

  const ok = parsePatchProofSpecsJSON(
    JSON.stringify({
      occA: {
        Image: "python:3.12-slim",
        PoCFileRel: "poc.py",
        PoCContent: "print('V')",
        PoCCommand: ["python3", "-B", "poc.py"],
        ExpectedPoCMarker: "V",
        BaselineTestCmd: ["python3", "-B", "test_ok.py"],
        PatchFiles: { "a.py": "x = 1\n" },
      },
    }),
  );
  assert.equal(ok.error, null);
  assert.equal(ok.specs?.occA?.OccurrenceID, "occA");
  assert.equal(ok.specs?.occA?.PatchFiles?.["a.py"], "x = 1\n");
});

test("parsePatchFilesJSON rejects non-object and non-string entries", () => {
  assert.equal(parsePatchFilesJSON('["a.py"]').files, null);
  assert.notEqual(parsePatchFilesJSON('{"a.py": 123}').error, null);
  assert.deepEqual(parsePatchFilesJSON('{"a.py":"ok"}'), { files: { "a.py": "ok" }, error: null });
});

test("splitShellArgs preserves quoted arguments", () => {
  assert.deepEqual(splitShellArgs(`python3 -c "print('a b')" 'x y'`), ["python3", "-c", "print('a b')", "x y"]);
  assert.deepEqual(splitShellArgs("   "), []);
});
