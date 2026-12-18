// 基础仓储按表分文件：本文件放各表共用的小工具和 projects 表，其余是 revisions_repo.go、
// sessions_repo.go、tasks_repo.go（含 task_events）。结构体字段与规格 04 的表一一对应。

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

// 这些仓储文件的写方法都要求传入 tx，而 tx 只能从 WriteTx 的回调里拿到。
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
