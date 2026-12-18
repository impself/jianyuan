// tasks 与 task_events 表的仓储。任务事件只追加、不修改，seq 由调用方分配。

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Task 是 tasks 表的一行：ScanFlow 的统一任务。
type Task struct {
	TaskID       string
	ProjectID    string
	RevisionID   string
	BaseRevID    *string
	ParentTaskID *string
	SessionID    *string
	Kind         string
	State        string
	CurrentStage string
	Priority     int64 // 0 表示取默认值 100
	RetryCount   int64
	LimitsJSON   json.RawMessage
	ConfigJSON   json.RawMessage
	DraftArtID   *string
	SummaryArtID *string
	PauseReason  *string
	CreatedAt    int64 // UTC 毫秒
	UpdatedAt    int64 // UTC 毫秒
	EndedAt      *int64
}

const taskColumns = `task_id, project_id, revision_id, base_rev_id, parent_task_id, session_id, kind, state,
	current_stage, priority, retry_count, limits_json, config_json, draft_art_id, summary_art_id, pause_reason,
	created_at, updated_at, ended_at`

// applyDefaults 补上空值字段的默认值（与表定义一致），并检查必填项。
func (t *Task) applyDefaults() error {
	if t.ProjectID == "" || t.RevisionID == "" || t.Kind == "" {
		return errors.New("store: task ProjectID, RevisionID and Kind are required")
	}
	if t.State == "" {
		t.State = "queued"
	}
	if t.CurrentStage == "" {
		t.CurrentStage = "init"
	}
	if t.Priority == 0 {
		t.Priority = 100
	}
	if len(t.LimitsJSON) == 0 {
		t.LimitsJSON = json.RawMessage("{}")
	}
	if len(t.ConfigJSON) == 0 {
		t.ConfigJSON = json.RawMessage("{}")
	}
	if !json.Valid(t.LimitsJSON) || !json.Valid(t.ConfigJSON) {
		return errors.New("store: task limits_json and config_json must be valid JSON")
	}
	return nil
}

// CreateTask 插入一个任务。TaskID 为空时自动生成 ULID；State 为空时取 queued。
func (d *DB) CreateTask(ctx context.Context, tx *sql.Tx, t *Task) error {
	if t == nil {
		return errors.New("store: task is nil")
	}
	if err := t.applyDefaults(); err != nil {
		return err
	}
	if t.TaskID == "" {
		t.TaskID = newID()
	}
	if t.CreatedAt == 0 {
		t.CreatedAt = nowMillis()
	}
	t.UpdatedAt = nowMillis()
	_, err := tx.ExecContext(ctx, `INSERT INTO tasks (`+taskColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.TaskID, t.ProjectID, t.RevisionID, nullable(t.BaseRevID), nullable(t.ParentTaskID), nullable(t.SessionID),
		t.Kind, t.State, t.CurrentStage, t.Priority, t.RetryCount, string(t.LimitsJSON), string(t.ConfigJSON),
		nullable(t.DraftArtID), nullable(t.SummaryArtID), nullable(t.PauseReason),
		t.CreatedAt, t.UpdatedAt, nullableInt(t.EndedAt))
	return err
}

// GetTask 按主键读取任务；不存在时返回 ErrNotFound。
func (d *DB) GetTask(ctx context.Context, taskID string) (*Task, error) {
	t := &Task{}
	var limits, config string
	err := d.ReadDB().QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID).
		Scan(&t.TaskID, &t.ProjectID, &t.RevisionID, &t.BaseRevID, &t.ParentTaskID, &t.SessionID,
			&t.Kind, &t.State, &t.CurrentStage, &t.Priority, &t.RetryCount, &limits, &config,
			&t.DraftArtID, &t.SummaryArtID, &t.PauseReason, &t.CreatedAt, &t.UpdatedAt, &t.EndedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan task: %w", err)
	}
	t.LimitsJSON, t.ConfigJSON = json.RawMessage(limits), json.RawMessage(config)
	return t, nil
}

// UpdateTask 整行覆盖任务的内容（TaskID 与 CreatedAt 不变），并把 UpdatedAt 刷到当前时间。
// 不存在时返回 ErrNotFound。
func (d *DB) UpdateTask(ctx context.Context, tx *sql.Tx, t *Task) error {
	if t == nil || t.TaskID == "" {
		return errors.New("store: task TaskID is required")
	}
	if err := t.applyDefaults(); err != nil {
		return err
	}
	t.UpdatedAt = nowMillis()
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET project_id = ?, revision_id = ?, base_rev_id = ?,
		parent_task_id = ?, session_id = ?, kind = ?, state = ?, current_stage = ?, priority = ?, retry_count = ?,
		limits_json = ?, config_json = ?, draft_art_id = ?, summary_art_id = ?, pause_reason = ?,
		updated_at = ?, ended_at = ?
		WHERE task_id = ?`,
		t.ProjectID, t.RevisionID, nullable(t.BaseRevID), nullable(t.ParentTaskID), nullable(t.SessionID),
		t.Kind, t.State, t.CurrentStage, t.Priority, t.RetryCount, string(t.LimitsJSON), string(t.ConfigJSON),
		nullable(t.DraftArtID), nullable(t.SummaryArtID), nullable(t.PauseReason),
		t.UpdatedAt, nullableInt(t.EndedAt), t.TaskID)
	return errIfNoRows(res, err, "task", t.TaskID)
}

// DeleteTask 删除任务（级联删除其 task_events、work_items、worktree_leases）。
// 若仍有 finding_occurrences 等引用它，会被外键约束拒绝并返回错误。
func (d *DB) DeleteTask(ctx context.Context, tx *sql.Tx, taskID string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE task_id = ?`, taskID)
	return errIfNoRows(res, err, "task", taskID)
}

// TaskEvent 是 task_events 表的一行：任务事件流中的一条。事件只追加、不修改。
type TaskEvent struct {
	TaskID      string
	Seq         int64 // 同一任务内单调递增，由调用方分配
	Kind        string
	PayloadJSON json.RawMessage
	CreatedAt   int64 // UTC 毫秒
}

const taskEventColumns = `task_id, seq, kind, payload_json, created_at`

// AppendTaskEvent 追加一条任务事件。seq 从 1 开始，同一任务内重复会被主键约束拒绝。
func (d *DB) AppendTaskEvent(ctx context.Context, tx *sql.Tx, e *TaskEvent) error {
	if e == nil || e.TaskID == "" || e.Kind == "" || len(e.PayloadJSON) == 0 || e.Seq < 1 {
		return errors.New("store: task event TaskID, Kind and PayloadJSON are required, and Seq must be >= 1")
	}
	if !json.Valid(e.PayloadJSON) {
		return errors.New("store: task event PayloadJSON is not valid JSON")
	}
	if e.CreatedAt == 0 {
		e.CreatedAt = nowMillis()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO task_events (`+taskEventColumns+`)
		VALUES (?, ?, ?, ?, ?)`,
		e.TaskID, e.Seq, e.Kind, string(e.PayloadJSON), e.CreatedAt)
	return err
}

// ListTaskEvents 返回一个任务中 seq 大于 afterSeq 的全部事件，按 seq 升序。
// afterSeq 传 0 即全部事件；断线重放时传上次收到的 seq。
func (d *DB) ListTaskEvents(ctx context.Context, taskID string, afterSeq int64) ([]*TaskEvent, error) {
	rows, err := d.ReadDB().QueryContext(ctx, `SELECT `+taskEventColumns+`
		FROM task_events WHERE task_id = ? AND seq > ? ORDER BY seq ASC`, taskID, afterSeq)
	if err != nil {
		return nil, fmt.Errorf("store: list task events: %w", err)
	}
	defer rows.Close()
	var out []*TaskEvent
	for rows.Next() {
		e := &TaskEvent{}
		var payload string
		if err := rows.Scan(&e.TaskID, &e.Seq, &e.Kind, &payload, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: scan task event: %w", err)
		}
		e.PayloadJSON = json.RawMessage(payload)
		out = append(out, e)
	}
	return out, rows.Err()
}
