package audit

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"

	"yuanjian/internal/gitws"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// ErrRepairPatchRequired 表示缺少经验证的补丁原件，拒绝创建空 Worktree 或占用项目写锁进入 fixing。
var ErrRepairPatchRequired = errors.New("audit: verified patch artifact is required before creating a repair ticket")

// RepairTicket 是从安全审计交接给 Coding 模式的结构化修复单。
type RepairTicket struct {
	TaskID         string            `json:"task_id"`
	ProjectID      string            `json:"project_id"`
	RevisionID     string            `json:"revision_id"`
	OccurrenceID   string            `json:"occurrence_id"`
	Title          string            `json:"title"`
	FilePath       string            `json:"file_path"`
	EvidenceLevel  string            `json:"evidence_level"`
	PatchArtID     string            `json:"patch_art_id"`
	VerifiedExecID string            `json:"verified_exec_id"`
	PatchedHashes  map[string]string `json:"patched_hashes"`
	WorktreePath   string            `json:"worktree_path"`
}

type verifiedPatchPayload struct {
	ProjectID      string            `json:"project_id"`
	TaskID         string            `json:"task_id"`
	RevisionID     string            `json:"revision_id"`
	OccurrenceID   string            `json:"occurrence_id"`
	VerifiedExecID string            `json:"verified_exec_id"`
	Files          map[string]string `json:"files"`
	Diff           string            `json:"diff"`
	PatchedHashes  map[string]string `json:"patched_hashes"`
}

// FindLatestVerifiedPatchArtID 查询项目下与指定问题、版本强绑定且验证通过的最新补丁原件 ID（无截断上限）。
func FindLatestVerifiedPatchArtID(ctx context.Context, db *store.DB, projectID, revisionID, occurrenceID string) string {
	return FindLatestVerifiedPatchArtIDs(ctx, db, projectID, map[string]string{occurrenceID: revisionID})[occurrenceID]
}

// FindLatestVerifiedPatchArtIDs 单次扫描项目下所有受保护 diff 原件，批量为目标 occID -> revID 匹配最新已验证补丁（将 N×M 降为 M）。
func FindLatestVerifiedPatchArtIDs(ctx context.Context, db *store.DB, projectID string, targets map[string]string) map[string]string {
	found := map[string]string{}
	if len(targets) == 0 {
		return found
	}
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT artifact_id FROM artifacts
		WHERE project_id = ? AND kind = 'diff' AND protected = 1 ORDER BY created_at DESC`, projectID)
	if err != nil {
		log.Printf("audit: list protected diff artifacts for %s failed: %v", projectID, err)
		return found
	}
	defer rows.Close()
	for rows.Next() {
		if len(found) == len(targets) {
			break
		}
		var id string
		if rows.Scan(&id) != nil {
			continue
		}
		rawPatch, _, rErr := db.ReadArtifact(ctx, id)
		if rErr != nil {
			continue
		}
		var meta struct {
			ProjectID    string `json:"project_id"`
			RevisionID   string `json:"revision_id"`
			OccurrenceID string `json:"occurrence_id"`
		}
		if json.Unmarshal(rawPatch, &meta) != nil || meta.ProjectID != projectID {
			continue
		}
		wantRev, wanted := targets[meta.OccurrenceID]
		if !wanted || found[meta.OccurrenceID] != "" || meta.RevisionID != wantRev {
			continue
		}
		if _, err := loadAndVerifyPatchArtifact(ctx, db, id, projectID, wantRev, meta.OccurrenceID); err == nil {
			found[meta.OccurrenceID] = id
		}
	}
	return found
}

func loadAndVerifyPatchArtifact(ctx context.Context, db *store.DB, patchArtID, projectID, revisionID, occurrenceID string) (verifiedPatchPayload, error) {
	var payload verifiedPatchPayload
	if strings.TrimSpace(patchArtID) == "" {
		return payload, ErrRepairPatchRequired
	}
	rawPatch, _, err := db.ReadArtifact(ctx, patchArtID)
	if err != nil {
		return payload, fmt.Errorf("audit: read patch artifact %s: %w", patchArtID, err)
	}
	if err := json.Unmarshal(rawPatch, &payload); err != nil {
		return payload, fmt.Errorf("audit: decode patch artifact %s: %w", patchArtID, err)
	}
	if payload.ProjectID != projectID || payload.RevisionID != revisionID || payload.OccurrenceID != occurrenceID {
		return payload, fmt.Errorf("audit: patch artifact %s does not match project/revision/occurrence", patchArtID)
	}
	if strings.TrimSpace(payload.VerifiedExecID) == "" {
		return payload, fmt.Errorf("audit: patch artifact %s lacks verified_exec_id", patchArtID)
	}
	var execStatus, execOcc, execRev string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT status, COALESCE(occurrence_id,''), revision_id
		FROM executions WHERE execution_id = ?`, payload.VerifiedExecID).Scan(&execStatus, &execOcc, &execRev); err != nil {
		return payload, fmt.Errorf("audit: verified execution %s not found: %w", payload.VerifiedExecID, err)
	}
	if execStatus != "passed" || execOcc != occurrenceID || execRev != revisionID {
		return payload, fmt.Errorf("audit: verified execution %s invalid (status=%s occ=%s rev=%s)", payload.VerifiedExecID, execStatus, execOcc, execRev)
	}
	if len(payload.PatchedHashes) == 0 || len(payload.Files) == 0 {
		return payload, fmt.Errorf("audit: patch artifact %s has empty files or hashes", patchArtID)
	}
	for rel, wantHash := range payload.PatchedHashes {
		content, ok := payload.Files[rel]
		if !ok {
			return payload, fmt.Errorf("audit: patch artifact %s missing file content for %s", patchArtID, rel)
		}
		if sha256Text(content) != wantHash {
			return payload, fmt.Errorf("audit: patch artifact %s hash mismatch for %s", patchArtID, rel)
		}
	}
	return payload, nil
}

// CreateRepairTicket 为 confirmed 漏洞创建绑定已验证补丁原件的隔离 Worktree（拒绝空补丁创建空 Worktree），
// 将补丁全部文件写入隔离 Worktree 产生真实待审批 Diff，并把完整多文件 PatchedHashes 记入任务配置。
func CreateRepairTicket(ctx context.Context, db *store.DB, gitMgr *gitws.Manager, projectID, occurrenceID, patchArtID, actor string) (*RepairTicket, error) {
	if gitMgr == nil {
		return nil, errors.New("audit: worktree manager is required to create repair ticket")
	}
	var revID, title, filePath, evidence, disp string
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
	if strings.TrimSpace(patchArtID) == "" {
		patchArtID = FindLatestVerifiedPatchArtID(ctx, db, projectID, revID, occurrenceID)
	}
	payload, err := loadAndVerifyPatchArtifact(ctx, db, patchArtID, projectID, revID, occurrenceID)
	if err != nil {
		return nil, err
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}

	// 预先校验补丁涉及的全部文件路径均在项目授权范围内，绝不占锁后才发现越界。
	paths := make([]string, 0, len(payload.Files))
	for rel := range payload.Files {
		norm := normPath(rel)
		if scope.Allows(norm, false) != nil {
			return nil, fmt.Errorf("audit: patch path %q denied", rel)
		}
		paths = append(paths, norm)
	}
	slices.Sort(paths)

	cfg, err := json.Marshal(map[string]any{
		"occurrence_id":    occurrenceID,
		"file_path":        filePath,
		"evidence":         evidence,
		"patch_art_id":     patchArtID,
		"verified_exec_id": payload.VerifiedExecID,
		"patched_hashes":   payload.PatchedHashes,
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
	failTask := func() {
		if fErr := db.WriteTx(context.Background(), func(tx *sql.Tx) error {
			_, uErr := tx.ExecContext(context.Background(), `UPDATE tasks SET state = 'failed' WHERE task_id = ?`, task.TaskID)
			return uErr
		}); fErr != nil {
			log.Printf("audit: mark repair task %s failed: %v", task.TaskID, fErr)
		}
	}

	lease, err := gitMgr.AcquireLease(ctx, projectID, task.TaskID, revID)
	if err != nil {
		failTask()
		return nil, err
	}
	releaseAndFail := func(cause error) (*RepairTicket, error) {
		relErr := gitMgr.ReleaseLease(context.Background(), projectID, task.TaskID)
		if relErr != nil {
			log.Printf("audit: CRITICAL release lease failed for project=%s task=%s: %v", projectID, task.TaskID, relErr)
			cause = errors.Join(cause, fmt.Errorf("release worktree lease: %w", relErr))
		}
		failTask()
		return nil, cause
	}

	wtRoot, oErr := os.OpenRoot(lease.WorktreePath)
	if oErr != nil {
		return releaseAndFail(oErr)
	}
	defer wtRoot.Close()
	for _, norm := range paths {
		if wErr := writeRootFile(wtRoot, norm, []byte(payload.Files[norm])); wErr != nil {
			return releaseAndFail(wErr)
		}
	}
	diffRaw, dErr := gitMgr.WorktreeDiff(ctx, projectID, task.TaskID)
	if dErr != nil || len(bytes.TrimSpace(diffRaw)) == 0 {
		return releaseAndFail(errors.New("audit: patch produced empty worktree diff"))
	}

	if err := DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "fixing",
		Actor: actor, Reason: "repair ticket created: " + task.TaskID,
	}); err != nil {
		return releaseAndFail(err)
	}
	return &RepairTicket{
		TaskID: task.TaskID, ProjectID: projectID, RevisionID: revID,
		OccurrenceID: occurrenceID, Title: title, FilePath: filePath,
		EvidenceLevel: evidence, PatchArtID: patchArtID, VerifiedExecID: payload.VerifiedExecID,
		PatchedHashes: payload.PatchedHashes, WorktreePath: lease.WorktreePath,
	}, nil
}

// SubmitRepairForVerification 将 fixing 状态的修复单推进至 verifying。
func SubmitRepairForVerification(ctx context.Context, db *store.DB, projectID, occurrenceID, actor, reason string) error {
	return DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "verifying",
		Actor: actor, Reason: reason,
	})
}

// AcceptRepair 完全由 Go 核验补丁原件绑定关系、全部涉及文件的 apply_hunks 审批覆盖与磁盘真实 SHA-256。
func AcceptRepair(ctx context.Context, db *store.DB, projectID, occurrenceID, actor, reason string) error {
	return DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "resolved",
		Actor: actor, Reason: reason,
	})
}
