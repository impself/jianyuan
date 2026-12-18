// 会话与历史：打开或复用某个模式的主会话、保存草稿、读回已经落库的问答。
// 这些都只读写数据库，不启动 pi-runner，也不触发任何模型调用。

package app

import (
	"context"
	"database/sql"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
)

const latestRevisionSQL = `SELECT revision_id FROM revisions WHERE project_id = ?
	ORDER BY created_at DESC, revision_id DESC LIMIT 1`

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
