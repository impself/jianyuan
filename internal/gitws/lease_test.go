package gitws

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

type testEnv struct {
	db      *store.DB
	mgr     *Manager
	dataDir string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "元鉴 数据目录")
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	mgr, err := NewManager(db, dataDir, "")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return &testEnv{db: db, mgr: mgr, dataDir: dataDir}
}

func (e *testEnv) seedProject(t *testing.T, root string, isGit bool, allowed, denied []string) (*store.Project, *store.Revision) {
	t.Helper()
	ctx := t.Context()
	p := &store.Project{
		RootPath:     root,
		Name:         filepath.Base(root),
		IsGitRepo:    isGit,
		AllowedPaths: allowed,
		DeniedPaths:  denied,
	}
	if err := e.db.WriteTx(ctx, func(tx *sql.Tx) error { return e.db.CreateProject(ctx, tx, p) }); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	rev, err := workspace.CreateRevision(ctx, e.db, p)
	if err != nil {
		t.Fatalf("CreateRevision: %v", err)
	}
	return p, rev
}

func (e *testEnv) seedTask(t *testing.T, projectID, revID string, state string) *store.Task {
	t.Helper()
	ctx := t.Context()
	task := &store.Task{ProjectID: projectID, RevisionID: revID, Kind: "coding_edit", State: state}
	if err := e.db.WriteTx(ctx, func(tx *sql.Tx) error { return e.db.CreateTask(ctx, tx, task) }); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	return task
}

func writeFile(t *testing.T, base, rel, content string) {
	t.Helper()
	full := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func listTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	ctx := t.Context()
	mustGit(t, ctx, dir, "init", "--initial-branch=main")
	mustGit(t, ctx, dir, "config", "user.name", "Tester")
	mustGit(t, ctx, dir, "config", "user.email", "tester@example.com")
	mustGit(t, ctx, dir, "config", "core.autocrlf", "false")
}

func mustGit(t *testing.T, ctx context.Context, dir string, args ...string) string {
	t.Helper()
	out, err := RunGit(ctx, "", dir, args...)
	if err != nil {
		t.Fatalf("git %v in %s: %v", args, dir, err)
	}
	return string(out)
}

func TestResolveGitBinAndRunGit(t *testing.T) {
	gitBin, err := ResolveGitBin()
	if err != nil {
		t.Fatalf("ResolveGitBin: %v", err)
	}
	out, err := RunGit(t.Context(), gitBin, "", "--version")
	if err != nil || !strings.Contains(string(out), "git version") {
		t.Fatalf("RunGit --version: out=%q err=%v", string(out), err)
	}

	t.Setenv("YUANJIAN_GIT_BIN", filepath.Join(t.TempDir(), "missing-git.exe"))
	if _, err := ResolveGitBin(); !errors.Is(err, ErrGitNotFound) {
		t.Fatalf("expected ErrGitNotFound for invalid YUANJIAN_GIT_BIN, got %v", err)
	}
	t.Setenv("YUANJIAN_GIT_BIN", gitBin)
	got, err := ResolveGitBin()
	if err != nil || got != filepath.Clean(gitBin) {
		t.Fatalf("expected explicit git %q, got %q err=%v", gitBin, got, err)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RunGit(cancelled, gitBin, "", "--version"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestGitWorktreeDoesNotMaterializeUntrackedSymlinks(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	root := t.TempDir()
	initGitRepo(t, root)
	writeFile(t, root, "readme.txt", "public documentation\n")
	mustGit(t, ctx, root, "add", "readme.txt")
	mustGit(t, ctx, root, "commit", "-m", "baseline")
	if err := os.Symlink("readme.txt", filepath.Join(root, "reference.txt")); err != nil {
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD) {
			t.Skipf("creating a symbolic link requires Windows permission: %v", err)
		}
		t.Fatal(err)
	}
	writeFile(t, root, "notes.txt", "untracked regular file\n")
	project, rev := env.seedProject(t, root, true, nil, nil)
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "running")
	lease, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(lease.WorktreePath, "reference.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untracked link was copied: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(lease.WorktreePath, "notes.txt")); err != nil || string(got) != "untracked regular file\n" {
		t.Fatalf("untracked regular file = %q (%v)", got, err)
	}
	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, task.TaskID); err != nil {
		t.Fatal(err)
	}
}

func TestGitWorktreeCopySkipsDirectoryAliases(t *testing.T) {
	rootDir, copyDir := t.TempDir(), t.TempDir()
	writeFile(t, rootDir, "docs/readme.txt", "public documentation\n")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(rootDir, "reference"), filepath.Join(rootDir, "docs")).CombinedOutput(); err != nil {
		t.Fatalf("create directory junction: %v (%s)", err, out)
	}
	scope, err := workspace.NewScope(rootDir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	destination, err := os.OpenRoot(copyDir)
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	if copied, err := copyGitRegularFile(source, destination, scope, "reference/readme.txt"); err != nil || copied {
		t.Fatalf("directory alias must not be copied: %v (%v)", copied, err)
	}
	if copied, err := copyGitRegularFile(source, destination, scope, "docs/readme.txt"); err != nil || !copied {
		t.Fatalf("regular file must be copied: %v (%v)", copied, err)
	}
	if got := listTree(t, copyDir); !slices.Equal(got, []string{"docs", "docs/readme.txt"}) {
		t.Fatalf("copied paths: %v", got)
	}
}

func TestPlainDirShadowWorktreeZeroPollution(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := filepath.Join(t.TempDir(), "普通 目录")
	writeFile(t, root, "src/主程序.go", "package main\nfunc main() {}\n")
	writeFile(t, root, "README.md", "说明文档\r\n第二行\n")
	writeFile(t, root, ".env", "SECRET=do-not-copy\n")
	writeFile(t, root, "secrets/key.pem", "PRIVATE\n")
	before := listTree(t, root)

	project, rev := env.seedProject(t, root, false, []string{"."}, []string{".env", ".git", "secrets"})
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "running")

	lease, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plain directory must never contain .git, stat err=%v", err)
	}
	// Worktree 应保留中文路径与 CRLF 原始内容，且不含任何禁读文件。
	got, err := os.ReadFile(filepath.Join(lease.WorktreePath, "README.md"))
	if err != nil || string(got) != "说明文档\r\n第二行\n" {
		t.Fatalf("README mismatch: %q err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(lease.WorktreePath, "src", "主程序.go")); err != nil {
		t.Fatalf("missing chinese path in worktree: %v", err)
	}
	for _, denied := range []string{".env", "secrets/key.pem"} {
		if _, err := os.Stat(filepath.Join(lease.WorktreePath, filepath.FromSlash(denied))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("denied file %s leaked into shadow worktree", denied)
		}
	}

	// 在 Worktree 内修改文件并走完 Shelve -> Release。
	writeFile(t, lease.WorktreePath, "src/主程序.go", "package main\nfunc main() { println(\"ok\") }\n")
	diff, err := RunGit(ctx, "", lease.WorktreePath, "diff", "HEAD")
	if err != nil || !strings.Contains(string(diff), "主程序.go") {
		t.Fatalf("expected diff on chinese file, diff=%q err=%v", string(diff), err)
	}
	if _, err := env.mgr.ShelveDraft(ctx, project.ProjectID, task.TaskID, diff); err != nil {
		t.Fatalf("ShelveDraft: %v", err)
	}
	// 恢复再释放，确认全流程后原目录文件集合严格未变。
	resumed, gotPatch, err := env.mgr.ResumeDraft(ctx, project.ProjectID, task.TaskID)
	if err != nil || !bytes.Equal(gotPatch, diff) {
		t.Fatalf("ResumeDraft: err=%v patchEq=%v", err, bytes.Equal(gotPatch, diff))
	}
	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, task.TaskID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if _, err := os.Stat(resumed.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree dir still exists after release: %v", err)
	}
	if after := listTree(t, root); !slices.Equal(before, after) {
		t.Fatalf("plain directory mutated:\n before=%v\n after=%v", before, after)
	}
	// 验证影子仓 ref 已被清理。
	bare := env.mgr.shadowRepoPath(project.ProjectID)
	if _, err := RunGit(ctx, "", "", "--git-dir="+bare, "show-ref", "--verify", taskShadowRef(task.TaskID)); err == nil {
		t.Fatalf("expected shadow task ref to be removed after release")
	}
}

func TestReleaseLeaseReportsShadowRefFailure(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	root := t.TempDir()
	writeFile(t, root, "notes.txt", "notes\n")
	project, rev := env.seedProject(t, root, false, nil, nil)
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "running")
	lease, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	bare := env.mgr.shadowRepoPath(project.ProjectID)
	lock := taskShadowRef(task.TaskID) + ".lock"
	writeFile(t, bare, lock, "")
	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, task.TaskID); err == nil || !strings.Contains(err.Error(), "remove shadow reference") {
		t.Fatalf("release did not report Git error: %v", err)
	}
	if active, err := env.mgr.isLeaseActive(ctx, task.TaskID); err != nil || !active {
		t.Fatalf("lease = %v (%v), want retained for retry", active, err)
	}
	if err := os.Remove(filepath.Join(bare, filepath.FromSlash(lock))); err != nil {
		t.Fatal(err)
	}
	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, task.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lease.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree remains: %v", err)
	}
	if _, err := RunGit(ctx, "", "", "--git-dir="+bare, "show-ref", "--verify", taskShadowRef(task.TaskID)); err == nil {
		t.Fatal("shadow ref remains after successful retry")
	}
}

func TestGitRepoPreservesWorkingStateAndBlocksHooks(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := filepath.Join(t.TempDir(), "git 仓库")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, root)
	writeFile(t, root, "keep.txt", "base-keep\n")
	writeFile(t, root, "staged.txt", "base-staged\n")
	writeFile(t, root, "unstaged.txt", "base-unstaged\n")
	writeFile(t, root, "remove.txt", "base-remove\n")
	writeFile(t, root, ".env", "TRACKED_SECRET=1\n")
	writeFile(t, root, ".gitignore", "ignored.log\n")
	mustGit(t, ctx, root, "add", "-A")
	mustGit(t, ctx, root, "commit", "-m", "initial")

	// 注入恶意 hook 与 textconv，验证 RunGit / AcquireLease 绝不会执行它们。
	sentinel := filepath.Join(t.TempDir(), "hook-ran.txt")
	writeFile(t, root, ".git/hooks/pre-commit", "#!/bin/sh\necho pwned > \""+filepath.ToSlash(sentinel)+"\"\n")
	_ = os.Chmod(filepath.Join(root, ".git", "hooks", "pre-commit"), 0o755)
	writeFile(t, root, ".gitattributes", "*.txt diff=evil\n")
	mustGit(t, ctx, root, "config", "diff.evil.textconv", "cmd /c echo pwned > \""+sentinel+"\"")

	// 制造已暂存、已暂存强制添加(被 .gitignore 忽略)、未暂存、已删除、未跟踪五类用户现场。
	writeFile(t, root, "staged.txt", "user-staged\n")
	mustGit(t, ctx, root, "add", "staged.txt")
	writeFile(t, root, "ignored.log", "forced-added\n")
	mustGit(t, ctx, root, "add", "-f", "ignored.log")
	writeFile(t, root, "unstaged.txt", "user-unstaged\n")
	if err := os.Remove(filepath.Join(root, "remove.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "untracked-中文.txt", "user-untracked\n")

	statusBefore := mustGit(t, ctx, root, "status", "--porcelain=v1", "-uall")
	project, rev := env.seedProject(t, root, true, []string{"."}, []string{".env", ".git", "secrets"})
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "running")

	lease, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	// 确认 hook / textconv 均未触发。
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malicious git hook or textconv executed")
	}
	// 确认已跟踪的禁读文件在 Worktree 中已剔除，而原目录仍完好。
	if _, err := os.Stat(filepath.Join(lease.WorktreePath, ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tracked .env leaked into git worktree")
	}
	if _, err := os.Stat(filepath.Join(root, ".env")); err != nil {
		t.Fatalf("original .env must remain intact: %v", err)
	}
	// 确认用户全部未提交更改已叠加进 Worktree，且 Worktree 相对自己的基线 HEAD 是干净的。
	checks := map[string]string{
		"staged.txt":       "user-staged\n",
		"ignored.log":      "forced-added\n",
		"unstaged.txt":     "user-unstaged\n",
		"untracked-中文.txt": "user-untracked\n",
	}
	for rel, want := range checks {
		got, err := os.ReadFile(filepath.Join(lease.WorktreePath, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Fatalf("worktree %s = %q (err=%v), want %q", rel, string(got), err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(lease.WorktreePath, "remove.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted file remove.txt should not exist in worktree")
	}
	if dirty := strings.TrimSpace(mustGit(t, ctx, lease.WorktreePath, "status", "--porcelain")); dirty != "" {
		t.Fatalf("expected clean worktree baseline after commit, got %q", dirty)
	}

	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, task.TaskID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	statusAfter := mustGit(t, ctx, root, "status", "--porcelain=v1", "-uall")
	if statusAfter != statusBefore {
		t.Fatalf("original repo git status changed:\n before:\n%s\n after:\n%s", statusBefore, statusAfter)
	}
	if got, err := os.ReadFile(filepath.Join(root, "staged.txt")); err != nil || string(got) != "user-staged\n" {
		t.Fatalf("original staged.txt altered: %q err=%v", string(got), err)
	}
}

func TestGitRepoWithoutCommitsUsesShadowBase(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := t.TempDir()
	initGitRepo(t, root)
	writeFile(t, root, "hello.txt", "unborn\n")
	statusBefore := mustGit(t, ctx, root, "status", "--porcelain=v1", "-uall")

	project, rev := env.seedProject(t, root, true, []string{"."}, []string{".env", ".git", "secrets"})
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "running")
	lease, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatalf("AcquireLease on unborn repo: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(lease.WorktreePath, "hello.txt"))
	if err != nil || string(got) != "unborn\n" {
		t.Fatalf("unborn repo worktree hello.txt = %q err=%v", string(got), err)
	}
	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, task.TaskID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if statusAfter := mustGit(t, ctx, root, "status", "--porcelain=v1", "-uall"); statusAfter != statusBefore {
		t.Fatalf("unborn repo status changed: %q -> %q", statusBefore, statusAfter)
	}
}

func TestConcurrentAcquireLeaseExclusive8Goroutines(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := t.TempDir()
	writeFile(t, root, "app.go", "package app\n")
	project, rev := env.seedProject(t, root, false, nil, nil)

	const workers = 8
	tasks := make([]*store.Task, workers)
	for i := range tasks {
		tasks[i] = env.seedTask(t, project.ProjectID, rev.RevisionID, "running")
	}

	start := make(chan struct{})
	type outcome struct {
		taskID string
		lease  *Lease
		err    error
	}
	results := make([]outcome, workers)
	var wg sync.WaitGroup
	for i, task := range tasks {
		wg.Go(func() {
			<-start
			lease, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
			results[i] = outcome{taskID: task.TaskID, lease: lease, err: err}
		})
	}
	close(start)
	wg.Wait()

	var winner *Lease
	heldCount := 0
	for _, r := range results {
		switch {
		case r.err == nil:
			if winner != nil {
				t.Fatalf("more than one goroutine acquired lease: %s and %s", winner.TaskID, r.taskID)
			}
			winner = r.lease
		case errors.Is(r.err, ErrLeaseHeld):
			heldCount++
		default:
			t.Fatalf("unexpected error for task %s: %v", r.taskID, r.err)
		}
	}
	if winner == nil || heldCount != workers-1 {
		t.Fatalf("expected 1 winner and %d ErrLeaseHeld, got winner=%v held=%d", workers-1, winner, heldCount)
	}
	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, winner.TaskID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
}

func TestShelveAndResumeDraftLifecycle(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := t.TempDir()
	writeFile(t, root, "main.go", "package main\n")
	project, rev1 := env.seedProject(t, root, false, nil, nil)
	task1 := env.seedTask(t, project.ProjectID, rev1.RevisionID, "waiting_approval")
	task2 := env.seedTask(t, project.ProjectID, rev1.RevisionID, "running")

	lease1, err := env.mgr.AcquireLease(ctx, project.ProjectID, task1.TaskID, rev1.RevisionID)
	if err != nil {
		t.Fatalf("AcquireLease task1: %v", err)
	}
	patch := []byte("diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-package main\n+package demo\n")
	artID, err := env.mgr.ShelveDraft(ctx, project.ProjectID, task1.TaskID, patch)
	if err != nil {
		t.Fatalf("ShelveDraft: %v", err)
	}
	if _, err := os.Stat(lease1.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shelved worktree must be removed immediately: %v", err)
	}
	gotTask, err := env.db.GetTask(ctx, task1.TaskID)
	if err != nil || gotTask.State != "shelved" || gotTask.DraftArtID == nil || *gotTask.DraftArtID != artID {
		t.Fatalf("unexpected task1 after shelve: %+v err=%v", gotTask, err)
	}

	// task2 立刻可以抢占写锁。
	if _, err := env.mgr.AcquireLease(ctx, project.ProjectID, task2.TaskID, rev1.RevisionID); err != nil {
		t.Fatalf("task2 should acquire lease immediately after shelve: %v", err)
	}
	// 写锁被占时 ResumeDraft 返回 ErrLeaseHeld，且保持 task1 为 shelved。
	if _, _, err := env.mgr.ResumeDraft(ctx, project.ProjectID, task1.TaskID); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("expected ErrLeaseHeld while task2 holds lock, got %v", err)
	}
	if t1, _ := env.db.GetTask(ctx, task1.TaskID); t1.State != "shelved" {
		t.Fatalf("task1 must remain shelved, got %q", t1.State)
	}
	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, task2.TaskID); err != nil {
		t.Fatalf("ReleaseLease task2: %v", err)
	}

	// 基线变化后 ResumeDraft 拒绝恢复且不占写锁。
	writeFile(t, root, "main.go", "package changed\n")
	if _, err := workspace.CreateRevision(ctx, env.db, project); err != nil {
		t.Fatalf("CreateRevision rev2: %v", err)
	}
	if _, _, err := env.mgr.ResumeDraft(ctx, project.ProjectID, task1.TaskID); !errors.Is(err, ErrBaseRevisionChanged) {
		t.Fatalf("expected ErrBaseRevisionChanged, got %v", err)
	}
	if active, err := env.mgr.isLeaseActive(ctx, task1.TaskID); err != nil || active {
		t.Fatalf("task1 must not hold lease after base mismatch: active=%v err=%v", active, err)
	}

	// 恢复原基线内容并新建同内容版本后，ResumeDraft 成功恢复并置为 waiting_approval。
	writeFile(t, root, "main.go", "package main\n")
	rev3, err := workspace.CreateRevision(ctx, env.db, project)
	if err != nil {
		t.Fatalf("CreateRevision rev3: %v", err)
	}
	resumed, gotPatch, err := env.mgr.ResumeDraft(ctx, project.ProjectID, task1.TaskID)
	if err != nil {
		t.Fatalf("ResumeDraft after matching base: %v", err)
	}
	if resumed.BaseRevID != rev3.RevisionID || !bytes.Equal(gotPatch, patch) {
		t.Fatalf("unexpected resume result: lease=%+v patch=%q", resumed, string(gotPatch))
	}
	gotTask, err = env.db.GetTask(ctx, task1.TaskID)
	if err != nil || gotTask.State != "waiting_approval" {
		t.Fatalf("expected waiting_approval after resume, got %+v err=%v", gotTask, err)
	}
	if err := env.mgr.ReleaseLease(ctx, project.ProjectID, task1.TaskID); err != nil {
		t.Fatalf("ReleaseLease task1: %v", err)
	}
}

func TestRecoverOrphanWorktreesAndSecurityBoundaries(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := t.TempDir()
	writeFile(t, root, "a.txt", "ok\n")
	project, rev := env.seedProject(t, root, false, nil, nil)
	activeTask := env.seedTask(t, project.ProjectID, rev.RevisionID, "running")
	activeLease, err := env.mgr.AcquireLease(ctx, project.ProjectID, activeTask.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatalf("AcquireLease active: %v", err)
	}
	defer func() { _ = env.mgr.ReleaseLease(ctx, project.ProjectID, activeTask.TaskID) }()

	// 制造孤儿目录、指向外部目录的孤儿目录联接与遗留临时文件。
	orphanDir := filepath.Join(env.dataDir, worktreesDirName, "orphan-task-1")
	writeFile(t, orphanDir, "stale.txt", "leftover\n")
	externalDir := t.TempDir()
	writeFile(t, externalDir, "precious.txt", "do-not-delete\n")
	orphanJunction := filepath.Join(env.dataDir, worktreesDirName, "orphan-junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", orphanJunction, externalDir).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J orphan failed: %v (%s)", err, string(out))
	}
	orphanTmp := filepath.Join(env.dataDir, tmpDirName, tmpPrefix+"stage-leftover")
	writeFile(t, orphanTmp, "tmp.txt", "leftover\n")
	unrelatedTmp := filepath.Join(env.dataDir, tmpDirName, "other-module.txt")
	writeFile(t, filepath.Join(env.dataDir, tmpDirName), "other-module.txt", "keep\n")

	removed, err := env.mgr.RecoverOrphanWorktrees(ctx)
	if err != nil {
		t.Fatalf("RecoverOrphanWorktrees: %v", err)
	}
	if !slices.Contains(removed, orphanDir) || !slices.Contains(removed, orphanJunction) || !slices.Contains(removed, orphanTmp) {
		t.Fatalf("expected orphan dir, junction and tmp removed, got %v", removed)
	}
	if got, err := os.ReadFile(filepath.Join(externalDir, "precious.txt")); err != nil || string(got) != "do-not-delete\n" {
		t.Fatalf("external junction target was damaged: %q err=%v", string(got), err)
	}
	if _, err := os.Stat(activeLease.WorktreePath); err != nil {
		t.Fatalf("active worktree must be kept: %v", err)
	}
	if _, err := os.Stat(unrelatedTmp); err != nil {
		t.Fatalf("unrelated tmp file must be kept: %v", err)
	}

	// 非法 ID 拦截。
	for _, bad := range []string{"", ".", "..", "../escape", `a\b`, "a/b", "bad.", "bad ", "c:stream"} {
		if _, err := env.mgr.AcquireLease(ctx, project.ProjectID, bad, rev.RevisionID); err == nil {
			t.Errorf("expected invalid taskID %q rejected", bad)
		}
	}

	// 根路径被替换为目录联接后 AcquireLease 拒绝并自动释放锁。
	target := t.TempDir()
	linkRoot := filepath.Join(t.TempDir(), "swap-root")
	writeFile(t, linkRoot, "x.txt", "x\n")
	p2, r2 := env.seedProject(t, linkRoot, false, nil, nil)
	t2 := env.seedTask(t, p2.ProjectID, r2.RevisionID, "running")
	if err := os.RemoveAll(linkRoot); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", linkRoot, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J failed: %v (%s)", err, string(out))
	}
	if _, err := env.mgr.AcquireLease(ctx, p2.ProjectID, t2.TaskID, r2.RevisionID); !errors.Is(err, workspace.ErrRootChanged) {
		t.Fatalf("expected ErrRootChanged after junction swap, got %v", err)
	}
	if active, err := env.mgr.isLeaseActive(ctx, t2.TaskID); err != nil || active {
		t.Fatalf("lease must be rolled back on failed AcquireLease: active=%v err=%v", active, err)
	}
}

func TestShelveDraftArtifactCorruptionBlocked(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()

	root := t.TempDir()
	writeFile(t, root, "a.go", "package a\n")
	project, rev := env.seedProject(t, root, false, nil, nil)
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "running")

	if _, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID); err != nil {
		t.Fatal(err)
	}
	artID, err := env.mgr.ShelveDraft(ctx, project.ProjectID, task.TaskID, []byte("patch-data"))
	if err != nil {
		t.Fatal(err)
	}
	meta, err := env.db.GetArtifact(ctx, artID)
	if err != nil {
		t.Fatal(err)
	}
	artPath := filepath.Join(env.dataDir, "artifacts", filepath.FromSlash(meta.StoragePath))
	raw, err := os.ReadFile(artPath)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] ^= 0xff
	if err := os.WriteFile(artPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.mgr.ResumeDraft(ctx, project.ProjectID, task.TaskID); !errors.Is(err, store.ErrArtifactCorrupted) {
		t.Fatalf("expected ErrArtifactCorrupted, got %v", err)
	}
	if active, err := env.mgr.isLeaseActive(ctx, task.TaskID); err != nil || active {
		t.Fatalf("corrupted draft must not acquire lease: active=%v err=%v", active, err)
	}
	if got, _ := env.db.GetTask(ctx, task.TaskID); got.State != "shelved" {
		t.Fatalf("task must remain shelved on corrupted draft, got %s", got.State)
	}
}
