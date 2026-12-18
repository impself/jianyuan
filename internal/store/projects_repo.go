package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotFound：按主键查不到记录。
var ErrNotFound = errors.New("store: record not found")

// 本文件的写方法都要求传入 tx，而 tx 只能从 WriteTx 的回调里拿到。
// 这样每处写入都醒目地落在单写通道内，也不可能在一个事务里不小心又开一个事务。

// nowMillis 返回规格 04 约定的时间格式：UTC 毫秒。
func nowMillis() int64 {
	return time.Now().UTC().UnixMilli()
}

// nullable 把可空字段转成绑定参数：nil 指针对应 SQL NULL。
func nullable(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// nullableInt 是 int64 版本的 nullable。
func nullableInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// jsonText 把值编码成 TEXT 列里的 JSON。一律以字符串绑定，存成 TEXT 而不是 BLOB。
func jsonText(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("store: encode json: %w", err)
	}
	return string(raw), nil
}

// decodeStringArray 解码 TEXT 列里的 JSON 字符串数组。
func decodeStringArray(column, text string) ([]string, error) {
	var out []string
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, fmt.Errorf("store: decode %s: %w", column, err)
	}
	return out, nil
}

// errIfNoRows 把“UPDATE/DELETE 没有命中任何行”翻译成 ErrNotFound。
func errIfNoRows(res sql.Result, err error, entity, id string) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %s %s", ErrNotFound, entity, id)
	}
	return nil
}

// ---------- Project ----------

// Project 是 projects 表的一行：一个被打开的工作区及其范围配置。
type Project struct {
	ProjectID          string
	RootPath           string
	Name               string
	IsGitRepo          bool
	AllowedPaths       []string // JSON 数组列：允许访问的范围
	DeniedPaths        []string // JSON 数组列：安全禁读目录
	ContextIgnorePaths []string // JSON 数组列：用户检索降噪偏好
	GatePreset         string   // personal | team | strict
	SettingsJSON       json.RawMessage
	CreatedAt          int64 // UTC 毫秒
	UpdatedAt          int64 // UTC 毫秒
}

const projectColumns = `project_id, root_path, name, is_git_repo, allowed_paths, denied_paths,
	context_ignore_paths, gate_preset, settings_json, created_at, updated_at`

// applyDefaults 补上空值字段的默认值（与表定义一致），并检查必填项。
func (p *Project) applyDefaults() error {
	if strings.TrimSpace(p.RootPath) == "" {
		return errors.New("store: project root_path is required")
	}
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("store: project name is required")
	}
	if p.AllowedPaths == nil {
		p.AllowedPaths = []string{"."}
	}
	if p.DeniedPaths == nil {
		p.DeniedPaths = []string{".env", ".git", "secrets"}
	}
	if p.ContextIgnorePaths == nil {
		p.ContextIgnorePaths = []string{}
	}
	if p.GatePreset == "" {
		p.GatePreset = "personal"
	}
	if len(p.SettingsJSON) == 0 {
		p.SettingsJSON = json.RawMessage("{}")
	}
	if !json.Valid(p.SettingsJSON) {
		return errors.New("store: project settings_json is not valid JSON")
	}
	return nil
}

// CreateProject 插入一个项目。ProjectID 为空时自动生成 ULID；空的可选字段取表定义的默认值。
func (d *DB) CreateProject(ctx context.Context, tx *sql.Tx, p *Project) error {
	if p == nil {
		return errors.New("store: project is nil")
	}
	if err := p.applyDefaults(); err != nil {
		return err
	}
	if p.ProjectID == "" {
		p.ProjectID = newID()
	}
	if p.CreatedAt == 0 {
		p.CreatedAt = nowMillis()
	}
	p.UpdatedAt = nowMillis()
	allowed, err := jsonText(p.AllowedPaths)
	if err != nil {
		return err
	}
	denied, err := jsonText(p.DeniedPaths)
	if err != nil {
		return err
	}
	ignore, err := jsonText(p.ContextIgnorePaths)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO projects (`+projectColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ProjectID, p.RootPath, p.Name, p.IsGitRepo, allowed, denied, ignore,
		p.GatePreset, string(p.SettingsJSON), p.CreatedAt, p.UpdatedAt)
	return err
}

// GetProject 按主键读取项目；不存在时返回 ErrNotFound。
func (d *DB) GetProject(ctx context.Context, projectID string) (*Project, error) {
	return scanProject(d.ReadDB().QueryRowContext(ctx,
		`SELECT `+projectColumns+` FROM projects WHERE project_id = ?`, projectID), projectID)
}

func (d *DB) ListRecentProjects(ctx context.Context) ([]*Project, error) {
	rows, err := d.ReadDB().QueryContext(ctx, `SELECT `+projectColumns+` FROM projects
		WHERE EXISTS (SELECT 1 FROM revisions WHERE revisions.project_id = projects.project_id)
		ORDER BY updated_at DESC, project_id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := []*Project{}
	for rows.Next() {
		project, err := scanProject(rows, "")
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// UpdateProject 整行覆盖项目的内容（ProjectID 与 CreatedAt 不变），并把 UpdatedAt 刷到当前时间。
// 项目不存在时返回 ErrNotFound。
func (d *DB) UpdateProject(ctx context.Context, tx *sql.Tx, p *Project) error {
	if p == nil || p.ProjectID == "" {
		return errors.New("store: project ProjectID is required")
	}
	if err := p.applyDefaults(); err != nil {
		return err
	}
	p.UpdatedAt = nowMillis()
	allowed, err := jsonText(p.AllowedPaths)
	if err != nil {
		return err
	}
	denied, err := jsonText(p.DeniedPaths)
	if err != nil {
		return err
	}
	ignore, err := jsonText(p.ContextIgnorePaths)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE projects SET root_path = ?, name = ?, is_git_repo = ?, allowed_paths = ?,
		denied_paths = ?, context_ignore_paths = ?, gate_preset = ?, settings_json = ?, updated_at = ?
		WHERE project_id = ?`,
		p.RootPath, p.Name, p.IsGitRepo, allowed, denied, ignore,
		p.GatePreset, string(p.SettingsJSON), p.UpdatedAt, p.ProjectID)
	return errIfNoRows(res, err, "project", p.ProjectID)
}

// DeleteProject 删除项目行。外键级联会一并删除它名下的 revisions、sessions、tasks、artifacts 索引行等；
// 磁盘上的 artifact 原件文件不会在此删除。
func (d *DB) DeleteProject(ctx context.Context, tx *sql.Tx, projectID string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE project_id = ?`, projectID)
	return errIfNoRows(res, err, "project", projectID)
}

func scanProject(row interface{ Scan(...any) error }, projectID string) (*Project, error) {
	p := &Project{}
	var allowed, denied, ignore, settings string
	err := row.Scan(&p.ProjectID, &p.RootPath, &p.Name, &p.IsGitRepo, &allowed, &denied, &ignore,
		&p.GatePreset, &settings, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: project %s", ErrNotFound, projectID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan project: %w", err)
	}
	if p.AllowedPaths, err = decodeStringArray("projects.allowed_paths", allowed); err != nil {
		return nil, err
	}
	if p.DeniedPaths, err = decodeStringArray("projects.denied_paths", denied); err != nil {
		return nil, err
	}
	if p.ContextIgnorePaths, err = decodeStringArray("projects.context_ignore_paths", ignore); err != nil {
		return nil, err
	}
	p.SettingsJSON = json.RawMessage(settings)
	return p, nil
}

// ---------- Revision ----------

// Revision 是 revisions 表的一行：某个项目某一时刻的文件清单快照。
// 快照一经创建就不应再改，所以没有 Update。
type Revision struct {
	RevisionID     string
	ProjectID      string
	BaseRevisionID *string
	GitBranch      *string
	CommitOID      *string
	ManifestHash   string // sha256:<hex>
	ManifestArtID  string
	CreatedAt      int64 // UTC 毫秒
}

const revisionColumns = `revision_id, project_id, base_revision_id, git_branch, commit_oid, manifest_hash,
	manifest_art_id, created_at`

// CreateRevision 插入一个版本快照。RevisionID 为空时自动生成 ULID。
func (d *DB) CreateRevision(ctx context.Context, tx *sql.Tx, r *Revision) error {
	if r == nil {
		return errors.New("store: revision is nil")
	}
	if r.ProjectID == "" || r.ManifestHash == "" || r.ManifestArtID == "" {
		return errors.New("store: revision ProjectID, ManifestHash and ManifestArtID are required")
	}
	if r.RevisionID == "" {
		r.RevisionID = newID()
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = nowMillis()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO revisions (`+revisionColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.RevisionID, r.ProjectID, nullable(r.BaseRevisionID), nullable(r.GitBranch),
		nullable(r.CommitOID), r.ManifestHash, r.ManifestArtID, r.CreatedAt)
	return err
}

// GetRevision 按主键读取版本快照；不存在时返回 ErrNotFound。
func (d *DB) GetRevision(ctx context.Context, revisionID string) (*Revision, error) {
	r := &Revision{}
	err := d.ReadDB().QueryRowContext(ctx, `SELECT `+revisionColumns+` FROM revisions WHERE revision_id = ?`, revisionID).
		Scan(&r.RevisionID, &r.ProjectID, &r.BaseRevisionID, &r.GitBranch, &r.CommitOID,
			&r.ManifestHash, &r.ManifestArtID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: revision %s", ErrNotFound, revisionID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan revision: %w", err)
	}
	return r, nil
}

// ListRevisions 按创建时间从新到旧返回一个项目的全部版本快照。
func (d *DB) ListRevisions(ctx context.Context, projectID string) ([]*Revision, error) {
	rows, err := d.ReadDB().QueryContext(ctx, `SELECT `+revisionColumns+`
		FROM revisions WHERE project_id = ? ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list revisions: %w", err)
	}
	defer rows.Close()
	var out []*Revision
	for rows.Next() {
		r := &Revision{}
		if err := rows.Scan(&r.RevisionID, &r.ProjectID, &r.BaseRevisionID, &r.GitBranch, &r.CommitOID,
			&r.ManifestHash, &r.ManifestArtID, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: scan revision: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestRevision 返回项目最近创建的版本快照；还没有快照时返回 ErrNotFound。
func (d *DB) LatestRevision(ctx context.Context, projectID string) (*Revision, error) {
	r := &Revision{}
	err := d.ReadDB().QueryRowContext(ctx, `SELECT `+revisionColumns+`
		FROM revisions WHERE project_id = ? ORDER BY created_at DESC, revision_id DESC LIMIT 1`, projectID).
		Scan(&r.RevisionID, &r.ProjectID, &r.BaseRevisionID, &r.GitBranch, &r.CommitOID,
			&r.ManifestHash, &r.ManifestArtID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: latest revision of project %s", ErrNotFound, projectID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan latest revision: %w", err)
	}
	return r, nil
}

// DeleteRevision 删除一个版本快照（级联删除其 symbols 与 symbol_edges）。
// 若仍有 sessions、tasks 等引用它，会被外键约束拒绝并返回错误。
func (d *DB) DeleteRevision(ctx context.Context, tx *sql.Tx, revisionID string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM revisions WHERE revision_id = ?`, revisionID)
	return errIfNoRows(res, err, "revision", revisionID)
}

// ---------- Session ----------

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
	UpdatedAt       int64 // UTC 毫秒
}

const sessionColumns = `session_id, project_id, revision_id, mode, role, pi_session_path, parent_session_id,
	draft_text, updated_at`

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
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.SessionID, s.ProjectID, s.RevisionID, s.Mode, s.Role, s.PISessionPath,
		nullable(s.ParentSessionID), s.DraftText, s.UpdatedAt)
	return err
}

// GetSession 按主键读取会话；不存在时返回 ErrNotFound。
func (d *DB) GetSession(ctx context.Context, sessionID string) (*Session, error) {
	s := &Session{}
	err := d.ReadDB().QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE session_id = ?`, sessionID).
		Scan(&s.SessionID, &s.ProjectID, &s.RevisionID, &s.Mode, &s.Role, &s.PISessionPath,
			&s.ParentSessionID, &s.DraftText, &s.UpdatedAt)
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
		pi_session_path = ?, parent_session_id = ?, draft_text = ?, updated_at = ?
		WHERE session_id = ?`,
		s.ProjectID, s.RevisionID, s.Mode, s.Role, s.PISessionPath,
		nullable(s.ParentSessionID), s.DraftText, s.UpdatedAt, s.SessionID)
	return errIfNoRows(res, err, "session", s.SessionID)
}

// DeleteSession 删除会话。若仍有 tasks 等引用它，会被外键约束拒绝并返回错误。
func (d *DB) DeleteSession(ctx context.Context, tx *sql.Tx, sessionID string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE session_id = ?`, sessionID)
	return errIfNoRows(res, err, "session", sessionID)
}

// ---------- Task ----------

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

// ---------- TaskEvent ----------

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
