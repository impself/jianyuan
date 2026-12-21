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
	"strings"
	"sync"
	"testing"

	"yuanjian/internal/store"
)

func TestMultipleSessionsIsolatedConcurrentContextAndLifecycle(t *testing.T) {
	rig := newChatRig(t)
	ctx := t.Context()

	// 上游按会话首条提问回显唯一标记，同时核验各自上下文里绝不混入另一会话的提示。
	var mu sync.Mutex
	seenByMarker := map[string]string{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		joined := ""
		for _, m := range body.Messages {
			joined += m.Role + ":" + string(m.Content) + "\n"
		}
		reply := "unknown"
		switch {
		case strings.Contains(joined, "ALPHA-ONLY") && !strings.Contains(joined, "BETA-ONLY"):
			reply = "REPLY-ALPHA"
			mu.Lock()
			seenByMarker["alpha"] = joined
			mu.Unlock()
		case strings.Contains(joined, "BETA-ONLY") && !strings.Contains(joined, "ALPHA-ONLY"):
			reply = "REPLY-BETA"
			mu.Lock()
			seenByMarker["beta"] = joined
			mu.Unlock()
		default:
			t.Errorf("cross-session context leak or missing marker: %s", joined)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		openaiChunk(w, fmt.Sprintf(`{"role":"assistant","content":%q}`, reply), "null")
		openaiChunk(w, `{}`, `"stop"`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	sA, err := rig.chat.CreateModeSession(ctx, rig.project.ProjectID, "coding")
	if err != nil {
		t.Fatal(err)
	}
	sB, err := rig.chat.CreateModeSession(ctx, rig.project.ProjectID, "coding")
	if err != nil {
		t.Fatal(err)
	}
	if sA.SessionID == sB.SessionID || sA.PISessionPath == sB.PISessionPath {
		t.Fatalf("expected distinct sessions and pi_session_path: %+v vs %+v", sA, sB)
	}

	// 并发向同一项目同一模式的两条会话发送提问，验证后台互不阻塞、上下文完全隔离。
	model := rig.model(upstream.URL)
	tA, err := rig.chat.SendPrompt(ctx, sA.SessionID, "ALPHA-ONLY first question about architecture and details that exceeds thirty-six characters", model)
	if err != nil {
		t.Fatalf("send A: %v", err)
	}
	tB, err := rig.chat.SendPrompt(ctx, sB.SessionID, "BETA-ONLY concise question", model)
	if err != nil {
		t.Fatalf("send B: %v", err)
	}

	// 在途期间拒绝删除运行中会话。
	if _, err := rig.chat.DeleteSession(ctx, sA.SessionID); !errors.Is(err, ErrSessionBusy) {
		// 若极快完成则跳过忙态断言，仅在任务仍处于 running 时要求拒绝。
		if task, getErr := rig.db.GetTask(ctx, tA); getErr == nil && task.State == "running" {
			t.Fatalf("expected ErrSessionBusy deleting running session, got %v", err)
		}
	}

	readTaskStream(t, rig.server, tA)
	readTaskStream(t, rig.server, tB)

	if seenByMarker["alpha"] == "" || seenByMarker["beta"] == "" {
		t.Fatalf("expected both sessions to hit upstream independently: alpha=%q beta=%q", seenByMarker["alpha"], seenByMarker["beta"])
	}

	hA, err := rig.chat.ListHistory(ctx, sA.SessionID)
	if err != nil || len(hA) != 1 || hA[0].TaskID != tA {
		t.Fatalf("unexpected history A: %+v err=%v", hA, err)
	}
	hB, err := rig.chat.ListHistory(ctx, sB.SessionID)
	if err != nil || len(hB) != 1 || hB[0].TaskID != tB {
		t.Fatalf("unexpected history B: %+v err=%v", hB, err)
	}

	// 列表含自动标题（超长带省略号）与轮数统计。
	list, err := rig.chat.ListModeSessions(ctx, rig.project.ProjectID, "coding")
	if err != nil || len(list) != 2 {
		t.Fatalf("ListModeSessions = %+v, err=%v", list, err)
	}
	var sumA, sumB SessionSummary
	for _, item := range list {
		if item.SessionID == sA.SessionID {
			sumA = item
		} else if item.SessionID == sB.SessionID {
			sumB = item
		}
	}
	if sumA.TurnCount != 1 || sumA.CustomTitle || !strings.HasSuffix(sumA.Title, "…") {
		t.Fatalf("unexpected auto title for A: %+v", sumA)
	}
	if sumB.TurnCount != 1 || sumB.Title != "BETA-ONLY concise question" {
		t.Fatalf("unexpected auto title for B: %+v", sumB)
	}

	// 手动重命名 + 清空回退自动标题。
	if err := rig.chat.RenameSession(ctx, sA.SessionID, "  架构\n排查  "); err != nil {
		t.Fatal(err)
	}
	list, _ = rig.chat.ListModeSessions(ctx, rig.project.ProjectID, "coding")
	if list[0].SessionID != sA.SessionID || list[0].Title != "架构 排查" || !list[0].CustomTitle {
		t.Fatalf("expected renamed session A at top, got %+v", list)
	}
	if reopened, err := rig.chat.OpenModeSession(ctx, rig.project.ProjectID, "coding"); err != nil || reopened.SessionID != sA.SessionID {
		t.Fatalf("OpenModeSession should reopen most recent active session A, got %+v err=%v", reopened, err)
	}
	if err := rig.chat.RenameSession(ctx, sA.SessionID, "   "); err != nil {
		t.Fatal(err)
	}
	list, _ = rig.chat.ListModeSessions(ctx, rig.project.ProjectID, "coding")
	if list[0].CustomTitle || !strings.HasPrefix(list[0].Title, "ALPHA-ONLY") {
		t.Fatalf("clearing title should fall back to auto title, got %+v", list[0])
	}

	// 删除无历史空会话：物理删除并清理独立目录。
	sEmpty, err := rig.chat.CreateModeSession(ctx, rig.project.ProjectID, "coding")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(sEmpty.PISessionPath), 0o755); err != nil {
		t.Fatal(err)
	}
	archived, err := rig.chat.DeleteSession(ctx, sEmpty.SessionID)
	if err != nil || archived {
		t.Fatalf("empty session delete = (%v, %v), want (false, nil)", archived, err)
	}
	if _, err := rig.db.GetSession(ctx, sEmpty.SessionID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected empty session physically deleted, got %v", err)
	}
	if _, err := os.Stat(filepath.Dir(sEmpty.PISessionPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty session directory removed, stat err=%v", err)
	}

	// 删除含历史与 model_calls 账本的会话 A：仅归档隐藏，账本完整保留，且拒绝继续提问。
	archived, err = rig.chat.DeleteSession(ctx, sA.SessionID)
	if err != nil || !archived {
		t.Fatalf("history session delete = (%v, %v), want (true, nil)", archived, err)
	}
	if _, err := rig.chat.SendPrompt(ctx, sA.SessionID, "should fail", model); err == nil {
		t.Fatal("expected SendPrompt to reject archived session")
	}
	var callsA int
	if err := rig.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls WHERE session_id = ?`, sA.SessionID).Scan(&callsA); err != nil || callsA == 0 {
		t.Fatalf("expected model_calls preserved for archived session, got %d err=%v", callsA, err)
	}
	reopened, err := rig.chat.OpenModeSession(ctx, rig.project.ProjectID, "coding")
	if err != nil || reopened.SessionID != sB.SessionID {
		t.Fatalf("OpenModeSession should skip archived A and return B, got %+v err=%v", reopened, err)
	}
	// 待审批任务也必须阻止归档/删除。
	pendingTask := seedEditTask(t, rig, "waiting_approval")
	if err := rig.db.WriteTx(ctx, func(tx *sql.Tx) error {
		pendingTask.SessionID = &sB.SessionID
		return rig.db.UpdateTask(ctx, tx, pendingTask)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.chat.DeleteSession(ctx, sB.SessionID); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy for session with waiting_approval task, got %v", err)
	}
}
