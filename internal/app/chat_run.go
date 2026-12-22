// 一轮提问的执行与落库：execute 把 runner 从启动跑到结束，run 把它产生的事件按序成批写进数据库，
// 并在结束时写下任务的终态。

package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/coding"
	"yuanjian/internal/knowledge"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/piworker"
	"yuanjian/internal/store"
)

const (
	maxChatSteps     = 40
	chatRunTimeout   = 10 * time.Minute
	deltaFlushWindow = 100 * time.Millisecond
)

type chatOutcome struct {
	result *piworker.TurnResult
	err    error
	code   string
}

type chatEvent struct{ kind, text string }

// execute 跑完一轮提问：读出锁定版本的文件清单，向代理登记本次运行，启动 runner 并发送输入。
// 工具只读，模型请求只能经代理发出。
// 结束后 runner 一定被关闭：关闭时的异常与提问本身的错误分开报告。
func (s *ChatService) execute(ctx context.Context, task *store.Task, session *store.Session, model ModelConfig,
	base *url.URL, text string, emit func(chatEvent)) chatOutcome {
	files, err := revisionFiles(ctx, s.db, task.RevisionID)
	if err != nil {
		return chatOutcome{err: err, code: "revision_read_failed"}
	}
	token := rand.Text()
	proxyURL, err := s.proxy.RegisterRun(modelproxy.RunGuard{RunToken: token, TaskID: task.TaskID,
		SessionID: session.SessionID, Provider: model.Provider, UpstreamBase: base.Scheme + "://" + base.Host,
		MaxSteps: maxChatSteps, MaxDuration: chatRunTimeout})
	if err != nil {
		return chatOutcome{err: err, code: "proxy_register_failed"}
	}
	defer s.proxy.RevokeRun(token)

	// 工具调用与结果分头到达：由 journal 对上号并补齐摘要，界面才看得到每次调用读了什么、为什么被拒。
	journal := newToolJournal()
	allowedTools := []string{"read_file", "list_dir"}
	var worktree string
	if task.Kind == kindCodingChat && task.RetryCount > 0 {
		worktree, err = s.runtime.EditManager.WorktreePath(ctx, task.ProjectID, task.TaskID)
		if err != nil {
			return chatOutcome{err: err, code: "worktree_unavailable"}
		}
	}
	handler := s.workspaceTools(task.ProjectID, files, worktree)
	if s.runtime.StaticGraphTools {
		allowedTools = append(allowedTools, graphToolNames[:]...)
		handler = s.withGraphTools(ctx, task, handler)
	}
	systemPrompt := "Help the user understand the project. Only read files using the provided read-only tools."
	if session.Mode == "coding" && s.runtime.EditManager != nil {
		allowedTools = append(allowedTools, worktreeWriteToolNames[:]...)
		handler = s.withWorktreeWriteTools(ctx, task, handler)
		systemPrompt = "Help the user understand and edit the project. File edits go to an isolated worktree via write_worktree_file or edit_worktree_file and require user approval before applying."
	}
	if session.Mode == "coding" && s.runtime.CodingFlags.EnableReuseGuide {
		allowedTools = append(allowedTools, reuseToolName)
		handler = s.withReuseTool(ctx, task, handler)
		systemPrompt += "\n\nBefore writing new helpers or abstractions, call find_reusable_symbols({\"intent\": \"<keywords>\", \"target_dir\": \"<optional dir>\", \"limit\": 10}) to check existing non-deprecated implementations and reuse them instead of duplicating logic."
	}
	if session.Mode == "coding" && (s.runtime.CodingFlags.EnableContextRanking || s.runtime.CodingFlags.EnableKnowledge) {
		var l2Rules, l3l4 []coding.KnowledgeSnippet
		if s.runtime.CodingFlags.EnableKnowledge {
			if rows, err := knowledge.SearchActive(ctx, s.db, task.ProjectID, []string{"L2"}, "", 10); err == nil {
				for _, r := range rows {
					l2Rules = append(l2Rules, coding.KnowledgeSnippet{EntryID: r.EntryID, Layer: r.Layer, Title: r.Title, Content: r.Body})
				}
			}
			if rows, err := knowledge.SearchActive(ctx, s.db, task.ProjectID, []string{"L3", "L4"}, text, 8); err == nil {
				for _, r := range rows {
					l3l4 = append(l3l4, coding.KnowledgeSnippet{EntryID: r.EntryID, Layer: r.Layer, Title: r.Title, Content: r.Body})
				}
			}
		}
		if s.runtime.CodingFlags.EnableContextRanking {
			if err := analyzer.EnsureCallGraph(ctx, s.db, task.ProjectID, task.RevisionID); err != nil {
				log.Printf("app: ensure call graph for task %s: %v", task.TaskID, err)
			}
		}
		if bundle, err := coding.BuildContext(ctx, coding.ContextRequest{
			DB:             s.db,
			ProjectID:      task.ProjectID,
			RevisionID:     task.RevisionID,
			Query:          text,
			MentionedPaths: extractMentions(text),
			Flags:          s.runtime.CodingFlags,
			Signals:        s.runtime.CoverageSignals.Get(task.ProjectID),
			L2Rules:        l2Rules,
			L3L4Snippets:   l3l4,
		}); err == nil {
			systemPrompt += formatContextMap(bundle)
			systemPrompt += formatKnowledgeBlock(bundle.L2Rules, bundle.L3L4Snippets)
		} else {
			log.Printf("app: build coding context for task %s: %v", task.TaskID, err)
		}
	}

	worker, err := piworker.Spawn(ctx, piworker.SpawnConfig{
		NodePath: s.runtime.NodePath, RunnerPath: s.runtime.RunnerPath,
		SessionDir: filepath.Dir(session.PISessionPath), PISessionFile: session.PISessionPath,
		ProjectID: session.ProjectID, SessionID: session.SessionID, Role: session.Role,
		Model: model.Model, API: model.API, ProxyURL: proxyURL + strings.TrimRight(base.EscapedPath(), "/"), RunToken: token,
		SystemPrompt: systemPrompt,
		AllowedTools: allowedTools,
	}, s.db, journal.observeTools(handler), journal.observeRunner(emit))
	if err != nil {
		return chatOutcome{err: err, code: "runner_start_failed"}
	}
	// 轮数上限与代理的步数上限是同一个数：runner 在第 maxChatSteps 轮后自己干净地停下（partial），
	// 而不是多要一轮、被代理以 429 拒掉后变成一次失败。
	result, promptErr := worker.Prompt(ctx, text, maxChatSteps)
	closeErr := errors.Join(worker.Close(), worker.ExitError())
	if promptErr != nil {
		code := "prompt_failed"
		switch {
		case errors.Is(promptErr, context.DeadlineExceeded):
			code = "prompt_timeout"
		case errors.Is(promptErr, piworker.ErrRunnerExited):
			code = "runner_exited"
		}
		return chatOutcome{err: errors.Join(promptErr, closeErr), code: code}
	}
	if closeErr != nil {
		return chatOutcome{err: closeErr, code: "runner_shutdown_failed"}
	}
	return chatOutcome{result: result}
}

func (s *ChatService) run(ctx context.Context, cancel context.CancelFunc, task *store.Task,
	session *store.Session, model ModelConfig, base *url.URL, text string) {
	var mu sync.Mutex
	var pending []chatEvent
	ready := make(chan struct{}, 1)
	finished := make(chan chatOutcome, 1)
	go func() {
		finished <- s.execute(ctx, task, session, model, base, text, func(ev chatEvent) {
			mu.Lock()
			pending = appendChatEvent(pending, ev)
			mu.Unlock()
			select {
			case ready <- struct{}{}:
			default:
			}
		})
	}()
	seq := int64(2)
	drain := func() error {
		mu.Lock()
		events := pending
		pending = nil
		mu.Unlock()
		if len(events) == 0 {
			return nil
		}
		writeCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := s.db.WriteTx(writeCtx, func(tx *sql.Tx) error {
			return s.appendEvents(writeCtx, tx, task.TaskID, seq, events)
		}); err != nil {
			return err
		}
		seq += int64(len(events))
		return nil
	}
	const (
		pendingEmpty = iota
		pendingDeltaOnly
		pendingImmediate
	)
	inspectPending := func() int {
		mu.Lock()
		defer mu.Unlock()
		if len(pending) == 0 {
			return pendingEmpty
		}
		for _, ev := range pending {
			if !isDeltaKind(ev.kind) {
				return pendingImmediate
			}
		}
		return pendingDeltaOnly
	}
	// 短窗口合批仅用于流式分片：避免长思考每秒写入上百条细碎 SQLite 行，同时保证工具事件与结束状态零延迟落库。
	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	timerArmed := false
	var writeErr error
	flush := func() {
		if timerArmed {
			timer.Stop()
			timerArmed = false
		}
		if writeErr == nil {
			writeErr = drain()
			if writeErr != nil {
				cancel()
			}
		}
	}
	for {
		select {
		case <-ready:
			if writeErr != nil {
				continue
			}
			switch inspectPending() {
			case pendingImmediate:
				flush()
			case pendingDeltaOnly:
				if !timerArmed {
					timer.Reset(deltaFlushWindow)
					timerArmed = true
				}
			}
		case <-timer.C:
			timerArmed = false
			flush()
		case out := <-finished:
			if timerArmed {
				timer.Stop()
				timerArmed = false
			}
			if writeErr == nil {
				writeErr = drain()
			}
			pendingWorktree := false
			if writeErr == nil && out.err == nil && s.runtime.EditManager != nil && task.Kind == kindCodingChat {
				cleanCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
				hasPending, wtErr := s.runtime.EditManager.FinishTaskWorktree(cleanCtx, task.ProjectID, task.TaskID)
				stop()
				if wtErr != nil {
					log.Printf("app: finish worktree for task %s: %v", task.TaskID, wtErr)
					out.err = wtErr
					out.code = "worktree_finalize_failed"
				} else if hasPending {
					pendingWorktree = true
					s.runWorktreeReviewLoop(ctx, task, session, model, base, &seq, func(ev chatEvent) {
						mu.Lock()
						pending = appendChatEvent(pending, ev)
						mu.Unlock()
						select {
						case ready <- struct{}{}:
						default:
						}
					})
					if writeErr == nil {
						writeErr = drain()
					}
				}
			}
			s.mu.Lock()
			delete(s.active, session.SessionID)
			s.mu.Unlock()
			s.finish(task, seq, out, writeErr, pendingWorktree)
			return
		}
	}
}

func isDeltaKind(kind string) bool {
	return kind == "text_delta" || kind == "thinking_delta"
}

func appendChatEvent(pending []chatEvent, ev chatEvent) []chatEvent {
	if n := len(pending); n > 0 && pending[n-1].kind == ev.kind && isDeltaKind(ev.kind) {
		pending[n-1].text += ev.text
		return pending
	}
	return append(pending, ev)
}

func (s *ChatService) appendEvents(ctx context.Context, tx *sql.Tx, taskID string, seq int64, events []chatEvent) error {
	for i, event := range events {
		payload, err := json.Marshal(event.text)
		if err != nil {
			return err
		}
		if err := s.db.AppendTaskEvent(ctx, tx, &store.TaskEvent{
			TaskID: taskID, Seq: seq + int64(i), Kind: event.kind, PayloadJSON: payload,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *ChatService) finish(task *store.Task, seq int64, out chatOutcome, writeErr error, pendingWorktree bool) {
	state, event := "failed", chatEvent{"error", out.code}
	switch {
	case writeErr != nil:
		event.text = "event_write_failed"
	case errors.Is(out.err, context.Canceled):
		state, event = "cancelled", chatEvent{"finished", "cancelled"}
	case out.err != nil:
		if runnerErr, ok := errors.AsType[*piworker.RunnerError](out.err); ok {
			event.text = runnerErr.Code
		}
	case out.result.StopReason == "end_turn":
		state, event = "completed", chatEvent{"finished", out.result.StopReason}
	default:
		state, event = "partial", chatEvent{"finished", out.result.StopReason}
	}
	if state == "failed" {
		// 底层原因只进本地日志（文件仅本机用户可读）；发给前端和模型的仍然只有错误码。
		cause := out.err
		if cause == nil {
			cause = writeErr
		}
		log.Printf("app: chat task %s failed: %s: %v", task.TaskID, event.text, cause)
	}
	if pendingWorktree {
		state, event = "waiting_approval", chatEvent{"approval_needed", task.TaskID}
	} else if s.runtime.EditManager != nil && task.Kind == kindCodingChat {
		cleanCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
		hasPending, err := s.runtime.EditManager.FinishTaskWorktree(cleanCtx, task.ProjectID, task.TaskID)
		stop()
		if err != nil {
			log.Printf("app: finish worktree for task %s: %v", task.TaskID, err)
			state, event = "failed", chatEvent{"error", "worktree_finalize_failed"}
		} else if hasPending {
			state, event = "waiting_approval", chatEvent{"approval_needed", task.TaskID}
		}
	}
	task.State = state
	if state != "waiting_approval" {
		ended := time.Now().UnixMilli()
		task.EndedAt = &ended
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		// 仅更新任务状态与结束时间，绝不用旧内存快照覆盖 config_json（含自动分组与分级评审结论）。
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state = ?, retry_count = ?, updated_at = ?, ended_at = ? WHERE task_id = ?`,
			task.State, task.RetryCount, time.Now().UnixMilli(), task.EndedAt, task.TaskID); err != nil {
			return err
		}
		return s.appendEvents(ctx, tx, task.TaskID, seq, []chatEvent{event})
	}); err != nil {
		log.Printf("app: record chat task %s completion: %v", task.TaskID, err)
	}
}
