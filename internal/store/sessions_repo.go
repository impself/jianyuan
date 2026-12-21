// sessions 表的仓储：一个 Pi 会话（编码或审计的主会话 / 后台会话）。

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Session 是 sessions 表的一行：一个 Pi 会话（编码或审计的主会话/后台会话）。
type Session struct {
	SessionID       string
	ProjectID       string
	RevisionID      string
	Mode            string // coding | audit
	Role            string // main | reviewer | hunter | verifier | patch_prover | cleanup
	PISessionPath   string
	ParentSessionID *string
	DraftText       string
	Title           *string
	Archived        bool
	UpdatedAt       int64 // UTC 毫秒
}

const sessionColumns = `session_id, project_id, revision_id, mode, role, pi_session_path, parent_session_id,
	draft_text, title, archived, updated_at`

// validate 检查会话的必填项。
func (s *Session) validate() error {
	if s.ProjectID == "" || s.RevisionID == "" || s.Mode == "" || s.Role == "" || s.PISessionPath == "" {
		return errors.New("store: session ProjectID, RevisionID, Mode, Role and PISessionPath are required")
	}
	return nil
}

// CreateSession 插入一个会话。SessionID 为空时自动生成 ULID。
func (d *DB) CreateSession(ctx context.Context, tx *sql.Tx, s *Session) error {
	if s == nil {
		return errors.New("store: session is nil")
	}
	if err := s.validate(); err != nil {
		return err
	}
	if s.SessionID == "" {
		s.SessionID = newID()
	}
	s.UpdatedAt = nowMillis()
	_, err := tx.ExecContext(ctx, `INSERT INTO sessions (`+sessionColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.SessionID, s.ProjectID, s.RevisionID, s.Mode, s.Role, s.PISessionPath,
		nullable(s.ParentSessionID), s.DraftText, nullable(s.Title), s.Archived, s.UpdatedAt)
	return err
}

// GetSession 按主键读取会话；不存在时返回 ErrNotFound。
func (d *DB) GetSession(ctx context.Context, sessionID string) (*Session, error) {
	s := &Session{}
	err := d.ReadDB().QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE session_id = ?`, sessionID).
		Scan(&s.SessionID, &s.ProjectID, &s.RevisionID, &s.Mode, &s.Role, &s.PISessionPath,
			&s.ParentSessionID, &s.DraftText, &s.Title, &s.Archived, &s.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: session %s", ErrNotFound, sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan session: %w", err)
	}
	return s, nil
}

// UpdateSession 整行覆盖会话的内容（SessionID 不变），并把 UpdatedAt 刷到当前时间。
// 不存在时返回 ErrNotFound。
func (d *DB) UpdateSession(ctx context.Context, tx *sql.Tx, s *Session) error {
	if s == nil || s.SessionID == "" {
		return errors.New("store: session SessionID is required")
	}
	if err := s.validate(); err != nil {
		return err
	}
	s.UpdatedAt = nowMillis()
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET project_id = ?, revision_id = ?, mode = ?, role = ?,
		pi_session_path = ?, parent_session_id = ?, draft_text = ?, title = ?, archived = ?, updated_at = ?
		WHERE session_id = ?`,
		s.ProjectID, s.RevisionID, s.Mode, s.Role, s.PISessionPath,
		nullable(s.ParentSessionID), s.DraftText, nullable(s.Title), s.Archived, s.UpdatedAt, s.SessionID)
	return errIfNoRows(res, err, "session", s.SessionID)
}

// DeleteSession 删除会话。若仍有 tasks 等引用它，会被外键约束拒绝并返回错误。
func (d *DB) DeleteSession(ctx context.Context, tx *sql.Tx, sessionID string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE session_id = ?`, sessionID)
	return errIfNoRows(res, err, "session", sessionID)
}
