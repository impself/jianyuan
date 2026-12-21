import assert from "node:assert/strict";
import test from "node:test";

import type { DiffFileView } from "../bindings/yuanjian/internal/app/models.ts";
import {
  classifyDiffError,
  collectAllHunkIDs,
  groupHunks,
  monacoLanguage,
  toggleGroupSelection,
  toggleHunkSelection,
} from "../src/lib/diffSelection.ts";

const sampleFiles: DiffFileView[] = [
  {
    path: "internal/app/demo.go",
    old_path: "internal/app/demo.go",
    new_path: "internal/app/demo.go",
    new_file: false,
    deleted: false,
    binary: false,
    file_header: "",
    original_content: "",
    modified_content: "",
    truncated: false,
    hunks: [
      {
        id: "feature:internal/app/demo.go:1",
        path: "internal/app/demo.go",
        old_path: "internal/app/demo.go",
        new_path: "internal/app/demo.go",
        index: 1,
        group: "feature",
        header: "@@ -1,2 +1,3 @@",
        old_start: 1,
        old_count: 2,
        new_start: 1,
        new_count: 3,
        body: "",
        adds: 1,
        deletes: 0,
        new_file: false,
        deleted: false,
      },
      {
        id: "cleanup:internal/app/demo.go:1",
        path: "internal/app/demo.go",
        old_path: "internal/app/demo.go",
        new_path: "internal/app/demo.go",
        index: 1,
        group: "cleanup",
        header: "@@ -10,2 +10,1 @@",
        old_start: 10,
        old_count: 2,
        new_start: 10,
        new_count: 1,
        body: "",
        adds: 0,
        deletes: 1,
        new_file: false,
        deleted: false,
      },
    ],
  },
];

test("groupHunks and independent toggle keep feature and cleanup decoupled", () => {
  const grouped = groupHunks(sampleFiles);
  assert.equal(grouped.feature.length, 1);
  assert.equal(grouped.cleanup.length, 1);

  const all = collectAllHunkIDs(sampleFiles);
  assert.equal(all.length, 2);

  const withoutCleanup = toggleGroupSelection(all, grouped.cleanup, false);
  assert.deepEqual(withoutCleanup, ["feature:internal/app/demo.go:1"]);

  const restored = toggleHunkSelection(withoutCleanup, "cleanup:internal/app/demo.go:1", true);
  assert.equal(restored.length, 2);
  assert.deepEqual(toggleHunkSelection(restored, "feature:internal/app/demo.go:1", false), ["cleanup:internal/app/demo.go:1"]);
});

test("monacoLanguage maps common extensions and defaults to plaintext", () => {
  assert.equal(monacoLanguage("src/main.go"), "go");
  assert.equal(monacoLanguage("frontend/src/App.tsx"), "typescript");
  assert.equal(monacoLanguage("a/b/parser.cpp"), "cpp");
  assert.equal(monacoLanguage("Makefile"), "plaintext");
});

test("classifyDiffError identifies conflicts, stale hashes, and held leases", () => {
  assert.equal(classifyDiffError("gitws: base file modified since revision").kind, "conflict");
  assert.equal(classifyDiffError("gitws: base revision changed since draft was shelved").kind, "conflict");
  assert.equal(classifyDiffError("gitws: selection hash mismatch").kind, "hash");
  assert.equal(classifyDiffError("app: worktree preview changed").message, "候选改动已更新，请刷新预览并重新核对选区。");
  assert.equal(classifyDiffError("gitws: worktree lease is already held").kind, "lease");
  assert.equal(classifyDiffError("other error").kind, "generic");
});
