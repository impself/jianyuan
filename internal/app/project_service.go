package app

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"path/filepath"
	"slices"
	"time"

	"yuanjian/internal/audit"
	"yuanjian/internal/knowledge"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

type ProjectService struct{ db *store.DB }

func NewProjectService(db *store.DB) *ProjectService { return &ProjectService{db: db} }

func (s *ProjectService) OpenProject(ctx context.Context, rootPath string) (*store.Project, error) {
	scope, err := workspace.NewScope(rootPath, nil, nil)
	if err != nil {
		return nil, err
	}
	root := scope.RootPath()
	if selected := filepath.Clean(rootPath); selected != root {
		var registered bool
		if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE root_path = ?)`, selected).
			Scan(&registered); err != nil {
			return nil, err
		}
		if registered {
			return nil, workspace.ErrRootChanged
		}
	}
	isGit, err := workspace.DetectGit(root)
	if err != nil {
		return nil, err
	}
	project := &store.Project{RootPath: root, Name: filepath.Base(root), IsGitRepo: isGit}
	if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT project_id FROM projects WHERE root_path = ?`, root).Scan(&project.ProjectID)
		if errors.Is(err, sql.ErrNoRows) {
			return s.db.CreateProject(ctx, tx, project)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE projects SET is_git_repo = ?, updated_at = ? WHERE project_id = ?`,
			isGit, time.Now().UnixMilli(), project.ProjectID)
		return err
	}); err != nil {
		return nil, err
	}
	return s.db.GetProject(ctx, project.ProjectID)
}

func (s *ProjectService) ListRecent(ctx context.Context) ([]*store.Project, error) {
	return s.db.ListRecentProjects(ctx)
}

func (s *ProjectService) UpdateScope(ctx context.Context, projectID string, allowed, denied []string) error {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	project.AllowedPaths, project.DeniedPaths = allowed, denied
	if _, err := workspace.ScopeOf(project); err != nil {
		return err
	}
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error { return s.db.UpdateProject(ctx, tx, project) })
}

func (s *ProjectService) RefreshRevision(ctx context.Context, projectID string) (*store.Revision, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	rev, err := workspace.CreateRevision(ctx, s.db, project)
	if err != nil {
		return nil, err
	}
	syncAfterNewRevision(ctx, s.db, projectID, rev.RevisionID)
	return rev, nil
}

// syncAfterNewRevision 在任意正式入口产生新版本快照后统一失效过期知识并标记未复查的历史问题。
func syncAfterNewRevision(ctx context.Context, db *store.DB, projectID, revID string) {
	if _, err := knowledge.InvalidateOnRevision(ctx, db, projectID, revID); err != nil {
		log.Printf("app: invalidate stale knowledge for revision %s: %v", revID, err)
	}
	if _, err := audit.MarkUncheckedOnRevision(ctx, db, projectID, revID); err != nil {
		log.Printf("app: mark unchecked occurrences for revision %s: %v", revID, err)
	}
}

// CurrentRevision 返回已锁定的版本；新项目尚未锁定版本时返回 nil。
func (s *ProjectService) CurrentRevision(ctx context.Context, projectID string) (*store.Revision, error) {
	if _, err := s.projectScope(ctx, projectID); err != nil {
		return nil, err
	}
	revision, err := s.db.LatestRevision(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return revision, err
}

func (s *ProjectService) projectScope(ctx context.Context, projectID string) (workspace.Scope, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return workspace.Scope{}, err
	}
	return workspace.ScopeOf(project)
}

// ListDirectory 只枚举请求目录的一级条目，不读取文件内容。
func (s *ProjectService) ListDirectory(ctx context.Context, projectID, path string) ([]workspace.Entry, error) {
	scope, err := s.projectScope(ctx, projectID)
	if err != nil {
		return nil, refuseTool(err)
	}
	entries, err := workspace.ListAllowedDir(scope, path)
	if err != nil {
		return nil, refuseTool(err)
	}
	return slices.DeleteFunc(entries, func(entry workspace.Entry) bool { return entry.Symlink }), nil
}

// FileContent 是一次只读预览的结果。Code 非空表示读取被工作区规则拒绝（与模型工具相同的稳定代码），此时 Content 为空。
type FileContent struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
	Code      string `json:"code"`
}

// ReadFile 预览磁盘上的当前文件；模型工具另行核对锁定版本的内容摘要。
func (s *ProjectService) ReadFile(ctx context.Context, projectID, path string) (*FileContent, error) {
	scope, err := s.projectScope(ctx, projectID)
	if err != nil {
		return &FileContent{Path: path, Code: refuseTool(err).code}, nil
	}
	content, truncated, err := workspace.ReadAllowedSlice(scope, path, 0, 0)
	if err != nil {
		return &FileContent{Path: path, Code: refuseTool(err).code}, nil
	}
	return &FileContent{Path: path, Content: content, Truncated: truncated}, nil
}

// revisionFiles 读取一个版本快照的清单并整理成“相对路径 → 摘要”，读取时据此核对文件与锁定的版本一致。
func revisionFiles(ctx context.Context, db *store.DB, revisionID string) (map[string]string, error) {
	revision, err := db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	manifest, err := workspace.ReadManifest(ctx, db, revision)
	if err != nil {
		return nil, err
	}
	return digestsOf(manifest), nil
}

// digestsOf 把清单整理成“相对路径 → 摘要”。
func digestsOf(manifest []workspace.FileManifest) map[string]string {
	files := make(map[string]string, len(manifest))
	for _, file := range manifest {
		files[file.Path] = file.SHA256
	}
	return files
}
