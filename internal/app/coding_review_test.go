package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"yuanjian/internal/coding"
	"yuanjian/internal/gitws"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestDesktopReviewLoopReworksTwiceAndStopsForHuman(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runnerPath, err := filepath.Abs(filepath.Join("..", "..", "pi-runner", "dist", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runnerPath); err != nil {
		t.Skip("pi-runner bundle not built")
	}

	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootDir, "auth"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "auth", "token.go"), []byte("package auth\n\nfunc Verify(t string) bool { return t != \"\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Set("mock", "mock-key"); err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close(context.Background()) })

	var mu sync.Mutex
	editCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		hasToolResult := len(body.Messages) > 0 && strings.Contains(string(body.Messages[len(body.Messages)-1]), `"role":"tool"`)
		if hasToolResult {
			openaiChunk(w, `{"role":"assistant","content":"updated worktree"}`, "null")
			openaiChunk(w, `{}`, `"stop"`)
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		mu.Lock()
		editCalls++
		n := editCalls
		mu.Unlock()
		args, _ := json.Marshal(map[string]string{
			"path":    "auth/token.go",
			"content": "package auth\n\nfunc Verify(t string) bool { return len(t) > " + string(rune('0'+n)) + " }\n",
		})
		openaiChunk(w, toolCallDelta("tc_1", "write_worktree_file", string(args)), "null")
		openaiChunk(w, `{}`, `"tool_calls"`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	gitMgr, err := gitws.NewManager(db, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	project := &store.Project{RootPath: rootDir, Name: "review-loop", AllowedPaths: []string{"."}, DeniedPaths: []string{".env", ".git", "secrets"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.CreateRevision(ctx, db, project); err != nil {
		t.Fatal(err)
	}

	g3, err := coding.FlagsForGroup("G3")
	if err != nil {
		t.Fatal(err)
	}
	var reviewSessions []string
	chat := NewChatService(db, vault, proxy, ChatRuntime{
		NodePath: nodePath, RunnerPath: runnerPath, DataDir: dataDir,
		EditManager: gitMgr, CodingFlags: g3,
		ReviewModelFunc: func(_ context.Context, req coding.ReviewPromptRequest) (string, string, bool, error) {
			mu.Lock()
			reviewSessions = append(reviewSessions, req.SessionID)
			round := min(len(reviewSessions), coding.MaxReworkRounds+1)
			mu.Unlock()
			if len(req.Diff) != 1 || len(req.Diff[0].Hunks) == 0 || !strings.Contains(req.Diff[0].Hunks[0].Body, fmt.Sprintf("len(t) > %d", round)) {
				t.Errorf("review %d received stale content: %+v", round, req.Diff)
			}
			return "```json\n{\"verdict\":\"request_changes\",\"duplication_findings\":[],\"architecture_violations\":[{\"path\":\"auth/token.go\",\"rule_id\":\"L2-auth\",\"reason\":\"still weak\"}],\"leftover_dead_code\":[],\"security_risk_triggers\":[]}\n```", "reviewer-x", true, nil
		},
	})
	defer chat.Close()

	session, err := chat.OpenModeSession(ctx, project.ProjectID, "coding")
	if err != nil {
		t.Fatal(err)
	}
	model := ModelConfig{Provider: "mock", BaseURL: server.URL, Model: "mock-coder", API: "openai-completions"}
	taskID, err := chat.SendPrompt(ctx, session.SessionID, "strengthen auth token check", model)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(45 * time.Second)
	var task *store.Task
	for time.Now().Before(deadline) {
		task, err = db.GetTask(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if task.State != "running" && task.State != "queued" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if task == nil || task.State != "waiting_approval" {
		t.Fatalf("expected waiting_approval after rework cap, got %+v", task)
	}
	if task.RetryCount != coding.MaxReworkRounds {
		t.Fatalf("retry_count = %d, want %d", task.RetryCount, coding.MaxReworkRounds)
	}
	if len(reviewSessions) != coding.MaxReworkRounds+1 {
		t.Fatalf("expected %d independent reviewer runs (initial + 2 reworks), got %d", coding.MaxReworkRounds+1, len(reviewSessions))
	}
	if slices.Contains(reviewSessions, session.SessionID) {
		t.Fatalf("reviewer reused coding session %s: %v", session.SessionID, reviewSessions)
	}

	editSvc := NewEditService(db, gitMgr)
	view, err := editSvc.GetWorktreeDiff(ctx, project.ProjectID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Files) != 1 || !strings.Contains(view.Files[0].ModifiedContent, "len(t) > 3") {
		t.Fatalf("final worktree did not include both revisions: %+v", view.Files)
	}
	if view.Review == nil || view.Review.Report == nil || !view.Review.ReworkStopped || view.Review.ReworkCount != 2 {
		t.Fatalf("expected stopped review snapshot in WorktreeDiffView, got %+v", view.Review)
	}
	if view.Review.Report.ClassifiedTier != coding.Tier3 || !view.Review.Checks.NoContainer {
		t.Fatalf("expected Tier3 + no_container checks, got %+v", view.Review)
	}

	// 验证手动评审入口也可直接调用。
	manual, err := chat.RunManualReview(ctx, project.ProjectID, taskID, model)
	if err != nil || manual == nil || manual.Report == nil {
		t.Fatalf("RunManualReview failed: %+v err=%v", manual, err)
	}
}

// TestIndependentReviewerUsesOwnStepBudgetAndManualReviewWorks 不绕过 ReviewModelFunc 桩，
// 直接经 spawnIndependentReviewer -> ModelProxy -> pi-runner 回归修复 429（编码步数占满任务 MaxSteps）
// 与 403（waiting_approval 状态触发手动评审被任务态校验拒绝）两个生产问题。
func TestIndependentReviewerUsesOwnStepBudgetAndManualReviewWorks(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runnerPath, err := filepath.Abs(filepath.Join("..", "..", "pi-runner", "dist", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runnerPath); err != nil {
		t.Skip("pi-runner bundle not built")
	}

	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootDir, "auth"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "auth", "token.go"), []byte("package auth\n\nfunc Verify(t string) bool { return t != \"\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Set("mock", "mock-key"); err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close(context.Background()) })

	var mu sync.Mutex
	codingTurns := 0
	reviewHits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		joined := ""
		for _, m := range body.Messages {
			joined += string(m)
		}
		if strings.Contains(joined, "independent read-only code reviewer") {
			mu.Lock()
			reviewHits++
			mu.Unlock()
			reviewJSON := `{"verdict":"approve","duplication_findings":[],"architecture_violations":[],"leftover_dead_code":[],"security_risk_triggers":[]}`
			escaped, _ := json.Marshal(reviewJSON)
			openaiChunk(w, `{"role":"assistant","content":`+string(escaped)+`}`, "null")
			openaiChunk(w, `{}`, `"stop"`)
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		mu.Lock()
		codingTurns++
		turn := codingTurns
		mu.Unlock()
		switch turn {
		case 1:
			openaiChunk(w, toolCallDelta("tc_1", "list_dir", `{"path":"."}`), "null")
			openaiChunk(w, `{}`, `"tool_calls"`)
		case 2:
			openaiChunk(w, toolCallDelta("tc_2", "read_file", `{"path":"auth/token.go"}`), "null")
			openaiChunk(w, `{}`, `"tool_calls"`)
		case 3:
			args, _ := json.Marshal(map[string]string{
				"path":    "auth/token.go",
				"content": "package auth\n\nfunc Verify(t string) bool { return len(t) >= 8 }\n",
			})
			openaiChunk(w, toolCallDelta("tc_3", "write_worktree_file", string(args)), "null")
			openaiChunk(w, `{}`, `"tool_calls"`)
		default:
			openaiChunk(w, `{"role":"assistant","content":"done"}`, "null")
			openaiChunk(w, `{}`, `"stop"`)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	gitMgr, err := gitws.NewManager(db, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	project := &store.Project{RootPath: rootDir, Name: "review-proxy", AllowedPaths: []string{"."}, DeniedPaths: []string{".env", ".git", "secrets"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.CreateRevision(ctx, db, project); err != nil {
		t.Fatal(err)
	}
	g3, err := coding.FlagsForGroup("G3")
	if err != nil {
		t.Fatal(err)
	}
	chat := NewChatService(db, vault, proxy, ChatRuntime{
		NodePath: nodePath, RunnerPath: runnerPath, DataDir: dataDir,
		EditManager: gitMgr, CodingFlags: g3,
	})
	defer chat.Close()

	session, err := chat.OpenModeSession(ctx, project.ProjectID, "coding")
	if err != nil {
		t.Fatal(err)
	}
	model := ModelConfig{Provider: "mock", BaseURL: server.URL, Model: "mock-coder", API: "openai-completions"}
	taskID, err := chat.SendPrompt(ctx, session.SessionID, "harden Verify", model)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(45 * time.Second)
	var task *store.Task
	for time.Now().Before(deadline) {
		task, err = db.GetTask(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if task.State != "running" && task.State != "queued" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if task == nil || task.State != "waiting_approval" {
		t.Fatalf("expected waiting_approval, got %+v", task)
	}

	editSvc := NewEditService(db, gitMgr)
	view, err := editSvc.GetWorktreeDiff(ctx, project.ProjectID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Review == nil || view.Review.ReviewError != "" || view.Review.Report == nil || view.Review.Report.Verdict != "approve" {
		t.Fatalf("expected real auto review approve without error, got %+v", view.Review)
	}

	manual, err := chat.RunManualReview(ctx, project.ProjectID, taskID, model)
	if err != nil || manual == nil || manual.Report == nil || manual.Report.Verdict != "approve" {
		t.Fatalf("expected real manual review on waiting_approval to succeed, got %+v err=%v", manual, err)
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := proxy.Close(closeCtx); err != nil {
		t.Fatal(err)
	}

	var total, unsettled, reviewerCalls int
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT session_id, state FROM model_calls`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var sid, state string
		if err := rows.Scan(&sid, &state); err != nil {
			t.Fatal(err)
		}
		total++
		if state != "settled" {
			unsettled++
		}
		if sid != session.SessionID {
			reviewerCalls++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	hits := reviewHits
	mu.Unlock()
	if hits != 2 || reviewerCalls != 2 || total < 6 || unsettled != 0 {
		t.Fatalf("unexpected model call accounting: reviewHits=%d reviewerCalls=%d total=%d unsettled=%d", hits, reviewerCalls, total, unsettled)
	}
}
