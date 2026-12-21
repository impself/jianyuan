package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"yuanjian/internal/gitws"
	"yuanjian/internal/piworker"
	"yuanjian/internal/store"
)

func seedEditTask(t *testing.T, rig *chatRig, state string) *store.Task {
	t.Helper()
	ctx := t.Context()
	rev, err := rig.db.LatestRevision(ctx, rig.project.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	task := &store.Task{Kind: kindCodingChat, State: state, ProjectID: rev.ProjectID, RevisionID: rev.RevisionID}
	if err := rig.db.WriteTx(ctx, func(tx *sql.Tx) error { return rig.db.CreateTask(ctx, tx, task) }); err != nil {
		t.Fatal(err)
	}
	return task
}

func TestApprovalRequiresCurrentPreview(t *testing.T) {
	rig, mgr, edits := newEditRig(t)
	ctx := t.Context()
	task := seedEditTask(t, rig, "running")
	lease, err := mgr.AcquireLease(ctx, task.ProjectID, task.TaskID, task.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := edits.GetWorktreeDiff(ctx, task.ProjectID, task.TaskID); !errors.Is(err, gitws.ErrApprovalNotReady) {
		t.Fatalf("running task preview accepted: %v", err)
	}
	if _, err := edits.ApplySelectedHunks(ctx, ApplyHunksInput{ProjectID: task.ProjectID, TaskID: task.TaskID}); !errors.Is(err, gitws.ErrApprovalNotReady) {
		t.Fatalf("running task approval accepted: %v", err)
	}
	if _, err := edits.ShelveDraft(ctx, task.ProjectID, task.TaskID); !errors.Is(err, gitws.ErrApprovalNotReady) {
		t.Fatalf("running task shelve accepted: %v", err)
	}
	if err := writeWorktreeContent(lease.WorktreePath, "hello.txt", []byte("first draft\n")); err != nil {
		t.Fatal(err)
	}
	task.State = "waiting_approval"
	if err := rig.db.WriteTx(ctx, func(tx *sql.Tx) error { return rig.db.UpdateTask(ctx, tx, task) }); err != nil {
		t.Fatal(err)
	}
	preview, err := edits.GetWorktreeDiff(ctx, task.ProjectID, task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeWorktreeContent(lease.WorktreePath, "hello.txt", []byte("second draft\n")); err != nil {
		t.Fatal(err)
	}
	fresh, err := edits.GetWorktreeDiff(ctx, task.ProjectID, task.TaskID)
	if err != nil || !slices.Equal(preview.AllIDs, fresh.AllIDs) || preview.PreviewHash == fresh.PreviewHash {
		t.Fatalf("same hunk IDs must have distinct preview hashes: %+v (%v)", fresh, err)
	}
	if _, err := edits.ComputeSelectionHash(ctx, task.ProjectID, task.TaskID, preview.PreviewHash, preview.AllIDs); !errors.Is(err, errWorktreePreviewChanged) {
		t.Fatalf("stale preview rehashed the new candidate: %v", err)
	}
	input := ApplyHunksInput{ProjectID: task.ProjectID, TaskID: task.TaskID, Actor: "tester", SelectedIDs: preview.AllIDs,
		ExpectedPreviewHash: preview.PreviewHash, ExpectedSelectionHash: preview.SelectionHash}
	if _, err := edits.ApplySelectedHunks(ctx, input); !errors.Is(err, errWorktreePreviewChanged) {
		t.Fatalf("stale preview accepted: %v", err)
	}
	path := filepath.Join(rig.project.RootPath, "hello.txt")
	if got, err := os.ReadFile(path); err != nil || string(got) != "WORKSPACE-FILE-CONTENT\n" {
		t.Fatalf("original = %q (%v)", got, err)
	}
	input.ExpectedPreviewHash, input.ExpectedSelectionHash = fresh.PreviewHash, fresh.SelectionHash
	if _, err := edits.ApplySelectedHunks(ctx, input); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "second draft\n" {
		t.Fatalf("approved file = %q (%v)", got, err)
	}
}

func TestFinishCodingTaskReconcilesWorktree(t *testing.T) {
	rig, mgr, edits := newEditRig(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name, tool, args, state string
		out                     chatOutcome
		refused                 bool
	}{
		{"refused edit", "edit_worktree_file", `{"path":"hello.txt","old_text":"absent","new_text":"updated"}`, "completed",
			chatOutcome{result: &piworker.TurnResult{StopReason: "end_turn"}}, true},
		{"identical write", "write_worktree_file", `{"path":"hello.txt","content":"WORKSPACE-FILE-CONTENT\n"}`, "cancelled",
			chatOutcome{err: context.Canceled}, false},
		{"cancelled with changes", "write_worktree_file", `{"path":"hello.txt","content":"draft\n"}`, "waiting_approval",
			chatOutcome{err: context.Canceled}, false},
		{"failed with changes", "write_worktree_file", `{"path":"hello.txt","content":"draft\n"}`, "waiting_approval",
			chatOutcome{err: context.DeadlineExceeded, code: "prompt_timeout"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := seedEditTask(t, rig, "running")
			handler := rig.chat.withWorktreeWriteTools(ctx, task, nil)
			if _, err := handler(ctx, tc.tool, json.RawMessage(tc.args)); (err != nil) != tc.refused {
				t.Fatalf("tool error = %v, want refused = %v", err, tc.refused)
			}
			if n := dbCount(t, rig.db, `SELECT COUNT(*) FROM worktree_leases`); n != 1 {
				t.Fatalf("expected one lease before finish, got %d", n)
			}
			rig.chat.finish(task, 1, tc.out, nil)
			got, err := rig.db.GetTask(ctx, task.TaskID)
			if err != nil || got.State != tc.state {
				t.Fatalf("finished task = %+v (%v), want %s", got, err, tc.state)
			}
			if tc.state == "waiting_approval" {
				if _, err := edits.ShelveDraft(ctx, task.ProjectID, task.TaskID); err != nil {
					t.Fatal(err)
				}
			}
			if n := dbCount(t, rig.db, `SELECT COUNT(*) FROM worktree_leases`); n != 0 {
				t.Fatalf("lease still held after finish or shelve: %d", n)
			}
		})
	}
	next := seedEditTask(t, rig, "running")
	if _, err := mgr.AcquireLease(ctx, next.ProjectID, next.TaskID, next.RevisionID); err != nil {
		t.Fatalf("next task cannot acquire lease: %v", err)
	}
	if err := mgr.ReleaseLease(ctx, next.ProjectID, next.TaskID); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverInterruptedWorktrees(t *testing.T) {
	rig, mgr, edits := newEditRig(t)
	ctx := t.Context()
	for _, tc := range []struct {
		state, want string
		change      bool
	}{{"running", "cancelled", false}, {"failed", "waiting_approval", true}} {
		task := seedEditTask(t, rig, tc.state)
		lease, err := mgr.AcquireLease(ctx, task.ProjectID, task.TaskID, task.RevisionID)
		if err != nil {
			t.Fatal(err)
		}
		if tc.change {
			if err := writeWorktreeContent(lease.WorktreePath, "hello.txt", []byte("keep draft\n")); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := rig.chat.RecoverInterrupted(ctx); err != nil || n != 1 {
			t.Fatalf("recover = %d, %v", n, err)
		}
		got, err := rig.db.GetTask(ctx, task.TaskID)
		if err != nil || got.State != tc.want {
			t.Fatalf("recovered task = %+v (%v), want %s", got, err, tc.want)
		}
		if tc.change {
			view, err := edits.GetWorktreeDiff(ctx, task.ProjectID, task.TaskID)
			if err != nil || len(view.Files) != 1 || view.Files[0].ModifiedContent != "keep draft\n" {
				t.Fatalf("recovered draft = %+v (%v)", view, err)
			}
			if _, err := edits.ShelveDraft(ctx, task.ProjectID, task.TaskID); err != nil {
				t.Fatal(err)
			}
		}
		if n := dbCount(t, rig.db, `SELECT COUNT(*) FROM worktree_leases`); n != 0 {
			t.Fatalf("lease still held after recover or shelve: %d", n)
		}
	}
}
