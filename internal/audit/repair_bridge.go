package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"yuanjian/internal/store"
)

// RepairTicket 是从安全审计交接给 Coding 模式的结构化修复单。
type RepairTicket struct {
	TaskID        string `json:"task_id"`
	ProjectID     string `json:"project_id"`
	RevisionID    string `json:"revision_id"`
	OccurrenceID  string `json:"occurrence_id"`
	Title         string `json:"title"`
	FilePath      string `json:"file_path"`
	EvidenceLevel string `json:"evidence_level"`
	PatchArtID    string `json:"patch_art_id,omitempty"`
}

// CreateRepairTicket 为 confirmed 漏洞生成 repair 任务并流转至 fixing（供 Coding 独占 Worktree 完善审批）。
func CreateRepairTicket(ctx context.Context, db *store.DB, projectID, occurrenceID, patchArtID, actor string) (*RepairTicket, error) {
	var (
		revID, title, filePath, evidence, disp string
	)
	err := db.ReadDB().QueryRowContext(ctx, `SELECT o.revision_id, f.title, o.file_path, o.evidence_level, o.disposition
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.occurrence_id = ? AND f.project_id = ?`, occurrenceID, projectID).Scan(
		&revID, &title, &filePath, &evidence, &disp,
	)
	if err != nil {
		return nil, err
	}
	if disp != "confirmed" {
		return nil, fmt.Errorf("audit: repair ticket requires confirmed occurrence, got %s", disp)
	}
	cfg, err := json.Marshal(map[string]string{
		"occurrence_id": occurrenceID,
		"file_path":     filePath,
		"evidence":      evidence,
		"patch_art_id":  patchArtID,
	})
	if err != nil {
		return nil, err
	}
	task := &store.Task{
		ProjectID: projectID, RevisionID: revID, BaseRevID: &revID,
		Kind: "repair", State: "waiting_approval", ConfigJSON: cfg,
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateTask(ctx, tx, task) }); err != nil {
		return nil, err
	}
	if err := DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "fixing",
		Actor: actor, Reason: "repair ticket created: " + task.TaskID, HasRepairTask: true,
	}); err != nil {
		return nil, err
	}
	return &RepairTicket{
		TaskID: task.TaskID, ProjectID: projectID, RevisionID: revID,
		OccurrenceID: occurrenceID, Title: title, FilePath: filePath,
		EvidenceLevel: evidence, PatchArtID: patchArtID,
	}, nil
}

// SubmitRepairForVerification 将 fixing 状态的修复单推进至 verifying（等待核对最终落盘版本与验收结果）。
func SubmitRepairForVerification(ctx context.Context, db *store.DB, projectID, occurrenceID, actor, reason string) error {
	return DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "verifying",
		Actor: actor, Reason: reason,
	})
}

// AcceptRepair 核对原目录最终应用版本哈希与验证哈希一致后，方允许流转为 resolved；
// 若不一致则返回错误并留在 verifying 提示重新核对。
func AcceptRepair(ctx context.Context, db *store.DB, projectID, occurrenceID, verifiedHash, appliedHash, actor, reason string) error {
	if verifiedHash == "" || appliedHash == "" {
		return errors.New("audit: verifiedHash and appliedHash are required to resolve repair")
	}
	if verifiedHash != appliedHash {
		return fmt.Errorf("audit: applied hash %s != verified hash %s; occurrence remains verifying", appliedHash, verifiedHash)
	}
	return DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "resolved",
		VerifiedHash: verifiedHash, AppliedHash: appliedHash, Actor: actor, Reason: reason,
	})
}
