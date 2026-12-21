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

	"yuanjian/internal/workspace"
)

type approvalRecoveryFile struct {
	Path        string      `json:"path"`
	Original    []byte      `json:"original"`
	HadOriginal bool        `json:"had_original"`
	Mode        os.FileMode `json:"mode"`
	AppliedHash string      `json:"applied_hash"`
}

func (m *Manager) stageApprovalRecovery(ctx context.Context, projectID, taskID string, plans []filePlan) error {
	files := make([]approvalRecoveryFile, 0, len(plans))
	for _, plan := range plans {
		file := approvalRecoveryFile{Path: plan.path, Original: plan.original, HadOriginal: plan.hadOriginal, Mode: plan.origMode}
		if !plan.deleteFile {
			file.AppliedHash = sha256Digest(plan.updated)
		}
		files = append(files, file)
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return err
	}
	return m.db.WriteDurableTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE worktree_leases SET approval_recovery = ? WHERE project_id = ? AND task_id = ?
			AND approval_recovery IS NULL AND EXISTS (SELECT 1 FROM tasks WHERE task_id = ? AND state = 'waiting_approval')`,
			raw, projectID, taskID, taskID)
		return requireAffected(res, err, ErrApprovalRecoveryPending)
	})
}

// RecoverApprovals 只撤销没有提交审批记录的文件修改。调用时尚未接受新任务。
func (m *Manager) RecoverApprovals(ctx context.Context) (int, error) {
	rows, err := m.db.ReadDB().QueryContext(ctx, `SELECT project_id, task_id FROM worktree_leases WHERE approval_recovery IS NOT NULL`)
	if err != nil {
		return 0, err
	}
	type pendingApproval struct{ projectID, taskID string }
	var pending []pendingApproval
	for rows.Next() {
		var item pendingApproval
		if err := rows.Scan(&item.projectID, &item.taskID); err != nil {
			return 0, errors.Join(err, rows.Close())
		}
		pending = append(pending, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for i, item := range pending {
		if err := m.restorePendingApproval(ctx, item.projectID, item.taskID); err != nil {
			return i, fmt.Errorf("gitws: recover approval for task %s: %w", item.taskID, err)
		}
	}
	return len(pending), nil
}

func (m *Manager) restorePendingApproval(ctx context.Context, projectID, taskID string) error {
	var raw []byte
	err := m.db.ReadDB().QueryRowContext(ctx, `SELECT approval_recovery FROM worktree_leases
		WHERE project_id = ? AND task_id = ? AND approval_recovery IS NOT NULL`, projectID, taskID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var files []approvalRecoveryFile
	if err := json.Unmarshal(raw, &files); err != nil {
		return fmt.Errorf("gitws: decode approval recovery: %w", err)
	}
	project, err := m.db.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		return err
	}
	defer root.Close()

	// 先核对全部文件；遇到第三种内容时，保留现场与恢复记录。
	var restore []filePlan
	for _, file := range files {
		if err := validateDiffPath(file.Path); err != nil {
			return err
		}
		if err := checkApprovalPath(scope, file.Path); err != nil {
			return err
		}
		current, err := recoveryFileHash(root, filepath.FromSlash(file.Path))
		if err != nil {
			return err
		}
		var original string
		if file.HadOriginal {
			original = sha256Digest(file.Original)
		}
		if current == original {
			continue
		}
		if current != file.AppliedHash {
			return fmt.Errorf("%w: %s has changed since approval", ErrBaseFileModified, file.Path)
		}
		restore = append(restore, filePlan{path: file.Path, original: file.Original, hadOriginal: file.HadOriginal, origMode: file.Mode})
	}
	for _, plan := range restore {
		if err := rollbackFilePlan(root, plan); err != nil {
			return fmt.Errorf("gitws: restore %s: %w", plan.path, err)
		}
	}
	return m.db.WriteDurableTx(ctx, func(tx *sql.Tx) error {
		return clearApprovalRecovery(ctx, tx, projectID, taskID)
	})
}

func clearApprovalRecovery(ctx context.Context, tx *sql.Tx, projectID, taskID string) error {
	res, err := tx.ExecContext(ctx, `UPDATE worktree_leases SET approval_recovery = NULL WHERE project_id = ? AND task_id = ?`, projectID, taskID)
	return requireAffected(res, err, ErrLeaseNotHeld)
}

func recoveryFileHash(root *os.Root, native string) (string, error) {
	info, err := root.Lstat(native)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s", workspace.ErrNotRegularFile, native)
	}
	data, err := root.ReadFile(native)
	if err != nil {
		return "", err
	}
	return sha256Digest(data), nil
}

func checkApprovalPath(scope workspace.Scope, rel string) error {
	resolved, err := workspace.ResolveSafePath(scope, rel)
	if err != nil {
		return err
	}
	if !strings.EqualFold(resolved, filepath.Join(scope.RootPath(), filepath.FromSlash(rel))) {
		return fmt.Errorf("%w: approval path %s is a link", workspace.ErrPathDenied, rel)
	}
	return nil
}
