// 对话服务的入口：服务对象本身、接受与取消提问、启动时收尾上次遗留的提问、退出时回收。
// 一轮提问怎么跑见 chat_run.go；模型能对项目做什么见 chat_tools.go；界面看到什么见 chat_events.go；
// 会话与历史见 chat_sessions.go。

package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"yuanjian/internal/coding"
	"yuanjian/internal/gitws"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/piworker"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

// kindCodingChat 与 kindAuditChat 是 SendPrompt 创建的两种任务类型；启动时的恢复只认它们。
const (
	kindCodingChat = "coding_review"
	kindAuditChat  = "audit_business"
)

type ChatRuntime struct {
	NodePath, RunnerPath, DataDir string
	StaticGraphTools              bool
	EditManager                   *gitws.Manager
	ContainerRunner               *sandbox.Runner
	ReviewChecksImage             string
	ReviewChecksCommand           []string
	ReviewModel                   *ModelConfig
	ReviewModelFunc               coding.ReviewRunnerFunc
	BeforeFirstRework             func(worktree string) error
	CodingFlags                   coding.FeatureFlags
	CoverageSignals               *coding.SignalStore
}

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
	if session.Archived {
		return "", errors.New("app: session is archived")
	}
	task := &store.Task{ProjectID: session.ProjectID, SessionID: &session.SessionID,
		Kind: kindCodingChat, State: "running"}
	if session.Mode == "audit" {
		task.Kind = kindAuditChat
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
	runCtx, cancel := context.WithTimeout(context.Background(), chatRunTimeout)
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

// interruptedFinish 是进程被强行结束后，遗留提问收尾时写入的结束原因。
const interruptedFinish = "interrupted"

// RecoverInterrupted 收尾上次运行遗留的提问，返回收尾的任务数。进程被强行结束（断电、崩溃、被任务管理器
// 结束）时，在途任务来不及写终态，会永远停在 running：界面把它当成还在回答，却又没有进程能停下来。
// 不重发提问；已生成的候选改动保留给人工审批。桌面壳在接受新提问之前调用一次。
// 只处理对话任务；以后别的任务类型（扫描、审计流水线）各有自己的断点语义，由它们自己负责。
//
//wails:ignore
func (s *ChatService) RecoverInterrupted(ctx context.Context) (int, error) {
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT t.task_id, t.project_id, t.kind, t.state, COALESCE(MAX(e.seq), 0)
		FROM tasks t LEFT JOIN task_events e ON e.task_id = t.task_id
		WHERE (t.state = 'running' AND (t.kind = ? OR (t.kind = ? AND t.session_id IS NOT NULL))) OR
			(t.kind = ? AND t.state IN ('cancelled', 'failed', 'completed', 'partial')
			AND EXISTS (SELECT 1 FROM worktree_leases l WHERE l.task_id = t.task_id))
		GROUP BY t.task_id`, kindCodingChat, kindAuditChat, kindCodingChat)
	if err != nil {
		return 0, fmt.Errorf("app: find interrupted chat tasks: %w", err)
	}
	type interruptedTask struct {
		id, projectID, kind, state string
		seq                        int64
	}
	var tasks []interruptedTask
	for rows.Next() {
		var task interruptedTask
		if err := rows.Scan(&task.id, &task.projectID, &task.kind, &task.state, &task.seq); err != nil {
			return 0, errors.Join(err, rows.Close())
		}
		tasks = append(tasks, task)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for i, task := range tasks {
		var pending bool
		if s.runtime.EditManager != nil && task.kind == kindCodingChat {
			pending, err = s.runtime.EditManager.FinishTaskWorktree(ctx, task.projectID, task.id)
			if err != nil {
				return i, fmt.Errorf("app: recover worktree for task %s: %w", task.id, err)
			}
		}
		if !pending && task.state != "running" {
			continue
		}
		now := time.Now().UnixMilli()
		state, event, ended := "cancelled", chatEvent{"finished", interruptedFinish}, &now
		if pending {
			state, event, ended = "waiting_approval", chatEvent{"approval_needed", task.id}, nil
		}
		if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state = ?, ended_at = ?, updated_at = ? WHERE task_id = ?`,
				state, ended, now, task.id); err != nil {
				return err
			}
			return s.appendEvents(ctx, tx, task.id, task.seq+1, []chatEvent{event})
		}); err != nil {
			return i, fmt.Errorf("app: recover interrupted chat task %s: %w", task.id, err)
		}
	}
	return len(tasks), nil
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
