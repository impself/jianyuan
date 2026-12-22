package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"yuanjian/internal/coding"
	"yuanjian/internal/gitws"
	"yuanjian/internal/knowledge"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/piworker"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/store"
)

// TaskReviewSnapshot 保存在 tasks.config_json.graded_review 中，供 Diff 审批面板展示确定性检查与分级评审结果。
type TaskReviewSnapshot struct {
	Report             *coding.ReviewReport `json:"report,omitempty"`
	Checks             coding.CheckSummary  `json:"checks"`
	CheckExecutionID   string               `json:"check_execution_id,omitempty"`
	CheckLogArtifactID string               `json:"check_log_artifact_id,omitempty"`
	ReworkCount        int64                `json:"rework_count"`
	ReworkStopped      bool                 `json:"rework_stopped,omitempty"`
	ReviewError        string               `json:"review_error,omitempty"`
}

// runWorktreeReviewLoop 在编码修改生成待审批 Worktree 后依次执行：
// 伴随清理标注 -> 容器确定性检查 -> Highest-Tier-Wins 分级评审 -> 最多 2 轮自动返工。
// 调用时须仍持有 s.active[session.SessionID]，以便用户取消能立即终止返工。
func (s *ChatService) runWorktreeReviewLoop(
	ctx context.Context,
	task *store.Task,
	session *store.Session,
	model ModelConfig,
	base *url.URL,
	seq *int64,
	emit func(chatEvent),
) {
	if s.runtime.EditManager == nil || task.Kind != kindCodingChat {
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if s.runtime.CodingFlags.EnableReuseGuide {
			cleanCtx, stop := context.WithTimeout(ctx, 20*time.Second)
			if _, _, cleanErr := attachCompanionCleanup(cleanCtx, s.db, s.runtime.EditManager, task.ProjectID, task.TaskID, task.RevisionID); cleanErr != nil {
				log.Printf("app: companion cleanup for task %s: %v", task.TaskID, cleanErr)
			}
			stop()
		}
		if !s.runtime.CodingFlags.EnableAIReview {
			return
		}
		snap, report, err := s.executeSingleReview(ctx, task, session.SessionID, model, base, false)
		if err != nil {
			snap = &TaskReviewSnapshot{
				Checks:      snapChecks(snap),
				ReworkCount: task.RetryCount,
				ReviewError: err.Error(),
			}
			_ = persistTaskReviewSnapshot(context.Background(), s.db, task.ProjectID, task.TaskID, snap)
			s.appendSingleEvent(task.TaskID, seq, chatEvent{"review_failed", err.Error()})
			return
		}
		if err := persistTaskReviewSnapshot(context.Background(), s.db, task.ProjectID, task.TaskID, snap); err != nil {
			log.Printf("app: persist review snapshot for task %s: %v", task.TaskID, err)
		}
		s.appendSingleEvent(task.TaskID, seq, chatEvent{"review_completed", fmt.Sprintf("%s:%s", report.Tier, report.Verdict)})

		if report.Verdict != "request_changes" {
			return
		}
		if report.ShouldStopRework || task.RetryCount >= coding.MaxReworkRounds {
			snap.ReworkStopped = true
			_ = persistTaskReviewSnapshot(context.Background(), s.db, task.ProjectID, task.TaskID, snap)
			s.appendSingleEvent(task.TaskID, seq, chatEvent{"rework_stopped", "max_rework_rounds_reached"})
			return
		}

		if task.RetryCount == 0 && s.runtime.BeforeFirstRework != nil {
			dir, err := s.runtime.EditManager.WorktreePath(ctx, task.ProjectID, task.TaskID)
			if err == nil {
				err = s.runtime.BeforeFirstRework(dir)
			}
			if err != nil {
				snap.ReviewError = fmt.Sprintf("save first candidate: %v", err)
				if saveErr := persistTaskReviewSnapshot(ctx, s.db, task.ProjectID, task.TaskID, snap); saveErr != nil {
					log.Printf("app: save review: %v", saveErr)
				}
				s.appendSingleEvent(task.TaskID, seq, chatEvent{"review_failed", snap.ReviewError})
				return
			}
		}
		// 共享返工计数上限 2 轮：只更新 retry_count，避免旧内存快照覆盖 config_json 中的分组与评审元数据。
		task.RetryCount++
		if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
			_, execErr := tx.ExecContext(ctx, `UPDATE tasks SET retry_count = ?, updated_at = ? WHERE task_id = ? AND project_id = ?`,
				task.RetryCount, time.Now().UnixMilli(), task.TaskID, task.ProjectID)
			return execErr
		}); err != nil {
			log.Printf("app: increment retry_count for task %s: %v", task.TaskID, err)
			return
		}
		reworkPrompt := formatReworkPrompt(report, task.RetryCount)
		s.appendSingleEvent(task.TaskID, seq, chatEvent{"rework_requested", fmt.Sprintf("round %d/%d", task.RetryCount, coding.MaxReworkRounds)})

		out := s.execute(ctx, task, session, model, base, reworkPrompt, emit)
		if out.err != nil {
			log.Printf("app: rework round %d failed for task %s: %v", task.RetryCount, task.TaskID, out.err)
			snap.ReviewError = fmt.Sprintf("rework round %d failed: %v", task.RetryCount, out.err)
			_ = persistTaskReviewSnapshot(context.Background(), s.db, task.ProjectID, task.TaskID, snap)
			return
		}
	}
}

// RunManualReview 为 Tier 1 或评审失败的待审批任务手工触发一次独立只读评审。
func (s *ChatService) RunManualReview(ctx context.Context, projectID, taskID string, model ModelConfig) (*TaskReviewSnapshot, error) {
	if s.runtime.EditManager == nil {
		return nil, errors.New("app: worktree manager is unavailable")
	}
	base, err := model.endpoint()
	if err != nil {
		return nil, err
	}
	task, err := s.db.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task.ProjectID != projectID {
		return nil, fmt.Errorf("app: task %s does not belong to project %s", taskID, projectID)
	}
	if task.State != "waiting_approval" {
		return nil, gitws.ErrApprovalNotReady
	}
	codingSessionID := ""
	if task.SessionID != nil {
		codingSessionID = *task.SessionID
	}
	snap, _, reviewErr := s.executeSingleReview(ctx, task, codingSessionID, model, base, true)
	if reviewErr != nil {
		if snap == nil {
			snap = &TaskReviewSnapshot{ReworkCount: task.RetryCount}
		}
		snap.ReviewError = reviewErr.Error()
		_ = persistTaskReviewSnapshot(ctx, s.db, projectID, taskID, snap)
		return snap, reviewErr
	}
	if err := persistTaskReviewSnapshot(ctx, s.db, projectID, taskID, snap); err != nil {
		return snap, err
	}
	return snap, nil
}

func (s *ChatService) executeSingleReview(
	ctx context.Context,
	task *store.Task,
	codingSessionID string,
	codingModel ModelConfig,
	codingBase *url.URL,
	forceManual bool,
) (*TaskReviewSnapshot, *coding.ReviewReport, error) {
	rawDiff, err := s.runtime.EditManager.WorktreeDiff(ctx, task.ProjectID, task.TaskID)
	if err != nil {
		return nil, nil, err
	}
	files, err := parseTaskGroupedDiff(rawDiff, task)
	if err != nil {
		return nil, nil, err
	}
	project, err := s.db.GetProject(ctx, task.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	var wtPath string
	if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT worktree_path FROM worktree_leases WHERE project_id = ? AND task_id = ?`,
		task.ProjectID, task.TaskID).Scan(&wtPath); err != nil {
		return nil, nil, err
	}

	checks, execID, logArtID := s.runDeterministicChecks(ctx, task, project, wtPath)
	snap := &TaskReviewSnapshot{
		Checks:             checks,
		CheckExecutionID:   execID,
		CheckLogArtifactID: logArtID,
		ReworkCount:        task.RetryCount,
	}

	var l2Rules []coding.KnowledgeSnippet
	if s.runtime.CodingFlags.EnableKnowledge {
		if rows, kErr := knowledge.SearchActive(ctx, s.db, task.ProjectID, []string{"L2"}, "", 10); kErr == nil {
			for _, r := range rows {
				l2Rules = append(l2Rules, coding.KnowledgeSnippet{EntryID: r.EntryID, Layer: r.Layer, Title: r.Title, Content: r.Body})
			}
		}
	}

	runModel := s.runtime.ReviewModelFunc
	if runModel == nil {
		revModel, revBase := codingModel, codingBase
		hetero := false
		if s.runtime.ReviewModel != nil {
			if parsed, pErr := s.runtime.ReviewModel.endpoint(); pErr == nil {
				revModel, revBase = *s.runtime.ReviewModel, parsed
				hetero = revModel.Model != codingModel.Model || revModel.Provider != codingModel.Provider
			}
		}
		runModel = func(rctx context.Context, req coding.ReviewPromptRequest) (string, string, bool, error) {
			return s.spawnIndependentReviewer(rctx, task, req, revModel, revBase, hetero)
		}
	}

	report, err := coding.RunGradedReview(ctx, coding.ReviewRequest{
		DB:                s.db,
		DataDir:           s.runtime.DataDir,
		ProjectID:         task.ProjectID,
		RevisionID:        task.RevisionID,
		TaskKind:          task.Kind,
		CodingSessionID:   codingSessionID,
		CurrentRetryCount: int(task.RetryCount),
		ForceManual:       forceManual,
		Flags:             s.runtime.CodingFlags,
		Files:             files,
		Checks:            checks,
		L2Rules:           l2Rules,
		RunModel:          runModel,
	})
	if err != nil {
		return snap, nil, err
	}
	snap.Report = report
	snap.ReworkStopped = report.ShouldStopRework
	return snap, report, nil
}

func (s *ChatService) runDeterministicChecks(ctx context.Context, task *store.Task, project *store.Project, wtPath string) (coding.CheckSummary, string, string) {
	if s.runtime.ContainerRunner == nil {
		return coding.CheckSummary{NoContainer: true, Executed: false, Passed: false}, "", ""
	}
	img, cmd := s.detectChecksConfig(wtPath)
	if img == "" || len(cmd) == 0 {
		return coding.CheckSummary{NoContainer: true, Executed: false, Passed: false}, "", ""
	}
	res, err := s.runtime.ContainerRunner.RunIsolated(ctx, sandbox.ExecSpec{
		ProjectID:    task.ProjectID,
		TaskID:       task.TaskID,
		RevisionID:   task.RevisionID,
		Kind:         "test",
		WorkDir:      wtPath,
		ReadOnlyWork: true,
		AllowedPaths: project.AllowedPaths,
		DeniedPaths:  project.DeniedPaths,
		AllowNetwork: false,
		Image:        img,
		Command:      cmd,
		Timeout:      90 * time.Second,
	})
	if res == nil {
		return coding.CheckSummary{NoContainer: true, Executed: false, Passed: false, LogText: errString(err)}, "", ""
	}
	if res.Status == "blocked" {
		return coding.CheckSummary{NoContainer: true, Executed: false, Passed: false, LogText: res.Reason}, res.ExecutionID, res.OutputArtID
	}
	passed := res.Status == "passed" && res.ExitCode != nil && *res.ExitCode == 0
	return coding.CheckSummary{
		Executed:    true,
		Passed:      passed,
		NoContainer: false,
		LogText:     res.Reason,
	}, res.ExecutionID, res.OutputArtID
}

func (s *ChatService) detectChecksConfig(wtPath string) (string, []string) {
	if s.runtime.ReviewChecksImage != "" && len(s.runtime.ReviewChecksCommand) > 0 {
		return s.runtime.ReviewChecksImage, s.runtime.ReviewChecksCommand
	}
	if _, err := os.Stat(filepath.Join(wtPath, "go.mod")); err == nil {
		return "golang:1.24", []string{"go", "test", "./..."}
	}
	if _, err := os.Stat(filepath.Join(wtPath, "tests")); err == nil {
		return "python:3.12-slim", []string{"python", "-m", "unittest", "discover", "-s", "tests"}
	}
	return "", nil
}

func (s *ChatService) spawnIndependentReviewer(
	ctx context.Context,
	task *store.Task,
	req coding.ReviewPromptRequest,
	model ModelConfig,
	base *url.URL,
	heterogeneous bool,
) (string, string, bool, error) {
	token := rand.Text()
	// 独立评审使用新建的专属 SessionID；留空 TaskID 使 ModelProxy 按评审会话单独计步，
	// 避免编码阶段步数触发 429 YUANJIAN_LIMIT_REACHED，并允许 waiting_approval 状态下手动触发评审（不被拒为 403）。
	proxyURL, err := s.proxy.RegisterRun(modelproxy.RunGuard{
		RunToken: token, SessionID: req.SessionID,
		Provider: model.Provider, UpstreamBase: base.Scheme + "://" + base.Host,
		MaxSteps: 2, MaxDuration: 60 * time.Second,
	})
	if err != nil {
		return "", "", false, err
	}
	defer s.proxy.RevokeRun(token)

	var out strings.Builder
	sessionFile := filepath.Join(s.runtime.DataDir, "sessions", req.SessionID, "pi-session.jsonl")
	worker, err := piworker.Spawn(ctx, piworker.SpawnConfig{
		NodePath: s.runtime.NodePath, RunnerPath: s.runtime.RunnerPath,
		SessionDir: filepath.Dir(sessionFile), PISessionFile: sessionFile,
		ProjectID: task.ProjectID, SessionID: req.SessionID, Role: "reviewer",
		Model: model.Model, API: model.API,
		ProxyURL: proxyURL + strings.TrimRight(base.EscapedPath(), "/"), RunToken: token,
		SystemPrompt: `You are an independent read-only code reviewer. Return ONLY one JSON object matching {"verdict":"approve|warn|request_changes","duplication_findings":[{"path":"","hunk":0,"existing_symbol":"","reason":""}],"architecture_violations":[{"path":"","rule_id":"","reason":""}],"leftover_dead_code":[{"path":"","symbol":"","reason":""}],"security_risk_triggers":[{"category":"","path":"","line":0,"reason":""}]}.`,
		AllowedTools: []string{},
	}, s.db, func(context.Context, string, json.RawMessage) (string, error) {
		return "", errToolUnavailable
	}, func(ev piworker.RunnerEvent) {
		if ev.Type == piworker.EventTextDelta {
			out.WriteString(ev.Delta)
		}
	})
	if err != nil {
		return "", "", false, err
	}
	_, promptErr := worker.Prompt(ctx, formatReviewPromptText(req), 2)
	closeErr := errors.Join(worker.Close(), worker.ExitError())
	if promptErr != nil {
		return "", "", false, errors.Join(promptErr, closeErr)
	}
	return out.String(), model.Model, heterogeneous, closeErr
}

func formatReviewPromptText(req coding.ReviewPromptRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Review tier: %s. Deterministic checks executed=%v passed=%v no_container=%v.\n",
		req.Tier, req.Checks.Executed, req.Checks.Passed, req.Checks.NoContainer)
	if len(req.L2Rules) > 0 {
		b.WriteString("Active L2 rules:\n")
		for _, r := range req.L2Rules {
			fmt.Fprintf(&b, "- %s: %s\n", r.Title, r.Content)
		}
	}
	b.WriteString("Diff:\n")
	for _, f := range req.Diff {
		fmt.Fprintf(&b, "--- %s\n", f.Path)
		for _, h := range f.Hunks {
			b.WriteString(h.Body)
			b.WriteByte('\n')
		}
	}
	b.WriteString("Return strictly valid JSON only.")
	return b.String()
}

func formatReworkPrompt(report *coding.ReviewReport, round int64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Independent code review requested changes (rework round %d/%d). Fix the issues below in the isolated worktree using edit_worktree_file / write_worktree_file, keeping the diff minimal:\n", round, coding.MaxReworkRounds)
	for _, f := range report.DuplicationFindings {
		fmt.Fprintf(&b, "- [duplication] %s: reuse %s (%s)\n", f.Path, f.ExistingSymbol, f.Reason)
	}
	for _, f := range report.ArchitectureViolations {
		fmt.Fprintf(&b, "- [architecture:%s] %s: %s\n", f.RuleID, f.Path, f.Reason)
	}
	for _, f := range report.LeftoverDeadCode {
		fmt.Fprintf(&b, "- [dead_code] %s %s: %s\n", f.Path, f.Symbol, f.Reason)
	}
	for _, f := range report.SecurityRiskTriggers {
		fmt.Fprintf(&b, "- [security:%s] %s:%d %s\n", f.Category, f.Path, f.Line, f.Reason)
	}
	return b.String()
}

func persistTaskReviewSnapshot(ctx context.Context, db *store.DB, projectID, taskID string, snap *TaskReviewSnapshot) error {
	task, err := db.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(task.ConfigJSON, &config); err != nil {
		return err
	}
	if config == nil {
		config = map[string]json.RawMessage{}
	}
	encoded, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	config["graded_review"] = encoded
	persisted, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `UPDATE tasks SET config_json = ?, updated_at = ? WHERE task_id = ? AND project_id = ?`,
			string(persisted), time.Now().UnixMilli(), taskID, projectID)
		return execErr
	})
}

func (s *ChatService) appendSingleEvent(taskID string, seq *int64, ev chatEvent) {
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.db.WriteTx(wctx, func(tx *sql.Tx) error {
		return s.appendEvents(wctx, tx, taskID, *seq, []chatEvent{ev})
	}); err != nil {
		log.Printf("app: append event %s for %s: %v", ev.kind, taskID, err)
		return
	}
	*seq++
}

func snapChecks(snap *TaskReviewSnapshot) coding.CheckSummary {
	if snap == nil {
		return coding.CheckSummary{NoContainer: true}
	}
	return snap.Checks
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
