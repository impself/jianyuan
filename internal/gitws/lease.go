package gitws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/mattn/go-sqlite3"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

var (
	// ErrLeaseHeld：项目写锁已被其他任务占用，或该任务已持有写锁。
	ErrLeaseHeld = errors.New("gitws: worktree lease is already held")
	// ErrLeaseNotHeld：指定任务当前未持有该项目的写锁。
	ErrLeaseNotHeld            = errors.New("gitws: worktree lease is not held by this task")
	ErrApprovalRecoveryPending = errors.New("gitws: approval recovery is pending")
	// ErrNoShelvedDraft：任务未处于 shelved 状态或缺少暂存草案原件。
	ErrNoShelvedDraft = errors.New("gitws: task has no shelved draft")
	// ErrBaseRevisionChanged：草案暂存期间项目最新基线内容已发生变化，拒绝自动覆盖恢复。
	ErrBaseRevisionChanged = errors.New("gitws: base revision changed since draft was shelved")
)

const (
	draftBundleVersion = 1
	cleanupTimeout     = 15 * time.Second
)

// Lease 表示一个任务在项目上持有的独占 Worktree 写锁。
type Lease struct {
	ProjectID    string
	TaskID       string
	WorktreePath string
	BaseRevID    string
}

type draftBundle struct {
	Version   int    `json:"version"`
	ProjectID string `json:"project_id"`
	TaskID    string `json:"task_id"`
	BaseRevID string `json:"base_rev_id"`
	BaseHash  string `json:"base_hash"`
	DiffPatch []byte `json:"diff_patch"`
	ShelvedAt int64  `json:"shelved_at"`
}

// Manager 负责项目级 worktree_leases 互斥、双模式 Worktree 生命周期与草案暂存恢复。
type Manager struct {
	db      *store.DB
	dataDir string
	gitBin  string
}

// NewManager 创建 Manager。gitBin 为空时在执行命令前按 ResolveGitBin 自动定位。
func NewManager(db *store.DB, dataDir, gitBin string) (*Manager, error) {
	if db == nil {
		return nil, errors.New("gitws: db is required")
	}
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("gitws: dataDir is required")
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("gitws: resolve dataDir %q: %w", dataDir, err)
	}
	return &Manager{db: db, dataDir: abs, gitBin: strings.TrimSpace(gitBin)}, nil
}

// AcquireLease 为任务原子抢占项目级独占写锁并创建隔离 Worktree。
// 事务内只写 worktree_leases 行，MinGit 与文件同步全部在事务外执行；若创建失败会自动清理并释放写锁。
func (m *Manager) AcquireLease(ctx context.Context, projectID, taskID, baseRevID string) (*Lease, error) {
	if err := validateIDs(projectID, taskID, baseRevID); err != nil {
		return nil, err
	}
	project, err := m.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	rev, err := m.db.GetRevision(ctx, baseRevID)
	if err != nil {
		return nil, err
	}
	if rev.ProjectID != projectID {
		return nil, fmt.Errorf("gitws: revision %s does not belong to project %s", baseRevID, projectID)
	}
	task, err := m.db.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task.ProjectID != projectID {
		return nil, fmt.Errorf("gitws: task %s does not belong to project %s", taskID, projectID)
	}

	wtPath := m.worktreePath(taskID)
	now := time.Now().UTC().UnixMilli()
	err = m.db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO worktree_leases (project_id, task_id, worktree_path, acquired_at)
			VALUES (?, ?, ?, ?)`, projectID, taskID, wtPath, now)
		return err
	})
	if err != nil {
		if isUniqueConstraint(err) {
			return nil, fmt.Errorf("%w: project %s task %s", ErrLeaseHeld, projectID, taskID)
		}
		return nil, fmt.Errorf("gitws: insert worktree lease: %w", err)
	}

	cleanup := func(cause error) error {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		rmErr := m.removeWorktree(cleanCtx, project, taskID, wtPath)
		delErr := m.deleteLeaseRow(cleanCtx, projectID, taskID)
		return errors.Join(cause, rmErr, delErr)
	}

	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, cleanup(err)
	}
	createdPath, err := m.createWorktree(ctx, project, scope, taskID)
	if err != nil {
		return nil, cleanup(err)
	}
	return &Lease{
		ProjectID:    projectID,
		TaskID:       taskID,
		WorktreePath: createdPath,
		BaseRevID:    baseRevID,
	}, nil
}

// ReleaseLease 销毁任务的 Worktree 并释放项目写锁。
// 先销毁磁盘目录再删除锁记录，确保不会在旧目录尚未回收时把写锁交给下一个任务。
func (m *Manager) ReleaseLease(ctx context.Context, projectID, taskID string) error {
	if err := validateIDs(projectID, taskID); err != nil {
		return err
	}
	wtPath, err := m.WorktreePath(ctx, projectID, taskID)
	if err != nil {
		return err
	}
	project, projErr := m.db.GetProject(ctx, projectID)
	if projErr != nil && !errors.Is(projErr, store.ErrNotFound) {
		return projErr
	}
	if err := m.removeWorktree(ctx, project, taskID, wtPath); err != nil {
		return err
	}
	return m.deleteLeaseRow(ctx, projectID, taskID)
}

// FinishTaskWorktree 保留有差异的草案；空 Worktree 或尚未创建目录的租约可以释放。
func (m *Manager) FinishTaskWorktree(ctx context.Context, projectID, taskID string) (bool, error) {
	wtPath, err := m.WorktreePath(ctx, projectID, taskID)
	if errors.Is(err, ErrLeaseNotHeld) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(wtPath); err == nil {
		diff, err := m.WorktreeDiff(ctx, projectID, taskID)
		if err != nil || len(diff) > 0 {
			return len(diff) > 0, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return false, m.ReleaseLease(ctx, projectID, taskID)
}

// ShelveDraft 将当前 Worktree 差异打包为 diff Artifact、销毁 Worktree 并将任务置为 shelved，
// 在单个事务内同步释放 worktree_leases 让其他任务继续开发。
func (m *Manager) ShelveDraft(ctx context.Context, projectID, taskID string, diffPatch []byte) (string, error) {
	if err := validateIDs(projectID, taskID); err != nil {
		return "", err
	}
	wtPath, err := m.WorktreePath(ctx, projectID, taskID)
	if err != nil {
		return "", err
	}
	project, err := m.db.GetProject(ctx, projectID)
	if err != nil {
		return "", err
	}
	task, err := m.db.GetTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	if task.ProjectID != projectID {
		return "", fmt.Errorf("gitws: task %s does not belong to project %s", taskID, projectID)
	}
	if task.State != "running" && task.State != "waiting_approval" {
		return "", fmt.Errorf("gitws: cannot shelve task %s in state %q", taskID, task.State)
	}
	baseRevID := task.RevisionID
	if task.BaseRevID != nil && *task.BaseRevID != "" {
		baseRevID = *task.BaseRevID
	}
	baseRev, err := m.db.GetRevision(ctx, baseRevID)
	if err != nil {
		return "", err
	}

	bundle := draftBundle{
		Version:   draftBundleVersion,
		ProjectID: projectID,
		TaskID:    taskID,
		BaseRevID: baseRevID,
		BaseHash:  baseRev.ManifestHash,
		DiffPatch: diffPatch,
		ShelvedAt: time.Now().UTC().UnixMilli(),
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		return "", fmt.Errorf("gitws: encode draft bundle: %w", err)
	}
	// 先落盘草案原件，再销毁 Worktree，最后在同一事务里置 shelved 并释放写锁。
	art, err := m.db.PutArtifact(ctx, projectID, "diff", raw, false)
	if err != nil {
		return "", fmt.Errorf("gitws: persist draft artifact: %w", err)
	}
	if err := m.removeWorktree(ctx, project, taskID, wtPath); err != nil {
		return "", err
	}
	now := time.Now().UTC().UnixMilli()
	err = m.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM worktree_leases WHERE project_id = ? AND task_id = ?`, projectID, taskID)
		if err := requireAffected(res, err, ErrLeaseNotHeld); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `UPDATE tasks SET state = 'shelved', base_rev_id = ?, draft_art_id = ?, updated_at = ?
			WHERE task_id = ? AND project_id = ?`, baseRevID, art.ArtifactID, now, taskID, projectID)
		return requireAffected(res, err, fmt.Errorf("%w: task %s", store.ErrNotFound, taskID))
	})
	if err != nil {
		return "", fmt.Errorf("gitws: commit shelved draft: %w", err)
	}
	return art.ArtifactID, nil
}

// ResumeDraft 校验暂存草案原件完整性与项目最新基线摘要，一致则重新抢锁、重建 Worktree
// 并将任务置回 waiting_approval，返回新租约与原始 Patch 字节。
// 基线变更或写锁被占时保持 shelved 状态不变，绝不覆盖或丢失草案。
func (m *Manager) ResumeDraft(ctx context.Context, projectID, taskID string) (*Lease, []byte, error) {
	if err := validateIDs(projectID, taskID); err != nil {
		return nil, nil, err
	}
	task, err := m.db.GetTask(ctx, taskID)
	if err != nil {
		return nil, nil, err
	}
	if task.ProjectID != projectID {
		return nil, nil, fmt.Errorf("gitws: task %s does not belong to project %s", taskID, projectID)
	}
	if task.State != "shelved" || task.DraftArtID == nil || *task.DraftArtID == "" {
		return nil, nil, fmt.Errorf("%w: task %s state=%q", ErrNoShelvedDraft, taskID, task.State)
	}
	raw, _, err := m.db.ReadArtifact(ctx, *task.DraftArtID)
	if err != nil {
		return nil, nil, err
	}
	var bundle draftBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return nil, nil, fmt.Errorf("%w: decode draft bundle: %w", store.ErrArtifactCorrupted, err)
	}
	if bundle.Version != draftBundleVersion || bundle.ProjectID != projectID || bundle.TaskID != taskID || bundle.BaseHash == "" {
		return nil, nil, fmt.Errorf("%w: draft bundle metadata mismatch for task %s", store.ErrArtifactCorrupted, taskID)
	}
	latestRev, err := m.db.LatestRevision(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	if latestRev.ManifestHash != bundle.BaseHash {
		return nil, nil, fmt.Errorf("%w: shelved base=%s latest=%s", ErrBaseRevisionChanged, bundle.BaseRevID, latestRev.RevisionID)
	}

	lease, err := m.AcquireLease(ctx, projectID, taskID, latestRev.RevisionID)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC().UnixMilli()
	err = m.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET state = 'waiting_approval', base_rev_id = ?, updated_at = ?
			WHERE task_id = ? AND project_id = ? AND state = 'shelved'`, latestRev.RevisionID, now, taskID, projectID)
		return requireAffected(res, err, fmt.Errorf("%w: task %s is no longer shelved", ErrNoShelvedDraft, taskID))
	})
	if err != nil {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		return nil, nil, errors.Join(err, m.ReleaseLease(cleanCtx, projectID, taskID))
	}
	return lease, bundle.DiffPatch, nil
}

// RecoverOrphanWorktrees 扫描 worktrees/ 中没有对应 worktree_leases 的残留目录，
// 并清理 tmp/ 下本包遗留的 gitws-* 临时文件，返回已回收路径列表。
func (m *Manager) RecoverOrphanWorktrees(ctx context.Context) ([]string, error) {
	var removed []string
	var errs []error

	entries, err := os.ReadDir(m.worktreesDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("gitws: read worktrees dir: %w", err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		taskID := entry.Name()
		if err := validateID("taskID", taskID); err != nil {
			continue
		}
		active, err := m.isLeaseActive(ctx, taskID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if active {
			continue
		}
		var project *store.Project
		if task, err := m.db.GetTask(ctx, taskID); err == nil {
			if p, projErr := m.db.GetProject(ctx, task.ProjectID); projErr == nil {
				project = p
			}
		}
		wtPath := m.worktreePath(taskID)
		if err := m.removeWorktree(ctx, project, taskID, wtPath); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, wtPath)
	}

	tmpEntries, err := os.ReadDir(m.tmpDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("gitws: read tmp dir: %w", err))
		return removed, errors.Join(errs...)
	}
	for _, entry := range tmpEntries {
		if !strings.HasPrefix(entry.Name(), tmpPrefix) {
			continue
		}
		target := filepath.Join(m.tmpDir(), entry.Name())
		if err := removeAllForce(target); err != nil {
			errs = append(errs, fmt.Errorf("gitws: remove orphan tmp %s: %w", entry.Name(), err))
			continue
		}
		removed = append(removed, target)
	}
	return removed, errors.Join(errs...)
}

// WorktreePath 只返回本项目当前任务持有且无需恢复的工作副本。
func (m *Manager) WorktreePath(ctx context.Context, projectID, taskID string) (string, error) {
	var wtPath string
	var pending bool
	err := m.db.ReadDB().QueryRowContext(ctx,
		`SELECT worktree_path, approval_recovery IS NOT NULL FROM worktree_leases WHERE project_id = ? AND task_id = ?`,
		projectID, taskID).Scan(&wtPath, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: project %s task %s", ErrLeaseNotHeld, projectID, taskID)
	}
	if err != nil {
		return "", fmt.Errorf("gitws: query worktree lease: %w", err)
	}
	if pending {
		return "", ErrApprovalRecoveryPending
	}
	return wtPath, nil
}

func (m *Manager) isLeaseActive(ctx context.Context, taskID string) (bool, error) {
	var exists int
	err := m.db.ReadDB().QueryRowContext(ctx,
		`SELECT 1 FROM worktree_leases WHERE task_id = ? LIMIT 1`, taskID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("gitws: check active lease %s: %w", taskID, err)
	}
	return true, nil
}

func (m *Manager) deleteLeaseRow(ctx context.Context, projectID, taskID string) error {
	return m.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM worktree_leases WHERE project_id = ? AND task_id = ?`, projectID, taskID)
		if err != nil {
			return fmt.Errorf("gitws: delete worktree lease: %w", err)
		}
		return requireAffected(res, nil, fmt.Errorf("%w: project %s task %s", ErrLeaseNotHeld, projectID, taskID))
	})
}

func requireAffected(res sql.Result, execErr, notFoundErr error) error {
	if execErr != nil {
		return execErr
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return notFoundErr
	}
	return nil
}

func isUniqueConstraint(err error) bool {
	return errors.Is(err, sqlite3.ErrConstraintUnique) || errors.Is(err, sqlite3.ErrConstraintPrimaryKey)
}

func validateIDs(ids ...string) error {
	labels := []string{"projectID", "taskID", "baseRevID"}
	for i, id := range ids {
		if err := validateID(labels[i], id); err != nil {
			return err
		}
	}
	return nil
}

func validateID(label, id string) error {
	if id == "" || id == "." || id == ".." {
		return fmt.Errorf("gitws: invalid %s %q", label, id)
	}
	if strings.ContainsAny(id, `/\:`) || strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return fmt.Errorf("gitws: invalid %s %q", label, id)
	}
	if strings.HasSuffix(id, ".") || strings.HasSuffix(id, " ") || !filepath.IsLocal(id) {
		return fmt.Errorf("gitws: invalid %s %q", label, id)
	}
	return nil
}
