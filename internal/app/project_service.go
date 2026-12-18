package app

import (
	"context"
	"database/sql"
	"errors"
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
