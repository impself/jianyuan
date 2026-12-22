package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"yuanjian/internal/coding"
	"yuanjian/internal/gitws"
	"yuanjian/internal/knowledge"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const maxDiffPreviewBytes = 1 << 20

var errWorktreePreviewChanged = errors.New("app: worktree preview changed")

// EditService 对外提供受控 Worktree Diff 查询、逐 Hunk 审批落盘及草案暂存/恢复。
type EditService struct {
	db  *store.DB
	git *gitws.Manager
}

func NewEditService(db *store.DB, git *gitws.Manager) *EditService {
	return &EditService{db: db, git: git}
}

// WorktreeTaskSummary 供前端展示当前项目待审批与已暂存的修改任务。
type WorktreeTaskSummary struct {
	TaskID      string `json:"task_id"`
	State       string `json:"state"`
	BaseRevID   string `json:"base_rev_id"`
	DraftArtID  string `json:"draft_art_id"`
	HasWorktree bool   `json:"has_worktree"`
	UpdatedAt   int64  `json:"updated_at"`
}

// DiffFileView 为 Monaco DiffEditor 提供分组 Hunk 与左右全文对比内容。
type DiffFileView struct {
	gitws.FileDiff
	OriginalContent string `json:"original_content"`
	ModifiedContent string `json:"modified_content"`
	Truncated       bool   `json:"truncated"`
}

// WorktreeDiffView 是某个任务当前 Worktree 的审批视图数据。
type WorktreeDiffView struct {
	ProjectID           string                   `json:"project_id"`
	TaskID              string                   `json:"task_id"`
	TaskState           string                   `json:"task_state"`
	BaseRevID           string                   `json:"base_rev_id"`
	PreviewHash         string                   `json:"preview_hash"`
	SelectionHash       string                   `json:"selection_hash"`
	AllIDs              []string                 `json:"all_ids"`
	Files               []DiffFileView           `json:"files"`
	Review              *TaskReviewSnapshot      `json:"review,omitempty"`
	CompanionCandidates []coding.OrphanCandidate `json:"companion_candidates,omitempty"`
}

// ApplyHunksInput 是前端提交逐 Hunk 审批落盘的请求；后端重新读取真实 Worktree Diff 核验。
type ApplyHunksInput struct {
	ProjectID             string   `json:"project_id"`
	TaskID                string   `json:"task_id"`
	Actor                 string   `json:"actor"`
	SelectedIDs           []string `json:"selected_ids"`
	ExpectedPreviewHash   string   `json:"expected_preview_hash"`
	ExpectedSelectionHash string   `json:"expected_selection_hash"`
}

// ResumedDraft 返回恢复后的任务租约与最新 Diff 视图。
type ResumedDraft struct {
	TaskID       string            `json:"task_id"`
	WorktreePath string            `json:"worktree_path"`
	BaseRevID    string            `json:"base_rev_id"`
	Diff         *WorktreeDiffView `json:"diff"`
}

// ListWorktreeTasks 列出项目当前持有写锁或已暂存草案（shelved）的任务。
func (s *EditService) ListWorktreeTasks(ctx context.Context, projectID string) ([]WorktreeTaskSummary, error) {
	if _, err := s.projectScope(ctx, projectID); err != nil {
		return nil, err
	}
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT t.task_id, t.state, COALESCE(t.base_rev_id, t.revision_id),
		COALESCE(t.draft_art_id, ''), CASE WHEN l.task_id IS NULL THEN 0 ELSE 1 END, t.updated_at
		FROM tasks t
		LEFT JOIN worktree_leases l ON l.task_id = t.task_id
		WHERE t.project_id = ? AND (t.state = 'shelved' OR (t.state = 'waiting_approval' AND l.task_id IS NOT NULL))
		ORDER BY t.updated_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("app: list worktree tasks: %w", err)
	}
	defer rows.Close()
	out := []WorktreeTaskSummary{}
	for rows.Next() {
		var item WorktreeTaskSummary
		var hasWT int
		if err := rows.Scan(&item.TaskID, &item.State, &item.BaseRevID, &item.DraftArtID, &hasWT, &item.UpdatedAt); err != nil {
			return nil, fmt.Errorf("app: scan worktree task: %w", err)
		}
		item.HasWorktree = hasWT == 1
		out = append(out, item)
	}
	return out, rows.Err()
}

// GetWorktreeDiff 读取任务 Worktree 当前差异，返回分组 Hunk、默认全选摘要与 Monaco 对比文本。
func (s *EditService) GetWorktreeDiff(ctx context.Context, projectID, taskID string) (*WorktreeDiffView, error) {
	if s.git == nil {
		return nil, errors.New("app: worktree manager is unavailable")
	}
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	task, err := s.approvalTask(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	wtPath, err := s.activeWorktreePath(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	raw, err := s.git.WorktreeDiff(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	files, err := parseTaskGroupedDiff(raw, task)
	if err != nil {
		return nil, err
	}
	baseRevID := task.RevisionID
	if task.BaseRevID != nil && *task.BaseRevID != "" {
		baseRevID = *task.BaseRevID
	}

	origRoot, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		return nil, err
	}
	defer origRoot.Close()
	wtRoot, err := os.OpenRoot(wtPath)
	if err != nil {
		return nil, err
	}
	defer wtRoot.Close()

	allIDs := []string{}
	views := make([]DiffFileView, 0, len(files))
	for _, f := range files {
		view := DiffFileView{FileDiff: f}
		for _, hk := range f.Hunks {
			allIDs = append(allIDs, hk.ID)
		}
		if !f.Binary && scope.Allows(f.Path, false) == nil {
			origText, origTrunc := readPreviewText(origRoot, f.Path, !f.NewFile)
			modText, modTrunc := readPreviewText(wtRoot, f.Path, !f.Deleted)
			view.OriginalContent = origText
			view.ModifiedContent = modText
			view.Truncated = origTrunc || modTrunc
		}
		views = append(views, view)
	}

	selHash := ""
	if len(allIDs) > 0 {
		selHash, err = gitws.ComputeSelectionHash(files, allIDs)
		if err != nil {
			return nil, err
		}
	}
	reviewSnap, companionCands := readTaskMetadata(task.ConfigJSON)
	return &WorktreeDiffView{
		ProjectID:           projectID,
		TaskID:              taskID,
		TaskState:           task.State,
		BaseRevID:           baseRevID,
		PreviewHash:         worktreePreviewHash(raw, task.ConfigJSON),
		SelectionHash:       selHash,
		AllIDs:              allIDs,
		Files:               views,
		Review:              reviewSnap,
		CompanionCandidates: companionCands,
	}, nil
}

// ComputeSelectionHash 仅为与面板预览一致的候选差异计算选区摘要。
func (s *EditService) ComputeSelectionHash(ctx context.Context, projectID, taskID, previewHash string, selectedIDs []string) (string, error) {
	if len(selectedIDs) == 0 {
		return "", nil
	}
	files, err := s.loadApprovalDiff(ctx, projectID, taskID, previewHash)
	if err != nil {
		return "", err
	}
	return gitws.ComputeSelectionHash(files, selectedIDs)
}

// ApplySelectedHunks 重新解析真实 Worktree Diff，核验 selection_hash 与原文件基线 SHA-256 后应用选区。
func (s *EditService) ApplySelectedHunks(ctx context.Context, input ApplyHunksInput) (*gitws.ApplyResult, error) {
	files, err := s.loadApprovalDiff(ctx, input.ProjectID, input.TaskID, input.ExpectedPreviewHash)
	if err != nil {
		return nil, err
	}
	result, err := s.git.ApplySelectedHunks(ctx, gitws.ApplyRequest{
		ProjectID:             input.ProjectID,
		TaskID:                input.TaskID,
		Actor:                 input.Actor,
		Files:                 files,
		SelectedIDs:           input.SelectedIDs,
		ExpectedSelectionHash: input.ExpectedSelectionHash,
		ReleaseLease:          true,
	})
	if err != nil {
		return nil, err
	}
	if result != nil && result.Revision != nil {
		if _, invErr := knowledge.InvalidateOnRevision(ctx, s.db, input.ProjectID, result.Revision.RevisionID); invErr != nil {
			log.Printf("app: invalidate stale knowledge after apply revision %s: %v", result.Revision.RevisionID, invErr)
		}
	}
	return result, nil
}

func (s *EditService) loadApprovalDiff(ctx context.Context, projectID, taskID, previewHash string) ([]gitws.FileDiff, error) {
	if s.git == nil {
		return nil, errors.New("app: worktree manager is unavailable")
	}
	task, err := s.approvalTask(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	raw, err := s.git.WorktreeDiff(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	if previewHash != worktreePreviewHash(raw, task.ConfigJSON) {
		return nil, errWorktreePreviewChanged
	}
	return parseTaskGroupedDiff(raw, task)
}

// SetHunkGroup 保存用户对待审批改动块的分组，不改变候选文件。
func (s *EditService) SetHunkGroup(ctx context.Context, projectID, taskID, previewHash, hunkID, group string) error {
	if group != gitws.GroupFeature && group != gitws.GroupCleanup {
		return fmt.Errorf("app: invalid hunk group %q", group)
	}
	task, err := s.approvalTask(ctx, projectID, taskID)
	if err != nil {
		return err
	}
	raw, err := s.git.WorktreeDiff(ctx, projectID, taskID)
	if err != nil {
		return err
	}
	if previewHash != worktreePreviewHash(raw, task.ConfigJSON) {
		return errWorktreePreviewChanged
	}
	files, err := parseTaskGroupedDiff(raw, task)
	if err != nil {
		return err
	}
	if _, err := gitws.ComputeSelectionHash(files, []string{hunkID}); err != nil {
		return err
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(task.ConfigJSON, &config); err != nil {
		return err
	}
	if config == nil {
		return errors.New("app: task config must be a JSON object")
	}
	groups, err := readTaskHunkGroups(raw, task.ConfigJSON)
	if err != nil {
		return err
	}
	if groups == nil {
		groups = make(map[string]string)
	}
	groups[hunkID] = group
	config["hunk_groups"], err = json.Marshal(groups)
	if err != nil {
		return err
	}
	config["hunk_group_source"] = json.RawMessage(fmt.Sprintf(`"%x"`, sha256.Sum256(raw)))
	persisted, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET config_json = ?, updated_at = ?
			WHERE task_id = ? AND project_id = ? AND state = 'waiting_approval' AND config_json = ?`,
			string(persisted), time.Now().UnixMilli(), taskID, projectID, string(task.ConfigJSON))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errWorktreePreviewChanged
		}
		return nil
	})
}

type taskDiffGroupConfig struct {
	HunkGroups map[string]string `json:"hunk_groups"`
	Source     string            `json:"hunk_group_source"`
}

// parseTaskGroupedDiff 解析 Worktree Diff，并按 tasks.config_json.hunk_groups 覆盖各 Hunk 的分组
// （仅支持 "feature" / "cleanup"，键名可为精确 hunk.ID 或 "<path>#<index>"）。
// 预览、选区摘要重算与应用落盘共用此入口，确保分组与 selection_hash 一致。
func parseTaskGroupedDiff(raw []byte, task *store.Task) ([]gitws.FileDiff, error) {
	files, err := gitws.ParseGroupedDiff(raw, gitws.GroupFeature)
	if err != nil {
		return nil, err
	}
	groups, err := readTaskHunkGroups(raw, task.ConfigJSON)
	if err != nil {
		return nil, err
	}
	if task.Kind == "deadcode_cleanup" {
		for i := range files {
			for j := range files[i].Hunks {
				files[i].Hunks[j].Group = gitws.GroupCleanup
			}
		}
	} else if len(groups) > 0 {
		_, candidates := readTaskMetadata(task.ConfigJSON)
		files, _ = coding.TagCleanupHunks(files, candidates)
	}
	for k, g := range groups {
		if g != gitws.GroupFeature && g != gitws.GroupCleanup {
			return nil, fmt.Errorf("app: invalid hunk group %q for %q", g, k)
		}
	}
	for fi := range files {
		for hi := range files[fi].Hunks {
			hk := &files[fi].Hunks[hi]
			if g, ok := groups[hk.ID]; ok {
				hk.Group = g
			} else if g, ok := groups[fmt.Sprintf("%s#%d", hk.Path, hk.Index)]; ok {
				hk.Group = g
			}
		}
	}
	return files, nil
}

func readTaskMetadata(config []byte) (*TaskReviewSnapshot, []coding.OrphanCandidate) {
	var meta struct {
		GradedReview     *TaskReviewSnapshot      `json:"graded_review"`
		CompanionCleanup []coding.OrphanCandidate `json:"companion_cleanup"`
	}
	if err := json.Unmarshal(config, &meta); err != nil {
		return nil, nil
	}
	return meta.GradedReview, meta.CompanionCleanup
}

func readTaskHunkGroups(raw, config []byte) (map[string]string, error) {
	var cfg taskDiffGroupConfig
	if err := json.Unmarshal(config, &cfg); err != nil {
		return nil, fmt.Errorf("app: parse task hunk groups: %w", err)
	}
	if cfg.Source != "" && cfg.Source != fmt.Sprintf("%x", sha256.Sum256(raw)) {
		return nil, nil
	}
	return cfg.HunkGroups, nil
}

func worktreePreviewHash(raw, config []byte) string {
	h := sha256.New()
	h.Write(raw)
	h.Write([]byte{0})
	h.Write(config)
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

func (s *EditService) approvalTask(ctx context.Context, projectID, taskID string) (*store.Task, error) {
	task, err := s.db.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task.ProjectID != projectID {
		return nil, fmt.Errorf("app: task %s does not belong to project %s", taskID, projectID)
	}
	if task.State != "waiting_approval" {
		return nil, gitws.ErrApprovalNotReady
	}
	return task, nil
}

// ShelveDraft 打包当前 Worktree 差异并释放写锁，任务进入 shelved 状态。
func (s *EditService) ShelveDraft(ctx context.Context, projectID, taskID string) (string, error) {
	if s.git == nil {
		return "", errors.New("app: worktree manager is unavailable")
	}
	if _, err := s.approvalTask(ctx, projectID, taskID); err != nil {
		return "", err
	}
	raw, err := s.git.WorktreeDiff(ctx, projectID, taskID)
	if err != nil {
		return "", err
	}
	return s.git.ShelveDraft(ctx, projectID, taskID, raw)
}

// ResumeDraft 恢复暂存草案：重核最新基线、重新抢锁并在隔离 Worktree 内重放 Patch。
func (s *EditService) ResumeDraft(ctx context.Context, projectID, taskID string) (*ResumedDraft, error) {
	if s.git == nil {
		return nil, errors.New("app: worktree manager is unavailable")
	}
	lease, patch, err := s.git.ResumeDraft(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(patch)) > 0 {
		// 仅在隔离 Worktree 内重放暂存 Patch，不触碰用户原目录；重放失败立即回滚并保持 shelved。
		if err := applyPatchToWorktree(ctx, lease.WorktreePath, patch); err != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_ = s.db.WriteTx(cleanCtx, func(tx *sql.Tx) error {
				_, execErr := tx.ExecContext(cleanCtx, `UPDATE tasks SET state = 'shelved', updated_at = ? WHERE task_id = ? AND project_id = ?`,
					time.Now().UTC().UnixMilli(), taskID, projectID)
				return execErr
			})
			return nil, errors.Join(fmt.Errorf("app: replay shelved patch: %w", err), s.git.ReleaseLease(cleanCtx, projectID, taskID))
		}
	}
	diff, err := s.GetWorktreeDiff(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	return &ResumedDraft{
		TaskID:       taskID,
		WorktreePath: lease.WorktreePath,
		BaseRevID:    lease.BaseRevID,
		Diff:         diff,
	}, nil
}

func (s *EditService) projectScope(ctx context.Context, projectID string) (workspace.Scope, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return workspace.Scope{}, err
	}
	return workspace.ScopeOf(project)
}

func (s *EditService) activeWorktreePath(ctx context.Context, projectID, taskID string) (string, error) {
	var wtPath string
	err := s.db.ReadDB().QueryRowContext(ctx,
		`SELECT worktree_path FROM worktree_leases WHERE project_id = ? AND task_id = ?`,
		projectID, taskID).Scan(&wtPath)
	if errors.Is(err, sql.ErrNoRows) {
		return "", gitws.ErrLeaseNotHeld
	}
	if err != nil {
		return "", err
	}
	return wtPath, nil
}

func applyPatchToWorktree(ctx context.Context, wtPath string, patch []byte) error {
	tmpDir := filepath.Join(filepath.Dir(filepath.Dir(wtPath)), "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(tmpDir, "gitws-patch-*")
	if err != nil {
		return err
	}
	patchPath := tmpFile.Name()
	defer os.Remove(patchPath)
	if _, err := tmpFile.Write(patch); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	_, err = gitws.RunGit(ctx, "", wtPath, "apply", "--whitespace=nowarn", patchPath)
	return err
}

func readPreviewText(root *os.Root, rel string, expect bool) (string, bool) {
	if !expect {
		return "", false
	}
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxDiffPreviewBytes+1))
	if err != nil {
		return "", false
	}
	truncated := len(data) > maxDiffPreviewBytes
	if truncated {
		data = data[:maxDiffPreviewBytes]
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return string(data), truncated
}
