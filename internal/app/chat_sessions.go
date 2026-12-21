// 会话与历史：打开或复用某个模式的主会话、新建/列出/重命名/删除或归档多会话、保存草稿、读回已经落库的问答。
// 这些都只读写数据库，不启动 pi-runner，也不触发任何模型调用。

package app

import (
	"context"
	"database/sql"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
)

const (
	latestRevisionSQL = `SELECT revision_id FROM revisions WHERE project_id = ?
	ORDER BY created_at DESC, revision_id DESC LIMIT 1`
	maxCustomTitleRunes = 80
	maxAutoTitleRunes   = 36
)

var (
	// ErrSessionBusy 表示该会话仍有进行中或待审批/暂存的任务，禁止删除。
	ErrSessionBusy = errors.New("app: session has active or pending tasks")
)

// SessionSummary 是前端侧栏与顶部切换栏展示的会话摘要。
type SessionSummary struct {
	SessionID   string `json:"session_id"`
	ProjectID   string `json:"project_id"`
	Mode        string `json:"mode"`
	Title       string `json:"title"`
	CustomTitle bool   `json:"custom_title"`
	DraftText   string `json:"draft_text"`
	TurnCount   int    `json:"turn_count"`
	Running     bool   `json:"running"`
	UpdatedAt   int64  `json:"updated_at"`
}

func validateSessionMode(mode string) error {
	if mode != "coding" && mode != "audit" {
		return fmt.Errorf("app: unknown session mode %q", mode)
	}
	return nil
}

// OpenModeSession 打开该项目该模式最近活跃的未归档主会话；不存在则自动创建第一条。
func (s *ChatService) OpenModeSession(ctx context.Context, projectID, mode string) (*store.Session, error) {
	if err := validateSessionMode(mode); err != nil {
		return nil, err
	}
	session := &store.Session{ProjectID: projectID, Mode: mode, Role: "main"}
	err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, latestRevisionSQL, projectID).Scan(&session.RevisionID); err != nil {
			return fmt.Errorf("app: find project revision: %w", err)
		}
		err := tx.QueryRowContext(ctx, `SELECT session_id FROM sessions
			WHERE project_id = ? AND mode = ? AND role = 'main' AND archived = 0
			ORDER BY updated_at DESC, session_id DESC LIMIT 1`, projectID, mode).Scan(&session.SessionID)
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

// CreateModeSession 在同一项目同一模式下新建一条拥有独立 pi-session.jsonl 上下文的主会话。
func (s *ChatService) CreateModeSession(ctx context.Context, projectID, mode string) (*store.Session, error) {
	if err := validateSessionMode(mode); err != nil {
		return nil, err
	}
	session := &store.Session{
		SessionID: ulid.Make().String(),
		ProjectID: projectID,
		Mode:      mode,
		Role:      "main",
	}
	session.PISessionPath = filepath.Join(s.runtime.DataDir, "sessions", session.SessionID, "pi-session.jsonl")
	err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, latestRevisionSQL, projectID).Scan(&session.RevisionID); err != nil {
			return fmt.Errorf("app: find project revision: %w", err)
		}
		return s.db.CreateSession(ctx, tx, session)
	})
	if err != nil {
		return nil, err
	}
	return s.db.GetSession(ctx, session.SessionID)
}

// ListModeSessions 返回该项目该模式下全部未归档主会话，按最近活跃倒序。
func (s *ChatService) ListModeSessions(ctx context.Context, projectID, mode string) ([]SessionSummary, error) {
	if err := validateSessionMode(mode); err != nil {
		return nil, err
	}
	rows, err := s.db.ReadDB().QueryContext(ctx, `
		SELECT s.session_id, s.project_id, s.mode, s.title, s.draft_text, s.updated_at,
			COUNT(t.task_id) AS turn_count,
			COALESCE(SUM(CASE WHEN t.state = 'running' THEN 1 ELSE 0 END), 0) AS running_count,
			(SELECT e.payload_json FROM tasks t2
			 JOIN task_events e ON e.task_id = t2.task_id AND e.kind = 'prompt'
			 WHERE t2.session_id = s.session_id
			 ORDER BY t2.created_at ASC, t2.task_id ASC, e.seq ASC LIMIT 1) AS first_prompt
		FROM sessions s
		LEFT JOIN tasks t ON t.session_id = s.session_id
		WHERE s.project_id = ? AND s.mode = ? AND s.role = 'main' AND s.archived = 0
		GROUP BY s.session_id
		ORDER BY s.updated_at DESC, s.session_id DESC`, projectID, mode)
	if err != nil {
		return nil, fmt.Errorf("app: list mode sessions: %w", err)
	}
	defer rows.Close()

	s.mu.Lock()
	activeSnapshot := make(map[string]bool, len(s.active))
	for id := range s.active {
		activeSnapshot[id] = true
	}
	s.mu.Unlock()

	out := []SessionSummary{}
	for rows.Next() {
		var (
			item        SessionSummary
			customTitle sql.NullString
			firstPrompt sql.NullString
			runningCnt  int
		)
		if err := rows.Scan(&item.SessionID, &item.ProjectID, &item.Mode, &customTitle,
			&item.DraftText, &item.UpdatedAt, &item.TurnCount, &runningCnt, &firstPrompt); err != nil {
			return nil, fmt.Errorf("app: scan session summary: %w", err)
		}
		if customTitle.Valid && strings.TrimSpace(customTitle.String) != "" {
			item.Title = strings.TrimSpace(customTitle.String)
			item.CustomTitle = true
		} else if firstPrompt.Valid {
			item.Title = deriveSessionTitle(firstPrompt.String)
		}
		item.Running = runningCnt > 0 || activeSnapshot[item.SessionID]
		out = append(out, item)
	}
	return out, rows.Err()
}

// RenameSession 设置自定义会话标题；传入空串时清空回退为首条提问自动标题。
func (s *ChatService) RenameSession(ctx context.Context, sessionID, title string) error {
	cleaned := cleanSessionTitle(title, maxCustomTitleRunes)
	var val any
	if cleaned != "" {
		val = cleaned
	}
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, updated_at = ? WHERE session_id = ? AND archived = 0`,
			val, time.Now().UnixMilli(), sessionID)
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

// DeleteSession 移除未归档会话：存在在途/待审批/暂存任务时拒绝；
// 无任何历史引用时物理删除并清理会话目录；有历史任务/账本引用时置 archived=1 隐藏，绝不销毁 model_calls 账本。
// 返回 archived=true 表示已归档保留账本，false 表示已物理删除。
func (s *ChatService) DeleteSession(ctx context.Context, sessionID string) (archived bool, err error) {
	s.mu.Lock()
	busy := s.active[sessionID] != nil
	s.mu.Unlock()
	if busy {
		return false, ErrSessionBusy
	}
	var piPath string
	err = s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var alreadyArchived bool
		if err := tx.QueryRowContext(ctx, `SELECT pi_session_path, archived FROM sessions WHERE session_id = ?`, sessionID).
			Scan(&piPath, &alreadyArchived); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: session %s", store.ErrNotFound, sessionID)
			}
			return err
		}
		if alreadyArchived {
			archived = true
			return nil
		}
		var activeTasks int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks
			WHERE session_id = ? AND state IN ('running', 'waiting_approval', 'shelved')`, sessionID).Scan(&activeTasks); err != nil {
			return err
		}
		if activeTasks > 0 {
			return ErrSessionBusy
		}
		var refs int
		if err := tx.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM tasks WHERE session_id = ?) +
			(SELECT COUNT(*) FROM model_calls WHERE session_id = ?) +
			(SELECT COUNT(*) FROM finding_reviews WHERE session_id = ?) +
			(SELECT COUNT(*) FROM work_items WHERE session_id = ?)`,
			sessionID, sessionID, sessionID, sessionID).Scan(&refs); err != nil {
			return err
		}
		if refs > 0 {
			archived = true
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET archived = 1, updated_at = ? WHERE session_id = ?`,
				time.Now().UnixMilli(), sessionID)
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE session_id = ?`, sessionID)
		return err
	})
	if err != nil {
		return false, err
	}
	if !archived && piPath != "" {
		// 仅清理当前 dataDir/sessions/<sessionID> 下的独立会话目录，防止异常路径误删。
		sessionsRoot := filepath.Clean(filepath.Join(s.runtime.DataDir, "sessions"))
		targetDir := filepath.Clean(filepath.Dir(piPath))
		if rel, relErr := filepath.Rel(sessionsRoot, targetDir); relErr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			_ = os.RemoveAll(targetDir)
		}
	}
	return archived, nil
}

func deriveSessionTitle(payloadJSON string) string {
	var text string
	if err := jsonv2.Unmarshal([]byte(payloadJSON), &text); err != nil {
		text = payloadJSON
	}
	cleaned := cleanSessionTitle(text, maxAutoTitleRunes)
	if utf8.RuneCountInString(strings.Join(strings.Fields(stripControls(text)), " ")) > maxAutoTitleRunes && cleaned != "" {
		return cleaned + "…"
	}
	return cleaned
}

func stripControls(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

func cleanSessionTitle(raw string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(stripControls(raw)), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return collapsed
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
