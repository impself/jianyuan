package gitws

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"yuanjian/internal/store"
)

func TestApprovalRecoveryAfterProcessExit(t *testing.T) {
	if dir := os.Getenv("YUANJIAN_APPROVAL_TEST_DIR"); dir != "" {
		interruptedApprovalProcess(t, dir)
		return
	}
	env := newTestEnv(t)
	ctx := t.Context()
	root := t.TempDir()
	writeFile(t, root, "a.txt", "before a\n")
	writeFile(t, root, "b.txt", "before b\n")
	writeFile(t, root, "d.txt", "before d\n")
	project, rev := env.seedProject(t, root, false, nil, nil)
	task := env.seedTask(t, project.ProjectID, rev.RevisionID, "waiting_approval")
	if _, err := env.mgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID); err != nil {
		t.Fatal(err)
	}
	if err := env.db.Close(); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestApprovalRecoveryAfterProcessExit$")
	cmd.Env = append(os.Environ(), "YUANJIAN_APPROVAL_TEST_DIR="+env.dataDir, "YUANJIAN_APPROVAL_TEST_TASK="+task.TaskID)
	output, err := cmd.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 67 {
		t.Fatalf("expected abrupt process exit: %v (%s)", err, output)
	}
	db, err := store.Open(env.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mgr, err := NewManager(db, env.dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReleaseLease(ctx, project.ProjectID, task.TaskID); !errors.Is(err, ErrApprovalRecoveryPending) {
		t.Fatalf("pending lease could be released: %v", err)
	}
	writeFile(t, root, "c.txt", "user change\n")
	if _, err := mgr.RecoverApprovals(ctx); !errors.Is(err, ErrBaseFileModified) {
		t.Fatalf("expected conflict, got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(got) != "candidate a\n" {
		t.Fatalf("recovery already wrote files despite conflict: %q (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "c.txt")); err != nil || string(got) != "user change\n" {
		t.Fatalf("user change overwritten: %q (%v)", got, err)
	}
	writeFile(t, root, "c.txt", "candidate c\n")
	if n, err := mgr.RecoverApprovals(ctx); err != nil || n != 1 {
		t.Fatalf("recover = %d, %v", n, err)
	}
	for _, file := range []string{"a", "b", "d"} {
		if got, err := os.ReadFile(filepath.Join(root, file+".txt")); err != nil || string(got) != "before "+file+"\n" {
			t.Fatalf("%s after recovery = %q (%v)", file, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "c.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unapproved new file remains: %v", err)
	}
	if n, err := mgr.RecoverApprovals(ctx); err != nil || n != 0 {
		t.Fatalf("recovery repeated: %d, %v", n, err)
	}
	got, err := db.GetTask(ctx, task.TaskID)
	if err != nil || got.State != "waiting_approval" || got.RevisionID != rev.RevisionID {
		t.Fatalf("task state after recovery = %+v (%v)", got, err)
	}
	if _, err := mgr.WorktreeDiff(ctx, project.ProjectID, task.TaskID); err != nil {
		t.Fatalf("candidate worktree not available for approval: %v", err)
	}
}

func interruptedApprovalProcess(t *testing.T, dir string) {
	t.Helper()
	ctx := t.Context()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(db, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.GetTask(ctx, os.Getenv("YUANJIAN_APPROVAL_TEST_TASK"))
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.GetProject(ctx, task.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(project.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	plans := []filePlan{
		{path: "a.txt", hadOriginal: true, original: []byte("before a\n"), updated: []byte("candidate a\n"), origMode: 0o644},
		{path: "b.txt", hadOriginal: true, original: []byte("before b\n"), deleteFile: true, origMode: 0o644},
		{path: "c.txt", updated: []byte("candidate c\n"), origMode: 0o644},
		{path: "d.txt", hadOriginal: true, original: []byte("before d\n"), updated: []byte("candidate d\n"), origMode: 0o644},
	}
	if err := mgr.stageApprovalRecovery(ctx, project.ProjectID, task.TaskID, plans); err != nil {
		t.Fatal(err)
	}
	for _, plan := range plans[:3] {
		if err := applyFilePlan(root, plan); err != nil {
			t.Fatal(err)
		}
	}
	os.Exit(67)
}
