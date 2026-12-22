package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestReworkReadsAndEditsPendingWorktree(t *testing.T) {
	rig, mgr, _ := newEditRig(t)
	ctx := t.Context()
	task := seedEditTask(t, rig, "running")
	write := rig.chat.withWorktreeWriteTools(ctx, task, nil)
	if _, err := write(ctx, "write_worktree_file", []byte(`{"path":"hello.txt","content":"first"}`)); err != nil {
		t.Fatal(err)
	}
	if changed, err := mgr.FinishTaskWorktree(ctx, task.ProjectID, task.TaskID); err != nil || !changed {
		t.Fatalf("pending: %v %v", changed, err)
	}
	dir, err := mgr.WorktreePath(ctx, task.ProjectID, task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	task.RetryCount++
	handler := rig.chat.withWorktreeWriteTools(ctx, task, rig.chat.workspaceTools(task.ProjectID, nil, dir))
	if text, err := handler(ctx, "read_file", []byte(`{"path":"hello.txt"}`)); err != nil || !strings.Contains(text, "first") {
		t.Fatalf("read draft: %q %v", text, err)
	}
	if _, err := handler(ctx, "edit_worktree_file", []byte(`{"path":"hello.txt","old_text":"first","new_text":"second"}`)); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "hello.txt")); err != nil || string(data) != "second" {
		t.Fatalf("rework: %q %v", data, err)
	}
	other := seedEditTask(t, rig, "running")
	if _, err := mgr.AcquireLease(ctx, other.ProjectID, other.TaskID, other.RevisionID); !errors.Is(err, gitws.ErrLeaseHeld) {
		t.Fatalf("other task: %v", err)
	}
	if err := mgr.ReleaseLease(ctx, task.ProjectID, task.TaskID); err != nil {
		t.Fatal(err)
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
			rig.chat.finish(task, 1, tc.out, nil, false)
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

func TestEditServiceMixedFeatureAndCleanupGroups(t *testing.T) {
	rig, mgr, edits := newEditRig(t)
	ctx := t.Context()

	lines := make([]string, 30)
	for i := range lines {
		lines[i] = fmt.Sprintf("line-%02d", i+1)
	}
	orig := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(rig.project.RootPath, "mixed.txt"), []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	rev, err := rig.projects.RefreshRevision(ctx, rig.project.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	task := seedEditTask(t, rig, "waiting_approval")
	task.RevisionID = rev.RevisionID
	task.BaseRevID = &rev.RevisionID
	if err := rig.db.WriteTx(ctx, func(tx *sql.Tx) error { return rig.db.UpdateTask(ctx, tx, task) }); err != nil {
		t.Fatal(err)
	}
	lease, err := mgr.AcquireLease(ctx, task.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	lines[2] = "line-03-feature"
	lines[26] = "line-27-cleanup"
	if err := writeWorktreeContent(lease.WorktreePath, "mixed.txt", []byte(strings.Join(lines, "\n")+"\n")); err != nil {
		t.Fatal(err)
	}

	view, err := edits.GetWorktreeDiff(ctx, task.ProjectID, task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Files) != 1 || len(view.Files[0].Hunks) != 2 {
		t.Fatalf("expected 1 file with 2 hunks, got %+v", view)
	}
	oldPreview := view.PreviewHash
	if err := edits.SetHunkGroup(ctx, task.ProjectID, task.TaskID, oldPreview, view.Files[0].Hunks[1].ID, gitws.GroupCleanup); err != nil {
		t.Fatal(err)
	}
	if _, err := edits.ComputeSelectionHash(ctx, task.ProjectID, task.TaskID, oldPreview, view.AllIDs); !errors.Is(err, errWorktreePreviewChanged) {
		t.Fatalf("previous classification was accepted: %v", err)
	}
	view, err = edits.GetWorktreeDiff(ctx, task.ProjectID, task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	h0, h1 := view.Files[0].Hunks[0], view.Files[0].Hunks[1]
	if h0.Group != gitws.GroupFeature || h1.Group != gitws.GroupCleanup {
		t.Fatalf("expected feature + cleanup groups, got %q and %q", h0.Group, h1.Group)
	}
	featureHash, err := edits.ComputeSelectionHash(ctx, task.ProjectID, task.TaskID, view.PreviewHash, []string{h0.ID})
	if err != nil {
		t.Fatal(err)
	}
	if featureHash == view.SelectionHash {
		t.Fatal("selecting only feature hunk must change selection hash")
	}
	if _, err := edits.ApplySelectedHunks(ctx, ApplyHunksInput{
		ProjectID:             task.ProjectID,
		TaskID:                task.TaskID,
		Actor:                 "reviewer",
		SelectedIDs:           []string{h0.ID},
		ExpectedPreviewHash:   view.PreviewHash,
		ExpectedSelectionHash: featureHash,
	}); err != nil {
		t.Fatalf("ApplySelectedHunks(feature only): %v", err)
	}
	applied, err := os.ReadFile(filepath.Join(rig.project.RootPath, "mixed.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(applied), "line-03-feature") || strings.Contains(string(applied), "line-27-cleanup") || !strings.Contains(string(applied), "line-27\n") {
		t.Fatalf("unexpected mixed apply result: %q", string(applied))
	}

	badTask := seedEditTask(t, rig, "waiting_approval")
	badTask.ConfigJSON = []byte(`{"hunk_groups":{"mixed.txt#1":"invalid"}}`)
	if _, err := parseTaskGroupedDiff([]byte("diff --git a/mixed.txt b/mixed.txt\n"), badTask); err == nil {
		t.Fatal("expected error for invalid hunk group")
	}
}
