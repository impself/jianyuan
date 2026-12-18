package app

import (
	"context"
	"database/sql"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"time"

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
	project, err = s.db.GetProject(ctx, project.ProjectID)
	if err != nil {
		return nil, err
	}
	if _, err := workspace.CreateRevision(ctx, s.db, project); err != nil {
		return nil, err
	}
	return project, nil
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
	return workspace.CreateRevision(ctx, s.db, project)
}

// CurrentRevision 返回项目最近一次锁定的版本快照；还没有快照时返回 store.ErrNotFound。
func (s *ProjectService) CurrentRevision(ctx context.Context, projectID string) (*store.Revision, error) {
	return s.db.LatestRevision(ctx, projectID)
}

// ListFiles 返回最近一次版本快照里允许访问的全部文件路径（相对根目录，正斜杠）。
// 禁读路径与符号链接本来就不在清单里，界面据此展示文件树。
func (s *ProjectService) ListFiles(ctx context.Context, projectID string) ([]string, error) {
	manifest, err := s.latestManifest(ctx, projectID)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(manifest))
	for _, file := range manifest {
		paths = append(paths, file.Path)
	}
	return paths, nil
}

// latestManifest 读取项目最近一次版本快照的文件清单。
func (s *ProjectService) latestManifest(ctx context.Context, projectID string) ([]workspace.FileManifest, error) {
	revision, err := s.db.LatestRevision(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return readManifest(ctx, s.db, revision.RevisionID)
}

// FileContent 是一次只读预览的结果。Code 非空表示读取被工作区规则拒绝（与模型工具相同的稳定代码），此时 Content 为空。
type FileContent struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
	Code      string `json:"code"`
}

// ReadFile 供界面只读预览一个文件：范围校验与版本核对和模型的 read_file 完全一致。
// 被拒绝不算错误，而是带着稳定代码的结果，界面据此给出中文原因。
func (s *ProjectService) ReadFile(ctx context.Context, projectID, path string) (*FileContent, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	manifest, err := s.latestManifest(ctx, projectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return &FileContent{Path: path, Code: refuseTool(err).code}, nil
	}
	content, truncated, err := workspace.ReadAllowedSlice(scope.WithRevisionFiles(digestsOf(manifest)), path, 0, 0)
	if err != nil {
		return &FileContent{Path: path, Code: refuseTool(err).code}, nil
	}
	return &FileContent{Path: path, Content: content, Truncated: truncated}, nil
}

// readManifest 读取一个版本快照的完整文件清单。
func readManifest(ctx context.Context, db *store.DB, revisionID string) ([]workspace.FileManifest, error) {
	revision, err := db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	raw, _, err := db.ReadArtifact(ctx, revision.ManifestArtID)
	if err != nil {
		return nil, err
	}
	var manifest []workspace.FileManifest
	if err := jsonv2.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("app: decode revision manifest: %w", err)
	}
	return manifest, nil
}

// revisionFiles 读取一个版本快照的清单并整理成“相对路径 → 摘要”，读取时据此核对文件与锁定的版本一致。
func revisionFiles(ctx context.Context, db *store.DB, revisionID string) (map[string]string, error) {
	manifest, err := readManifest(ctx, db, revisionID)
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
