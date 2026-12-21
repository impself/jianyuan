package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"yuanjian/internal/store"
)

type archivedModelCall struct {
	CallID       string  `json:"call_id"`
	TaskID       string  `json:"task_id"`
	SessionID    string  `json:"session_id"`
	Provider     string  `json:"provider"`
	Model        string  `json:"model"`
	State        string  `json:"state"`
	InputTokens  int64   `json:"input_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	EstCostUSD   float64 `json:"est_cost_usd"`
	CreatedAt    int64   `json:"created_at"`
	SettledAt    *int64  `json:"settled_at"`
}

type archivedExecution struct {
	ExecutionID   string `json:"execution_id"`
	TaskID        string `json:"task_id"`
	RevisionID    string `json:"revision_id"`
	Kind          string `json:"kind"`
	Status        string `json:"status"`
	Runtime       string `json:"runtime_backend"`
	ImageRef      string `json:"image_ref"`
	IsolationJSON string `json:"isolation_json"`
	CommandText   string `json:"command_text"`
	ExitCode      *int   `json:"exit_code"`
	OutputArtID   string `json:"output_art_id"`
	Reason        string `json:"reason"`
	StartedAt     int64  `json:"started_at"`
	EndedAt       *int64 `json:"ended_at"`
}

type archivedArtifact struct {
	ArtifactID     string `json:"artifact_id"`
	Kind           string `json:"kind"`
	DBSHA256       string `json:"db_sha256"`
	ActualSHA256   string `json:"actual_sha256"`
	Bytes          int64  `json:"bytes"`
	StoragePath    string `json:"storage_path"`
	SHA256Verified bool   `json:"sha256_verified"`
}

type evidenceSnapshot struct {
	modelCalls []archivedModelCall
	executions []archivedExecution
	artifacts  []archivedArtifact
}

func captureEvidenceSnapshot(ctx context.Context, db *store.DB, dataDir string) (*evidenceSnapshot, error) {
	snap := &evidenceSnapshot{
		modelCalls: []archivedModelCall{},
		executions: []archivedExecution{},
		artifacts:  []archivedArtifact{},
	}
	mcRows, err := db.ReadDB().QueryContext(ctx, `SELECT call_id, COALESCE(task_id, ''), session_id, provider, model, state,
		input_tokens, cached_tokens, output_tokens, est_cost_usd, created_at, settled_at FROM model_calls ORDER BY rowid`)
	if err != nil {
		return nil, fmt.Errorf("devbench: export model_calls: %w", err)
	}
	defer mcRows.Close()
	for mcRows.Next() {
		var c archivedModelCall
		if err := mcRows.Scan(&c.CallID, &c.TaskID, &c.SessionID, &c.Provider, &c.Model, &c.State,
			&c.InputTokens, &c.CachedTokens, &c.OutputTokens, &c.EstCostUSD, &c.CreatedAt, &c.SettledAt); err != nil {
			return nil, err
		}
		snap.modelCalls = append(snap.modelCalls, c)
	}
	if err := mcRows.Err(); err != nil {
		return nil, err
	}

	exRows, err := db.ReadDB().QueryContext(ctx, `SELECT execution_id, COALESCE(task_id, ''), revision_id, kind, status,
		COALESCE(runtime_backend, 'none'), COALESCE(image_ref, ''), isolation_json, command_text,
		exit_code, COALESCE(output_art_id, ''), COALESCE(reason, ''), started_at, ended_at FROM executions ORDER BY started_at`)
	if err != nil {
		return nil, fmt.Errorf("devbench: export executions: %w", err)
	}
	defer exRows.Close()
	for exRows.Next() {
		var e archivedExecution
		if err := exRows.Scan(&e.ExecutionID, &e.TaskID, &e.RevisionID, &e.Kind, &e.Status,
			&e.Runtime, &e.ImageRef, &e.IsolationJSON, &e.CommandText,
			&e.ExitCode, &e.OutputArtID, &e.Reason, &e.StartedAt, &e.EndedAt); err != nil {
			return nil, err
		}
		snap.executions = append(snap.executions, e)
	}
	if err := exRows.Err(); err != nil {
		return nil, err
	}

	artRows, err := db.ReadDB().QueryContext(ctx, `SELECT artifact_id, kind, sha256, bytes, storage_path FROM artifacts ORDER BY created_at, artifact_id`)
	if err != nil {
		return nil, fmt.Errorf("devbench: export artifacts: %w", err)
	}
	defer artRows.Close()
	for artRows.Next() {
		var a archivedArtifact
		if err := artRows.Scan(&a.ArtifactID, &a.Kind, &a.DBSHA256, &a.Bytes, &a.StoragePath); err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(filepath.Join(dataDir, "artifacts", filepath.FromSlash(a.StoragePath)))
		if err != nil {
			return nil, fmt.Errorf("devbench: read artifact %s (%s): %w", a.ArtifactID, a.StoragePath, err)
		}
		sum := sha256.Sum256(raw)
		a.ActualSHA256 = "sha256:" + hex.EncodeToString(sum[:])
		want := a.DBSHA256
		if !strings.HasPrefix(want, "sha256:") {
			want = "sha256:" + want
		}
		a.SHA256Verified = a.ActualSHA256 == want && int64(len(raw)) == a.Bytes
		snap.artifacts = append(snap.artifacts, a)
	}
	if err := artRows.Err(); err != nil {
		return nil, err
	}
	return snap, nil
}

// archiveTaskEvidence 必须在 db.Close() 之后调用，确保 SQLite WAL 已 checkpoint 落盘；
// 严禁复制 secrets.bin 或任何密钥文件。
func archiveTaskEvidence(evidenceRoot, taskID, dataDir string, snap *evidenceSnapshot) (dir string, ledgerPath string, verified bool, err error) {
	if err := ValidateIsolationPath(evidenceRoot); err != nil {
		return "", "", false, err
	}
	if !isSafeTaskID(taskID) {
		return "", "", false, fmt.Errorf("devbench: invalid evidence task id %q", taskID)
	}
	taskDir := filepath.Join(evidenceRoot, taskID)
	if err := os.Mkdir(taskDir, 0o700); err != nil {
		return "", "", false, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(filepath.Join(dataDir, "yuanjian.db"+suffix)); !errors.Is(err, os.ErrNotExist) {
			return "", "", false, fmt.Errorf("devbench: SQLite sidecar %s not cleared: %v", suffix, err)
		}
	}
	srcDB := filepath.Join(dataDir, "yuanjian.db")
	dstDB := filepath.Join(taskDir, "ledger.sqlite")
	dbBytes, err := os.ReadFile(srcDB)
	if err != nil {
		return "", "", false, fmt.Errorf("devbench: read yuanjian.db: %w", err)
	}
	if err := os.WriteFile(dstDB, dbBytes, 0o600); err != nil {
		return "", "", false, err
	}
	srcArt := filepath.Join(dataDir, "artifacts")
	if info, statErr := os.Stat(srcArt); statErr == nil && info.IsDir() {
		if err := copyTree(srcArt, filepath.Join(taskDir, "artifacts"), false); err != nil {
			return "", "", false, fmt.Errorf("devbench: copy artifacts: %w", err)
		}
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return "", "", false, statErr
	}
	verified = len(snap.artifacts) > 0
	for _, a := range snap.artifacts {
		if !a.SHA256Verified {
			verified = false
		}
	}
	if err := writeJSON(filepath.Join(taskDir, "model_calls.json"), snap.modelCalls); err != nil {
		return "", "", false, err
	}
	if err := writeJSON(filepath.Join(taskDir, "executions.json"), snap.executions); err != nil {
		return "", "", false, err
	}
	if err := writeJSON(filepath.Join(taskDir, "artifacts_manifest.json"), snap.artifacts); err != nil {
		return "", "", false, err
	}
	return filepath.ToSlash(taskDir), filepath.ToSlash(dstDB), verified, nil
}
