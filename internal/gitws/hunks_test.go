package gitws

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"yuanjian/internal/workspace"
)

func mustSelectionHash(t *testing.T, files []FileDiff, ids []string) string {
	t.Helper()
	hash, err := ComputeSelectionHash(files, ids)
	if err != nil {
		t.Fatalf("ComputeSelectionHash(%v): %v", ids, err)
	}
	return hash
}

func TestParseGroupedDiffAndSelectionHash(t *testing.T) {
	// 含删除 "-- " 注释行（在 unified diff 中呈 "--- "）以及 "+@@ " 文本，验证精确计数不会误截断。
	raw := strings.Join([]string{
		"diff --git a/src/示例.go b/src/示例.go",
		"index 1111111..2222222 100644",
		"--- a/src/示例.go",
		"+++ b/src/示例.go",
		"@@ -1,3 +1,3 @@",
		" line1",
		"--- old comment",
		"+@@ literal marker",
		" line3",
		"",
	}, "\n")

	files, err := ParseGroupedDiff([]byte(raw), GroupFeature)
	if err != nil {
		t.Fatalf("ParseGroupedDiff: %v", err)
	}
	if len(files) != 1 || files[0].Path != "src/示例.go" || len(files[0].Hunks) != 1 {
		t.Fatalf("unexpected parse result: %+v", files)
	}
	hk := files[0].Hunks[0]
	if hk.ID != "feature:src/示例.go:1" || hk.Adds != 1 || hk.Deletes != 1 {
		t.Fatalf("unexpected hunk metadata: %+v", hk)
	}

	if _, err := ParseGroupedDiff([]byte(raw), "other"); err == nil {
		t.Fatal("expected invalid group error")
	}
	if _, err := ComputeSelectionHash(files, nil); !errors.Is(err, ErrEmptySelection) {
		t.Fatalf("expected ErrEmptySelection, got %v", err)
	}
	if _, err := ComputeSelectionHash(files, []string{"feature:missing:1"}); !errors.Is(err, ErrHunkNotFound) {
		t.Fatalf("expected ErrHunkNotFound, got %v", err)
	}
	h1 := mustSelectionHash(t, files, []string{hk.ID})
	hDup := mustSelectionHash(t, files, []string{hk.ID, hk.ID})
	if h1 != hDup {
		t.Fatalf("duplicate IDs must produce same hash: %s vs %s", h1, hDup)
	}

	// 恶意路径穿越必须被解析层拦截。
	escapeDiff := "--- a/../../outside.txt\n+++ b/../../outside.txt\n@@ -1 +1 @@\n-a\n+b\n"
	if _, err := ParseGroupedDiff([]byte(escapeDiff), GroupFeature); !errors.Is(err, workspace.ErrPathDenied) {
		t.Fatalf("expected ErrPathDenied for escaping path, got %v", err)
	}

	// 连续两个不含 diff --git 行的标准 Unified Diff 文件也必须独立切分。
	multiPlain := "--- a/one.txt\n+++ b/one.txt\n@@ -1 +1 @@\n-1\n+2\n--- a/two.txt\n+++ b/two.txt\n@@ -1 +1 @@\n-a\n+b\n"
	multi, err := ParseGroupedDiff([]byte(multiPlain), GroupCleanup)
	if err != nil || len(multi) != 2 || multi[0].Path != "one.txt" || multi[1].Path != "two.txt" {
		t.Fatalf("expected 2 separate files from plain unified diff, got %+v err=%v", multi, err)
	}
}

func TestApplyPartialHunksAndFeatureCleanupIsolation(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := filepath.Join(t.TempDir(), "普通 工程")
	var origBuf strings.Builder
	for i := 1; i <= 20; i++ {
		switch i {
		case 2:
			origBuf.WriteString("unused_helper()\n")
		case 18:
			origBuf.WriteString("feature_target()\n")
		default:
			origBuf.WriteString("keep\n")
		}
	}
	orig := origBuf.String()
	writeFile(t, root, "app.txt", orig)
	writeFile(t, root, "crlf.txt", "a\r\nb\r\nnoeol")

	project, rev := env.seedProject(t, root, false, nil, nil)
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "waiting_approval")
	lease, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	// 先制造功能修改（改动第 18 行 + CRLF 末行 + 新建文件）得到 feature diff。
	featContent := strings.Replace(orig, "feature_target()\n", "feature_updated()\nextra_line()\n", 1)
	writeFile(t, lease.WorktreePath, "app.txt", featContent)
	writeFile(t, lease.WorktreePath, "crlf.txt", "a\r\nB\r\nnoeol")
	writeFile(t, lease.WorktreePath, "new_file.txt", "created\n")
	writeFile(t, lease.WorktreePath, "empty_new.txt", "")
	featRaw, err := env.mgr.WorktreeDiff(ctx, project.ProjectID, task.TaskID)
	if err != nil {
		t.Fatalf("WorktreeDiff feature: %v", err)
	}
	featFiles, err := ParseGroupedDiff(featRaw, GroupFeature)
	if err != nil {
		t.Fatalf("ParseGroupedDiff feature: %v", err)
	}

	// 另构造同一文件的 cleanup diff（删除第 2 行 unused_helper）。
	cleanupRaw := strings.Join([]string{
		"diff --git a/app.txt b/app.txt",
		"--- a/app.txt",
		"+++ b/app.txt",
		"@@ -1,4 +1,3 @@",
		" keep",
		"-unused_helper()",
		" keep",
		" keep",
		"",
	}, "\n")
	cleanupFiles, err := ParseGroupedDiff([]byte(cleanupRaw), GroupCleanup)
	if err != nil {
		t.Fatalf("ParseGroupedDiff cleanup: %v", err)
	}
	combined := append(slices.Clone(featFiles), cleanupFiles...)

	allIDs := []string{
		"feature:app.txt:1",
		"feature:crlf.txt:1",
		"feature:new_file.txt:1",
		"feature:empty_new.txt:1",
		"cleanup:app.txt:1",
	}
	oldHash := mustSelectionHash(t, combined, allIDs)

	// 取消勾选 cleanup Hunk 后，hash 必须立即变化，且使用旧 hash 应用必须被拒绝。
	featureOnlyIDs := allIDs[:4]
	featureHash := mustSelectionHash(t, combined, featureOnlyIDs)
	if featureHash == oldHash {
		t.Fatal("selection_hash must change when deselecting a hunk")
	}
	if _, err := env.mgr.ApplySelectedHunks(ctx, ApplyRequest{
		ProjectID:             project.ProjectID,
		TaskID:                task.TaskID,
		Actor:                 "tester",
		Files:                 combined,
		SelectedIDs:           featureOnlyIDs,
		ExpectedSelectionHash: oldHash,
		ReleaseLease:          true,
	}); !errors.Is(err, ErrSelectionHashMismatch) {
		t.Fatalf("expected ErrSelectionHashMismatch for stale hash, got %v", err)
	}

	// 用正确的 featureHash 应用：仅功能修改生效，cleanup 区块（unused_helper）保持未删。
	res, err := env.mgr.ApplySelectedHunks(ctx, ApplyRequest{
		ProjectID:             project.ProjectID,
		TaskID:                task.TaskID,
		Actor:                 "tester",
		Files:                 combined,
		SelectedIDs:           featureOnlyIDs,
		ExpectedSelectionHash: featureHash,
		ReleaseLease:          true,
	})
	if err != nil {
		t.Fatalf("ApplySelectedHunks feature only: %v", err)
	}
	if res.SelectionHash != featureHash || res.ApprovalID == "" {
		t.Fatalf("unexpected apply result: %+v", res)
	}
	gotApp, _ := os.ReadFile(filepath.Join(root, "app.txt"))
	if !strings.Contains(string(gotApp), "unused_helper()\n") || !strings.Contains(string(gotApp), "feature_updated()\nextra_line()\n") {
		t.Fatalf("app.txt should keep cleanup target and apply feature change, got:\n%s", string(gotApp))
	}
	gotCRLF, _ := os.ReadFile(filepath.Join(root, "crlf.txt"))
	if string(gotCRLF) != "a\r\nB\r\nnoeol" {
		t.Fatalf("CRLF/no-EOF bytes corrupted: %q", string(gotCRLF))
	}
	if gotNew, err := os.ReadFile(filepath.Join(root, "new_file.txt")); err != nil || string(gotNew) != "created\n" {
		t.Fatalf("new_file.txt = %q err=%v", string(gotNew), err)
	}
	if gotEmpty, err := os.ReadFile(filepath.Join(root, "empty_new.txt")); err != nil || len(gotEmpty) != 0 {
		t.Fatalf("empty_new.txt = %q err=%v", string(gotEmpty), err)
	}
	// 普通目录仍绝无 .git，且审批行与释放锁均已落库。
	if _, err := os.Stat(filepath.Join(root, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plain directory must never gain .git: %v", err)
	}
	var action, decision, targetRef string
	if err := env.db.ReadDB().QueryRowContext(ctx,
		`SELECT action, decision, target_ref FROM approvals WHERE approval_id = ?`, res.ApprovalID).
		Scan(&action, &decision, &targetRef); err != nil {
		t.Fatalf("query approval: %v", err)
	}
	if action != "apply_hunks" || decision != "approved" || targetRef != featureHash {
		t.Fatalf("unexpected approval row: %s %s %s", action, decision, targetRef)
	}
	if active, err := env.mgr.isLeaseActive(ctx, task.TaskID); err != nil || active {
		t.Fatalf("lease must be released after apply: active=%v err=%v", active, err)
	}
	if gotTask, _ := env.db.GetTask(ctx, task.TaskID); gotTask.State != "completed" {
		t.Fatalf("task state = %q, want completed", gotTask.State)
	}
}

func TestApplySelectedHunksConflictAndOverlapAndDelete(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := t.TempDir()
	writeFile(t, root, "target.go", "package p\nvar x = 1\n")
	writeFile(t, root, "gone.txt", "bye\n")
	project, rev := env.seedProject(t, root, false, nil, nil)
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "waiting_approval")

	lease, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, lease.WorktreePath, "target.go", "package p\nvar x = 2\n")
	if err := os.Remove(filepath.Join(lease.WorktreePath, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	raw, err := env.mgr.WorktreeDiff(ctx, project.ProjectID, task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	files, err := ParseGroupedDiff(raw, GroupFeature)
	if err != nil {
		t.Fatal(err)
	}

	// 同文件重叠 Hunk（feature 与 cleanup 改同一行）必须被拒绝。
	overlapCleanup, err := ParseGroupedDiff([]byte("--- a/target.go\n+++ b/target.go\n@@ -1,2 +1,2 @@\n package p\n-var x = 1\n+var x = 9\n"), GroupCleanup)
	if err != nil {
		t.Fatal(err)
	}
	overlapFiles := append(slices.Clone(files), overlapCleanup...)
	overlapIDs := []string{"feature:target.go:1", "cleanup:target.go:1"}
	overlapHash := mustSelectionHash(t, overlapFiles, overlapIDs)
	if _, err := env.mgr.ApplySelectedHunks(ctx, ApplyRequest{
		ProjectID:             project.ProjectID,
		TaskID:                task.TaskID,
		Actor:                 "tester",
		Files:                 overlapFiles,
		SelectedIDs:           overlapIDs,
		ExpectedSelectionHash: overlapHash,
		ReleaseLease:          true,
	}); !errors.Is(err, ErrHunkOverlap) {
		t.Fatalf("expected ErrHunkOverlap, got %v", err)
	}

	// 审批期间用户手改原文件任意 1 字节 -> 立即中止，原文件与 Worktree/写锁完整保留。
	userEdit := "package p\nvar x = 3\n"
	writeFile(t, root, "target.go", userEdit)
	bothIDs := []string{"feature:target.go:1", "feature:gone.txt:1"}
	bothHash := mustSelectionHash(t, files, bothIDs)
	if _, err := env.mgr.ApplySelectedHunks(ctx, ApplyRequest{
		ProjectID:             project.ProjectID,
		TaskID:                task.TaskID,
		Actor:                 "tester",
		Files:                 files,
		SelectedIDs:           bothIDs,
		ExpectedSelectionHash: bothHash,
		ReleaseLease:          true,
	}); !errors.Is(err, ErrBaseFileModified) {
		t.Fatalf("expected ErrBaseFileModified, got %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "target.go")); string(got) != userEdit {
		t.Fatalf("user edit overwritten on conflict: %q", string(got))
	}
	if _, err := os.Stat(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatalf("gone.txt must NOT be deleted when another file conflicted: %v", err)
	}
	if active, _ := env.mgr.isLeaseActive(ctx, task.TaskID); !active {
		t.Fatal("lease must stay held on conflict")
	}

	// 恢复原文件后应用删除 Hunk，验证文件被安全删除且 Worktree 释放。
	writeFile(t, root, "target.go", "package p\nvar x = 1\n")
	res, err := env.mgr.ApplySelectedHunks(ctx, ApplyRequest{
		ProjectID:             project.ProjectID,
		TaskID:                task.TaskID,
		Actor:                 "tester",
		Files:                 files,
		SelectedIDs:           bothIDs,
		ExpectedSelectionHash: bothHash,
		ReleaseLease:          true,
	})
	if err != nil {
		t.Fatalf("ApplySelectedHunks after restoring base: %v", err)
	}
	if !slices.Equal(res.AppliedFiles, []string{"target.go"}) || !slices.Equal(res.DeletedFiles, []string{"gone.txt"}) {
		t.Fatalf("unexpected applied/deleted: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(root, "gone.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("gone.txt should be deleted, err=%v", err)
	}
}

func TestApplySelectedHunksDeniesForbiddenPath(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := t.TempDir()
	writeFile(t, root, "ok.txt", "ok\n")
	project, rev := env.seedProject(t, root, false, []string{"."}, []string{".env", ".git", "secrets"})
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "waiting_approval")
	if _, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = env.mgr.ReleaseLease(ctx, project.ProjectID, task.TaskID) }()

	deniedDiff, err := ParseGroupedDiff([]byte("--- /dev/null\n+++ b/.env\n@@ -0,0 +1,1 @@\n+EVIL=1\n"), GroupFeature)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"feature:.env:1"}
	hash := mustSelectionHash(t, deniedDiff, ids)
	if _, err := env.mgr.ApplySelectedHunks(ctx, ApplyRequest{
		ProjectID:             project.ProjectID,
		TaskID:                task.TaskID,
		Actor:                 "tester",
		Files:                 deniedDiff,
		SelectedIDs:           ids,
		ExpectedSelectionHash: hash,
	}); !errors.Is(err, workspace.ErrPathDenied) {
		t.Fatalf("expected ErrPathDenied for .env apply, got %v", err)
	}
}
