package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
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

const maxChatSteps = 8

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
}

func (s *ChatService) execute(ctx context.Context, task *store.Task, session *store.Session, model ModelConfig,
	base *url.URL, text string, sink piworker.EventSink) (out chatOutcome) {
	files, err := s.revisionFiles(ctx, task.RevisionID)
	if err != nil {
		return chatOutcome{err: err}
	}
	token := rand.Text()
	proxyURL, err := s.proxy.RegisterRun(modelproxy.RunGuard{RunToken: token, TaskID: task.TaskID,
		SessionID: session.SessionID, Provider: model.Provider, UpstreamBase: base.Scheme + "://" + base.Host,
		MaxSteps: maxChatSteps, MaxDuration: 2 * time.Minute})
	if err != nil {
		return chatOutcome{err: err}
	}
	defer s.proxy.RevokeRun(token)
	worker, err := piworker.Spawn(ctx, piworker.SpawnConfig{
		NodePath: s.runtime.NodePath, RunnerPath: s.runtime.RunnerPath,
		SessionDir: filepath.Dir(session.PISessionPath), PISessionFile: session.PISessionPath,
		ProjectID: session.ProjectID, SessionID: session.SessionID, Role: session.Role,
		Model: model.Model, API: model.API, ProxyURL: proxyURL + strings.TrimRight(base.EscapedPath(), "/"), RunToken: token,
		SystemPrompt: "Help the user understand the project. Only read files using the provided read-only tools.",
		AllowedTools: []string{"read_file", "list_dir"},
	}, s.db, s.workspaceTools(task.ProjectID, files), sink)
	if err != nil {
		return chatOutcome{err: err}
	}
	out.result, out.err = worker.Prompt(ctx, text, maxChatSteps+1)
	out.err = errors.Join(out.err, worker.Close(), worker.ExitError())
	return out
}

func (s *ChatService) revisionFiles(ctx context.Context, revisionID string) (map[string]string, error) {
	revision, err := s.db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	raw, _, err := s.db.ReadArtifact(ctx, revision.ManifestArtID)
	if err != nil {
		return nil, err
	}
	var manifest []workspace.FileManifest
	if err := jsonv2.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("app: decode revision manifest: %w", err)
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
			return "", err
		}
		scope, err := workspace.ScopeOf(project)
		if err != nil {
			return "", errors.New("app: workspace is unavailable")
		}
		switch tool {
		case "read_file":
			content, truncated, err := workspace.ReadAllowedSlice(scope.WithRevisionFiles(files), args.Path, args.StartLine, args.EndLine)
			if err != nil {
				return "", fmt.Errorf("read_file: %w", err)
			}
			if truncated {
				content += "[truncated]"
			}
			return content, nil
		case "list_dir":
			entries, err := workspace.ListAllowedDir(scope, args.Path)
			if err != nil {
				return "", fmt.Errorf("list_dir: %w", err)
			}
			data, err := jsonv2.Marshal(entries)
			return string(data), err
		default:
			return "", errors.New("app: tool is not available")
		}
	}
}

type chatEvent struct{ kind, text string }

func (s *ChatService) run(ctx context.Context, cancel context.CancelFunc, task *store.Task,
	session *store.Session, model ModelConfig, base *url.URL, text string) {
	var mu sync.Mutex
	var pending []chatEvent
	ready := make(chan struct{}, 1)
	finished := make(chan chatOutcome, 1)
	go func() {
		finished <- s.execute(ctx, task, session, model, base, text, func(ev piworker.RunnerEvent) {
			if ev.Type != piworker.EventTextDelta {
				return
			}
			mu.Lock()
			pending = append(pending, chatEvent{"text_delta", ev.Delta})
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
	state, event := "failed", chatEvent{"error", "prompt_failed"}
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
