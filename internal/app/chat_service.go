package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/modelproxy"
	"yuanjian/internal/piworker"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const maxChatSteps = 6

const latestRevisionSQL = `SELECT revision_id FROM revisions WHERE project_id = ?
	ORDER BY created_at DESC, revision_id DESC LIMIT 1`

type ChatRuntime struct{ NodePath, RunnerPath, DataDir string }

type ModelConfig struct{ Provider, BaseURL, Model, API string }

type ChatService struct {
	db      *store.DB
	vault   *secrets.Vault
	proxy   *modelproxy.Proxy
	runtime ChatRuntime
	mu      sync.Mutex
	active  map[string]context.CancelFunc
	closed  bool
	wg      sync.WaitGroup
}

func NewChatService(db *store.DB, vault *secrets.Vault, proxy *modelproxy.Proxy, runtime ChatRuntime) *ChatService {
	return &ChatService{db: db, vault: vault, proxy: proxy, runtime: runtime, active: make(map[string]context.CancelFunc)}
}

func (s *ChatService) OpenModeSession(ctx context.Context, projectID, mode string) (*store.Session, error) {
	if mode != "coding" && mode != "audit" {
		return nil, fmt.Errorf("app: unknown session mode %q", mode)
	}
	session := &store.Session{ProjectID: projectID, Mode: mode, Role: "main"}
	err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, latestRevisionSQL, projectID).Scan(&session.RevisionID); err != nil {
			return fmt.Errorf("app: find project revision: %w", err)
		}
		err := tx.QueryRowContext(ctx, `SELECT session_id FROM sessions
			WHERE project_id = ? AND mode = ? AND role = 'main'`, projectID, mode).Scan(&session.SessionID)
		if errors.Is(err, sql.ErrNoRows) {
			session.SessionID = ulid.Make().String()
			session.PISessionPath = filepath.Join(s.runtime.DataDir, "sessions", session.SessionID, "pi-session.jsonl")
			return s.db.CreateSession(ctx, tx, session)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET revision_id = ? WHERE session_id = ? AND revision_id <> ?`,
			session.RevisionID, session.SessionID, session.RevisionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.db.GetSession(ctx, session.SessionID)
}

func (s *ChatService) SaveDraft(ctx context.Context, sessionID, text string) error {
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE sessions SET draft_text = ?, updated_at = ? WHERE session_id = ?`,
			text, time.Now().UnixMilli(), sessionID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return store.ErrNotFound
		}
		return err
	})
}

// ChatEvent 是会话历史里的一条事件：序号、类型与文本载荷。
type ChatEvent struct {
	Seq  int64  `json:"seq"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// ChatTurn 是一次问答，对应一个任务；事件按序号升序。
type ChatTurn struct {
	TaskID string      `json:"task_id"`
	State  string      `json:"state"`
	Events []ChatEvent `json:"events"`
}

// maxHistoryTurns 是 ListHistory 一次返回的最近问答条数上限。
const maxHistoryTurns = 50

// ListHistory 返回会话最近的问答记录，用于界面刷新或重启后恢复对话。
// 它只读已落库的事件，不启动 pi-runner，也不触发任何模型调用。
func (s *ChatService) ListHistory(ctx context.Context, sessionID string) ([]ChatTurn, error) {
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT task_id, state FROM tasks
		WHERE session_id = ? ORDER BY created_at DESC, task_id DESC LIMIT ?`, sessionID, maxHistoryTurns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	turns := []ChatTurn{}
	for rows.Next() {
		var turn ChatTurn
		if err := rows.Scan(&turn.TaskID, &turn.State); err != nil {
			return nil, err
		}
		turns = append(turns, turn)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(turns) // 查询按时间倒序取最近若干条，展示时恢复成正序
	for i := range turns {
		events, err := s.db.ListTaskEvents(ctx, turns[i].TaskID, 0)
		if err != nil {
			return nil, err
		}
		turns[i].Events = make([]ChatEvent, 0, len(events))
		for _, event := range events {
			var text string
			if err := jsonv2.Unmarshal(event.PayloadJSON, &text); err != nil {
				return nil, fmt.Errorf("app: decode event %s/%d: %w", event.TaskID, event.Seq, err)
			}
			turns[i].Events = append(turns[i].Events, ChatEvent{Seq: event.Seq, Kind: event.Kind, Text: text})
		}
	}
	return turns, nil
}

// SendPrompt 登记任务后立即返回 ID，调用方可从 SSE 读取已提交的事件。
func (s *ChatService) SendPrompt(ctx context.Context, sessionID, text string, model ModelConfig) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("app: prompt is empty")
	}
	base, err := model.endpoint()
	if err != nil {
		return "", err
	}
	providers, err := s.vault.Providers()
	if err != nil {
		return "", err
	}
	if !slices.Contains(providers, model.Provider) {
		return "", fmt.Errorf("%w: configure a key for %q in settings", secrets.ErrSecretNotFound, model.Provider)
	}
	session, err := s.db.GetSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	task := &store.Task{ProjectID: session.ProjectID, SessionID: &session.SessionID,
		Kind: "coding_review", State: "running"}
	if session.Mode == "audit" {
		task.Kind = "audit_business"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.active[sessionID] != nil {
		return "", errors.New("app: chat is closed or the session already has an active prompt")
	}
	if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, latestRevisionSQL, session.ProjectID).Scan(&task.RevisionID); err != nil {
			return fmt.Errorf("app: lock project revision: %w", err)
		}
		if err := s.db.CreateTask(ctx, tx, task); err != nil {
			return err
		}
		return s.appendEvents(ctx, tx, task.TaskID, 1, []chatEvent{{"prompt", text}})
	}); err != nil {
		return "", err
	}
	runCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	s.active[sessionID] = cancel
	s.wg.Go(func() {
		defer cancel()
		s.run(runCtx, cancel, task, session, model, base, text)
	})
	return task.TaskID, nil
}

func (s *ChatService) CancelPrompt(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel := s.active[sessionID]; cancel != nil {
		cancel()
	}
}

// Close 取消全部在途提问并等待它们结束。它只由桌面壳在退出时调用，不暴露给前端。
//
//wails:ignore
func (s *ChatService) Close() {
	s.mu.Lock()
	s.closed = true
	for _, cancel := range s.active {
		cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (model ModelConfig) endpoint() (*url.URL, error) {
	if strings.TrimSpace(model.Provider) == "" || strings.TrimSpace(model.Model) == "" ||
		(model.API != piworker.APIAnthropic && model.API != piworker.APIOpenAI) {
		return nil, errors.New("app: provider, model and a supported API protocol are required")
	}
	base, err := url.Parse(model.BaseURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("app: invalid model base URL")
	}
	if base.Scheme != "https" && !(base.Scheme == "http" && net.ParseIP(base.Hostname()).IsLoopback()) {
		return nil, errors.New("app: model base URL must use HTTPS or loopback HTTP")
	}
	return base, nil
}

type chatOutcome struct {
	result *piworker.TurnResult
	err    error
	code   string
}

func (s *ChatService) execute(ctx context.Context, task *store.Task, session *store.Session, model ModelConfig,
	base *url.URL, text string, emit func(chatEvent)) chatOutcome {
	files, err := s.revisionFiles(ctx, task.RevisionID)
	if err != nil {
		return chatOutcome{err: err, code: "revision_read_failed"}
	}
	token := rand.Text()
	proxyURL, err := s.proxy.RegisterRun(modelproxy.RunGuard{RunToken: token, TaskID: task.TaskID,
		SessionID: session.SessionID, Provider: model.Provider, UpstreamBase: base.Scheme + "://" + base.Host,
		MaxSteps: maxChatSteps, MaxDuration: 2 * time.Minute})
	if err != nil {
		return chatOutcome{err: err, code: "proxy_register_failed"}
	}
	defer s.proxy.RevokeRun(token)

	var toolMu sync.Mutex
	calls := make(map[string]toolCallMeta)
	failures := make(map[string]string)
	baseTools := s.workspaceTools(task.ProjectID, files)
	tools := func(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
		out, err := baseTools(ctx, tool, raw)
		if err != nil {
			toolMu.Lock()
			failures[toolFailureKey(tool, raw)] = err.Error()
			toolMu.Unlock()
		}
		return out, err
	}
	sink := func(ev piworker.RunnerEvent) {
		switch ev.Type {
		case piworker.EventTextDelta:
			emit(chatEvent{"text_delta", ev.Delta})
		case piworker.EventToolCall:
			if ev.ToolCall == nil {
				return
			}
			meta := summarizeToolCall(ev.ToolCall)
			toolMu.Lock()
			calls[ev.ToolCall.CallID] = meta
			toolMu.Unlock()
			emit(chatEvent{"tool_call", meta.encodeCall()})
		case piworker.EventToolResult:
			toolMu.Lock()
			meta := calls[ev.CallID]
			delete(calls, ev.CallID)
			var reason string
			if !ev.OK {
				key := toolFailureKey(meta.Tool, meta.rawArgs)
				reason = failures[key]
				delete(failures, key)
			}
			toolMu.Unlock()
			emit(chatEvent{"tool_result", encodeToolResult(ev, meta.Tool, reason)})
		}
	}

	worker, err := piworker.Spawn(ctx, piworker.SpawnConfig{
		NodePath: s.runtime.NodePath, RunnerPath: s.runtime.RunnerPath,
		SessionDir: filepath.Dir(session.PISessionPath), PISessionFile: session.PISessionPath,
		ProjectID: session.ProjectID, SessionID: session.SessionID, Role: session.Role,
		Model: model.Model, API: model.API, ProxyURL: proxyURL + strings.TrimRight(base.EscapedPath(), "/"), RunToken: token,
		SystemPrompt: "Help the user understand the project. Only read files using the provided read-only tools.",
		AllowedTools: []string{"read_file", "list_dir"},
	}, s.db, tools, sink)
	if err != nil {
		return chatOutcome{err: err, code: "runner_start_failed"}
	}
	result, promptErr := worker.Prompt(ctx, text, maxChatSteps+1)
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

func (s *ChatService) revisionFiles(ctx context.Context, revisionID string) (map[string]string, error) {
	manifest, err := readManifest(ctx, s.db, revisionID)
	if err != nil {
		return nil, err
	}
	files := make(map[string]string, len(manifest))
	for _, file := range manifest {
		files[file.Path] = file.SHA256
	}
	return files, nil
}

func (s *ChatService) workspaceTools(projectID string, files map[string]string) piworker.ToolHandler {
	return func(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
		var args struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		}
		if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil {
			return "", errors.New("app: expected path and optional start_line and end_line")
		}
		project, err := s.db.GetProject(ctx, projectID)
		if err != nil {
			return "", workspaceToolError(err)
		}
		scope, err := workspace.ScopeOf(project)
		if err != nil {
			return "", workspaceToolError(err)
		}
		switch tool {
		case "read_file":
			content, truncated, err := workspace.ReadAllowedSlice(scope.WithRevisionFiles(files), args.Path, args.StartLine, args.EndLine)
			if err != nil {
				return "", workspaceToolError(err)
			}
			if truncated {
				content += "[truncated]"
			}
			return content, nil
		case "list_dir":
			entries, err := workspace.ListAllowedDir(scope, args.Path)
			if err != nil {
				return "", workspaceToolError(err)
			}
			data, err := jsonv2.Marshal(entries)
			if err != nil {
				return "", workspaceToolError(err)
			}
			return string(data), nil
		default:
			return "", errors.New("app: tool is not available")
		}
	}
}

// 工具错误会发给模型，只返回不含本机路径或原始系统错误的原因。
func workspaceToolError(err error) error {
	for _, reason := range []error{
		workspace.ErrRootChanged, workspace.ErrRevisionMismatch, workspace.ErrPathDenied,
		workspace.ErrBinaryFile, workspace.ErrTooLarge, fs.ErrNotExist, fs.ErrPermission,
		context.Canceled, context.DeadlineExceeded,
	} {
		if errors.Is(err, reason) {
			return reason
		}
	}
	return errors.New("app: workspace is unavailable")
}

type chatEvent struct{ kind, text string }

type toolCallMeta struct {
	CallID    string `json:"call_id"`
	Tool      string `json:"tool"`
	Path      string `json:"path,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	rawArgs   json.RawMessage
}

func summarizeToolCall(call *piworker.ToolCall) toolCallMeta {
	meta := toolCallMeta{CallID: call.CallID, Tool: call.Tool, rawArgs: call.Args}
	var args struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if json.Unmarshal(call.Args, &args) == nil {
		meta.Path = args.Path
		meta.StartLine = args.StartLine
		meta.EndLine = args.EndLine
	}
	return meta
}

func (m toolCallMeta) encodeCall() string {
	raw, err := json.Marshal(m)
	if err != nil {
		return m.Tool
	}
	return string(raw)
}

func encodeToolResult(ev piworker.RunnerEvent, tool, reason string) string {
	raw, err := json.Marshal(struct {
		CallID    string `json:"call_id"`
		Tool      string `json:"tool,omitempty"`
		OK        bool   `json:"ok"`
		Bytes     int    `json:"bytes"`
		Truncated bool   `json:"truncated,omitempty"`
		Reason    string `json:"reason,omitempty"`
	}{
		CallID:    ev.CallID,
		Tool:      tool,
		OK:        ev.OK,
		Bytes:     ev.Bytes,
		Truncated: ev.Truncated,
		Reason:    reason,
	})
	if err != nil {
		return tool
	}
	return string(raw)
}

func toolFailureKey(tool string, raw json.RawMessage) string {
	return tool + "\x00" + string(raw)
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
			pending = append(pending, ev)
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
	var writeErr error
	for {
		select {
		case <-ready:
			if writeErr == nil {
				writeErr = drain()
				if writeErr != nil {
					cancel()
				}
			}
		case out := <-finished:
			if writeErr == nil {
				writeErr = drain()
			}
			s.mu.Lock()
			delete(s.active, session.SessionID)
			s.mu.Unlock()
			s.finish(task, seq, out, writeErr)
			return
		}
	}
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

func (s *ChatService) finish(task *store.Task, seq int64, out chatOutcome, writeErr error) {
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
	ended := time.Now().UnixMilli()
	task.State, task.EndedAt = state, &ended
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := s.db.UpdateTask(ctx, tx, task); err != nil {
			return err
		}
		return s.appendEvents(ctx, tx, task.TaskID, seq, []chatEvent{event})
	}); err != nil {
		log.Printf("app: record chat task %s completion: %v", task.TaskID, err)
	}
}
