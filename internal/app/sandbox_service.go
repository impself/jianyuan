package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"yuanjian/internal/sandbox"
	"yuanjian/internal/store"
)

// ExecutionSummary 供前端状态栏与终端抽屉展示容器执行记录。
type ExecutionSummary struct {
	ExecutionID  string `json:"execution_id"`
	TaskID       string `json:"task_id"`
	RevisionID   string `json:"revision_id"`
	Kind         string `json:"kind"`
	Status       string `json:"status"`
	Runtime      string `json:"runtime_backend"`
	ImageRef     string `json:"image_ref"`
	CommandText  string `json:"command_text"`
	BuildArtHash string `json:"build_art_hash"`
	ExitCode     *int   `json:"exit_code"`
	OutputArtID  string `json:"output_art_id"`
	Reason       string `json:"reason"`
	StartedAt    int64  `json:"started_at"`
	EndedAt      *int64 `json:"ended_at"`
}

// SandboxService 向桌面端暴露容器运行时探测、历史执行日志回放与 SKILL.md 只读检查。
type SandboxService struct {
	db *store.DB
}

func NewSandboxService(db *store.DB) *SandboxService {
	return &SandboxService{db: db}
}

func (s *SandboxService) DetectRuntime(ctx context.Context) sandbox.RuntimeInfo {
	return sandbox.DetectRuntime(ctx, "")
}

func (s *SandboxService) ListExecutions(ctx context.Context, projectID string, limit int) ([]ExecutionSummary, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var rows *sql.Rows
	var err error
	if projectID == "" {
		rows, err = s.db.ReadDB().QueryContext(ctx, `SELECT execution_id, COALESCE(task_id, ''), revision_id, kind, status,
			COALESCE(runtime_backend, 'none'), COALESCE(image_ref, ''), command_text, COALESCE(build_art_hash, ''),
			exit_code, COALESCE(output_art_id, ''), COALESCE(reason, ''), started_at, ended_at
			FROM executions ORDER BY started_at DESC LIMIT ?`, limit)
	} else {
		rows, err = s.db.ReadDB().QueryContext(ctx, `SELECT e.execution_id, COALESCE(e.task_id, ''), e.revision_id, e.kind, e.status,
			COALESCE(e.runtime_backend, 'none'), COALESCE(e.image_ref, ''), e.command_text, COALESCE(e.build_art_hash, ''),
			e.exit_code, COALESCE(e.output_art_id, ''), COALESCE(e.reason, ''), e.started_at, e.ended_at
			FROM executions e
			JOIN revisions r ON r.revision_id = e.revision_id
			WHERE r.project_id = ?
			ORDER BY e.started_at DESC LIMIT ?`, projectID, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("app: list executions: %w", err)
	}
	defer rows.Close()
	out := []ExecutionSummary{}
	for rows.Next() {
		var item ExecutionSummary
		if err := rows.Scan(&item.ExecutionID, &item.TaskID, &item.RevisionID, &item.Kind, &item.Status,
			&item.Runtime, &item.ImageRef, &item.CommandText, &item.BuildArtHash,
			&item.ExitCode, &item.OutputArtID, &item.Reason, &item.StartedAt, &item.EndedAt); err != nil {
			return nil, fmt.Errorf("app: scan execution: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *SandboxService) ReadExecutionLog(ctx context.Context, executionID string) (string, error) {
	var artID sql.NullString
	err := s.db.ReadDB().QueryRowContext(ctx,
		`SELECT output_art_id FROM executions WHERE execution_id = ?`, executionID).Scan(&artID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: execution %s", store.ErrNotFound, executionID)
	}
	if err != nil {
		return "", err
	}
	if !artID.Valid || artID.String == "" {
		return "", nil
	}
	raw, _, err := s.db.ReadArtifact(ctx, artID.String)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (s *SandboxService) InspectSkill(path string) (*sandbox.SkillDocument, error) {
	return sandbox.ReadSkillReadOnly(path)
}
