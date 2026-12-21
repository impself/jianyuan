package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"yuanjian/internal/gitws"
	"yuanjian/internal/store"
)

func newEditRig(t *testing.T) (*chatRig, *gitws.Manager, *EditService) {
	t.Helper()
	rig := newChatRig(t)
	gitMgr, err := gitws.NewManager(rig.db, rig.dataDir, "")
	if err != nil {
		t.Fatalf("gitws.NewManager: %v", err)
	}
	rig.chat.runtime.EditManager = gitMgr
	return rig, gitMgr, NewEditService(rig.db, gitMgr)
}

func TestCodingWorktreeWriteToolsAndEditServiceLifecycle(t *testing.T) {
	rig, gitMgr, edits := newEditRig(t)
	ctx := t.Context()

	type callSpec struct {
		id, name, args string
		wantErr        string
		wantOK         string
	}
	steps := []callSpec{
		{id: "c1", name: "write_worktree_file", args: `{"path":"../../outside.txt","content":"evil"}`, wantErr: "path denied"},
		{id: "c2", name: "write_worktree_file", args: `{"path":".env","content":"EVIL=1"}`, wantErr: "path denied"},
		{id: "c3", name: "write_worktree_file", args: `{"path":"src/demo.txt","content":"hello\nhello\n"}`, wantOK: "isolated worktree"},
		{id: "c4", name: "edit_worktree_file", args: `{"path":"src/demo.txt","old_text":"hello","new_text":"world"}`, wantErr: "match exactly once"},
		{id: "c5", name: "edit_worktree_file", args: `{"path":"hello.txt","old_text":"WORKSPACE-FILE-CONTENT","new_text":"UPDATED-CONTENT"}`, wantOK: "edited hello.txt"},
	}
	readAfterApply := callSpec{id: "check-revision", name: "read_file", args: `{"path":"hello.txt"}`, wantOK: "UPDATED-CONTENT"}

	var calls atomic.Int32
	var mu sync.Mutex
	var advertised []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(calls.Add(1)) - 1
		var req struct {
			Tools []struct {
				Function struct{ Name string }
			}
			Messages []struct {
				Role       string
				ToolCallID string `json:"tool_call_id"`
				Content    json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if idx == 0 {
			mu.Lock()
			for _, tool := range req.Tools {
				advertised = append(advertised, tool.Function.Name)
			}
			mu.Unlock()
		}
		var prev *callSpec
		if idx > 0 && idx <= len(steps) {
			prev = &steps[idx-1]
		} else if idx == len(steps)+2 {
			prev = &readAfterApply
		}
		if prev != nil {
			found := false
			for _, msg := range req.Messages {
				if msg.Role != "tool" || msg.ToolCallID != prev.id {
					continue
				}
				var content string
				if err := json.Unmarshal(msg.Content, &content); err != nil {
					t.Error(err)
				}
				if prev.wantErr != "" {
					found = strings.Contains(content, prev.wantErr)
				} else {
					found = strings.Contains(content, prev.wantOK)
				}
				if !found {
					t.Errorf("step %s unexpected tool result: %q", prev.id, content)
				}
				break
			}
			if !found {
				t.Errorf("missing tool result for %s", prev.id)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var st *callSpec
		if idx < len(steps) {
			st = &steps[idx]
		} else if idx == len(steps)+1 {
			st = &readAfterApply
		}
		if st != nil {
			openaiChunk(w, toolCallDelta(st.id, st.name, st.args), "null")
			openaiChunk(w, `{}`, `"tool_calls"`)
		} else {
			openaiChunk(w, `{"role":"assistant","content":"draft ready"}`, "null")
			openaiChunk(w, `{}`, `"stop"`)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	session := openMode(t, rig.chat, rig.project.ProjectID, "coding")
	taskID, err := rig.chat.SendPrompt(ctx, session.SessionID, "修改 hello.txt 并创建 src/demo.txt", rig.model(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	stream := readTaskStream(t, rig.server, taskID)
	if !strings.Contains(stream, "event: task_event") || !strings.Contains(stream, `"kind":"approval_needed"`) {
		t.Fatalf("expected approval_needed SSE event, got:\n%s", stream)
	}
	mu.Lock()
	gotTools := slices.Clone(advertised)
	mu.Unlock()
	if !slices.Contains(gotTools, "write_worktree_file") || !slices.Contains(gotTools, "edit_worktree_file") {
		t.Fatalf("coding mode must advertise worktree write tools, got %v", gotTools)
	}

	// 用户原目录绝未被改动，且无 .git。
	if raw, err := os.ReadFile(filepath.Join(rig.project.RootPath, "hello.txt")); err != nil || string(raw) != "WORKSPACE-FILE-CONTENT\n" {
		t.Fatalf("original hello.txt must remain untouched: %q err=%v", string(raw), err)
	}
	if _, err := os.Stat(filepath.Join(rig.project.RootPath, "src", "demo.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original src/demo.txt must not exist before approval")
	}
	if _, err := os.Stat(filepath.Join(rig.project.RootPath, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plain directory must never contain .git")
	}

	task, err := rig.db.GetTask(ctx, taskID)
	if err != nil || task.State != "waiting_approval" {
		t.Fatalf("expected waiting_approval, got %+v err=%v", task, err)
	}
	listed, err := edits.ListWorktreeTasks(ctx, rig.project.ProjectID)
	if err != nil || len(listed) != 1 || listed[0].TaskID != taskID || !listed[0].HasWorktree {
		t.Fatalf("unexpected ListWorktreeTasks: %+v err=%v", listed, err)
	}

	diffView, err := edits.GetWorktreeDiff(ctx, rig.project.ProjectID, taskID)
	if err != nil || len(diffView.Files) != 2 || len(diffView.AllIDs) != 2 {
		t.Fatalf("unexpected GetWorktreeDiff: %+v err=%v", diffView, err)
	}
	// 验证改选 Hunk 后 selection_hash 变化。
	helloID := "feature:hello.txt:1"
	helloHash, err := edits.ComputeSelectionHash(ctx, rig.project.ProjectID, taskID, diffView.PreviewHash, []string{helloID})
	if err != nil || helloHash == "" || helloHash == diffView.SelectionHash {
		t.Fatalf("ComputeSelectionHash mismatch: hello=%q full=%q err=%v", helloHash, diffView.SelectionHash, err)
	}

	// Shelve 释放写锁 -> 第二任务立即抢锁 -> 释放后 Resume 重放 Patch 保持 Diff 可见。
	if _, err := edits.ShelveDraft(ctx, rig.project.ProjectID, taskID); err != nil {
		t.Fatalf("ShelveDraft: %v", err)
	}
	otherTask := &store.Task{ProjectID: rig.project.ProjectID, RevisionID: task.RevisionID, Kind: "coding_edit", State: "running"}
	if err := rig.db.WriteTx(ctx, func(tx *sql.Tx) error { return rig.db.CreateTask(ctx, tx, otherTask) }); err != nil {
		t.Fatal(err)
	}
	if _, err := gitMgr.AcquireLease(ctx, rig.project.ProjectID, otherTask.TaskID, task.RevisionID); err != nil {
		t.Fatalf("second task should acquire lease after shelve: %v", err)
	}
	if err := gitMgr.ReleaseLease(ctx, rig.project.ProjectID, otherTask.TaskID); err != nil {
		t.Fatal(err)
	}
	resumed, err := edits.ResumeDraft(ctx, rig.project.ProjectID, taskID)
	if err != nil || resumed.Diff == nil || len(resumed.Diff.Files) != 2 {
		t.Fatalf("ResumeDraft should replay patch into worktree: %+v err=%v", resumed, err)
	}
	helloHash, err = edits.ComputeSelectionHash(ctx, rig.project.ProjectID, taskID, resumed.Diff.PreviewHash, []string{helloID})
	if err != nil {
		t.Fatal(err)
	}

	// 审批前手改原文件 1 字节 -> 冲突拦截。
	helloPath := filepath.Join(rig.project.RootPath, "hello.txt")
	if err := os.WriteFile(helloPath, []byte("USER-LOCAL-EDIT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := edits.ApplySelectedHunks(ctx, ApplyHunksInput{
		ProjectID:             rig.project.ProjectID,
		TaskID:                taskID,
		Actor:                 "tester",
		SelectedIDs:           []string{helloID},
		ExpectedPreviewHash:   resumed.Diff.PreviewHash,
		ExpectedSelectionHash: helloHash,
	}); !errors.Is(err, gitws.ErrBaseFileModified) {
		t.Fatalf("expected ErrBaseFileModified, got %v", err)
	}
	if raw, _ := os.ReadFile(helloPath); string(raw) != "USER-LOCAL-EDIT\n" {
		t.Fatalf("user local edit overwritten: %q", string(raw))
	}

	// 恢复原文件并只应用 hello.txt 的 Hunk：src/demo.txt 不落盘。
	if err := os.WriteFile(helloPath, []byte("WORKSPACE-FILE-CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := edits.ApplySelectedHunks(ctx, ApplyHunksInput{
		ProjectID:             rig.project.ProjectID,
		TaskID:                taskID,
		Actor:                 "tester",
		SelectedIDs:           []string{helloID},
		ExpectedPreviewHash:   resumed.Diff.PreviewHash,
		ExpectedSelectionHash: helloHash,
	})
	if err != nil {
		t.Fatalf("ApplySelectedHunks: %v", err)
	}
	if !slices.Equal(res.AppliedFiles, []string{"hello.txt"}) {
		t.Fatalf("unexpected applied files: %+v", res)
	}
	if raw, _ := os.ReadFile(helloPath); string(raw) != "UPDATED-CONTENT\n" {
		t.Fatalf("hello.txt not updated: %q", string(raw))
	}
	if _, err := os.Stat(filepath.Join(rig.project.RootPath, "src", "demo.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unselected src/demo.txt must not be applied")
	}
	if _, err := os.Stat(filepath.Join(rig.project.RootPath, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plain directory must never gain .git")
	}
	if n := dbCount(t, rig.db, `SELECT COUNT(*) FROM worktree_leases`); n != 0 {
		t.Fatalf("expected worktree_leases empty after apply, got %d", n)
	}
	latest, err := rig.db.LatestRevision(ctx, rig.project.ProjectID)
	if err != nil || res.Revision == nil || latest.RevisionID != res.Revision.RevisionID || latest.RevisionID == task.RevisionID {
		t.Fatalf("approved revision = %+v, latest = %+v (%v)", res.Revision, latest, err)
	}
	nextID, err := rig.chat.SendPrompt(ctx, session.SessionID, "再读一次 hello.txt", rig.model(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	_ = readTaskStream(t, rig.server, nextID)
	next, err := rig.db.GetTask(ctx, nextID)
	if err != nil || next.RevisionID != latest.RevisionID || next.State != "completed" || calls.Load() != int32(len(steps)+3) {
		t.Fatalf("second task must read approved revision: %+v (%v), calls=%d", next, err, calls.Load())
	}
}

func TestAuditModeExposesNoWriteTools(t *testing.T) {
	rig, _, _ := newEditRig(t)
	var seen []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		mu.Lock()
		for _, tool := range req.Tools {
			seen = append(seen, tool.Function.Name)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		openaiChunk(w, `{"role":"assistant","content":"audit read only"}`, "null")
		openaiChunk(w, `{}`, `"stop"`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	session := openMode(t, rig.chat, rig.project.ProjectID, "audit")
	taskID, err := rig.chat.SendPrompt(t.Context(), session.SessionID, "只读审查", rig.model(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	_ = readTaskStream(t, rig.server, taskID)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"read_file", "list_dir"}) {
		t.Fatalf("audit mode must only expose read-only tools, got %v", seen)
	}
}
