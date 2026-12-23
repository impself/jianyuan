package audit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// 七种法定处置状态（对应 finding_occurrences.disposition CHECK 约束）。
var validDispositions = []string{
	"pending", "confirmed", "excluded", "fixing", "verifying", "resolved", "restricted_closed",
}

// DispositionRequest 仅接收人工决策意图；维修任务存在性、审批、验证哈希与动态要求均由 Go 独立查库核验。
type DispositionRequest struct {
	ProjectID        string `json:"project_id"`
	OccurrenceID     string `json:"occurrence_id"`
	Target           string `json:"target"`
	Actor            string `json:"actor"`
	Reason           string `json:"reason"`
	AllowHumanReopen bool   `json:"allow_human_reopen,omitempty"`
}

// CoverageDimension 表示单一维度的真实「分子/分母 + 缺项原因」。
type CoverageDimension struct {
	Name        string   `json:"name"`
	Numerator   int      `json:"numerator"`
	Denominator int      `json:"denominator"`
	GapReasons  []string `json:"gap_reasons"`
}

// CoverageSummary 汇总五维真实覆盖及单列统计的问题处置计数（restricted_closed 绝不混入 resolved）。
type CoverageSummary struct {
	Dimensions       []CoverageDimension `json:"dimensions"`
	TotalOccurrences int                 `json:"total_occurrences"`
	Pending          int                 `json:"pending"`
	Confirmed        int                 `json:"confirmed"`
	Excluded         int                 `json:"excluded"`
	Fixing           int                 `json:"fixing"`
	Verifying        int                 `json:"verifying"`
	Resolved         int                 `json:"resolved"`
	RestrictedClosed int                 `json:"restricted_closed"`
}

// FindingItemView 供前端 FindingsBoard 展示问题列表。
type FindingItemView struct {
	OccurrenceID     string `json:"occurrence_id"`
	FindingID        string `json:"finding_id"`
	TaskID           string `json:"task_id"`
	RevisionID       string `json:"revision_id"`
	Title            string `json:"title"`
	VulnClass        string `json:"vuln_class"`
	FilePath         string `json:"file_path"`
	StartLine        int    `json:"start_line"`
	EndLine          int    `json:"end_line"`
	Disposition      string `json:"disposition"`
	ChangeKind       string `json:"change_kind"`
	Validity         string `json:"validity"`
	EvidenceLevel    string `json:"evidence_level"`
	Severity         string `json:"severity"`
	VariantRound     int    `json:"variant_round"`
	LatestPatchArtID string `json:"latest_patch_art_id,omitempty"`
}

// DecideDisposition 强制按规格 04 状态机转换矩阵校验，全部关键前提均由 Go 从 SQLite 与工作区真实文件读取。
func DecideDisposition(ctx context.Context, db *store.DB, req DispositionRequest) error {
	target := strings.TrimSpace(req.Target)
	if !slices.Contains(validDispositions, target) {
		return fmt.Errorf("audit: invalid disposition %q", target)
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		return errors.New("audit: actor is required")
	}

	var (
		projID, taskID, filePath, cur, changeKind, validity, evidence string
	)
	err := db.ReadDB().QueryRowContext(ctx, `SELECT f.project_id, o.task_id, o.file_path, o.disposition, o.change_kind, o.validity, o.evidence_level
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.occurrence_id = ?`, req.OccurrenceID).Scan(&projID, &taskID, &filePath, &cur, &changeKind, &validity, &evidence)
	if err != nil {
		return err
	}
	if projID != req.ProjectID {
		return errors.New("audit: occurrence does not belong to selected project")
	}
	if !isAllowedTransition(cur, target, req.AllowHumanReopen) {
		return fmt.Errorf("audit: illegal disposition transition %s -> %s", cur, target)
	}

	// 防误关铁律：未复查、容器阻塞或模型调用未知时禁止标 resolved / excluded。
	if target == "resolved" || target == "excluded" {
		if changeKind == "unchecked" {
			return errors.New("audit: cannot close unchecked occurrence")
		}
		unknownCalls, err := countUnresolvedUnknownCallsByTask(ctx, db, taskID)
		if err != nil {
			return fmt.Errorf("audit: check unknown model calls: %w", err)
		}
		if unknownCalls > 0 {
			return errors.New("audit: cannot close occurrence while task has unknown model calls")
		}
	}

	approvalAction := "finding_decide"
	approvalDecision := "approved"
	basis := map[string]string{"from": cur, "to": target}

	switch {
	case cur == "pending" && target == "confirmed":
		if validity != "valid" || !isEvidenceAtLeast(evidence, "E2") {
			return fmt.Errorf("audit: confirm requires valid basis and evidence>=E2 (got validity=%s evidence=%s)", validity, evidence)
		}
	case cur == "pending" && target == "excluded":
		if strings.TrimSpace(req.Reason) == "" {
			return errors.New("audit: exclusion reason is required")
		}
		approvalDecision = "rejected"
	case cur == "confirmed" && target == "fixing":
		// 强制查库确认确实存在关联此问题的非取消 repair 任务。
		var repairCount int
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks
			WHERE project_id = ? AND kind = 'repair' AND state NOT IN ('cancelled','failed')
			AND json_extract(config_json, '$.occurrence_id') = ?`, projID, req.OccurrenceID).Scan(&repairCount); err != nil || repairCount == 0 {
			return errors.New("audit: confirmed -> fixing requires an active repair task in database")
		}
	case cur == "verifying" && target == "resolved":
		if validity != "valid" {
			return errors.New("audit: verifying -> resolved requires valid basis")
		}
		verifiedHashes, appliedHashes, verifiedExecID, err := verifyRepairEvidenceFromDBAndDisk(ctx, db, projID, req.OccurrenceID)
		if err != nil {
			return err
		}
		// 仅拦截在当前有效验证通过之后又出现的 blocked 记录；保留历史曾因缺材料留下的旧 blocked 日志。查询出错即拒绝（fail-closed）。
		var passedAt int64
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(ended_at, started_at) FROM executions WHERE execution_id = ?`, verifiedExecID).Scan(&passedAt); err != nil {
			return fmt.Errorf("audit: read verified execution timestamp: %w", err)
		}
		var newerBlocked int
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM executions
			WHERE occurrence_id = ? AND status = 'blocked' AND started_at > ?`, req.OccurrenceID, passedAt).Scan(&newerBlocked); err != nil {
			return fmt.Errorf("audit: check newer blocked executions: %w", err)
		}
		if newerBlocked > 0 {
			return errors.New("audit: cannot resolve occurrence with blocked container execution newer than verified proof; use restricted_closed")
		}
		basis["verified_exec_id"] = verifiedExecID
		vRaw, _ := json.Marshal(verifiedHashes)
		aRaw, _ := json.Marshal(appliedHashes)
		basis["verified_hashes"] = string(vRaw)
		basis["applied_hashes"] = string(aRaw)
	case cur == "verifying" && target == "restricted_closed":
		if strings.TrimSpace(req.Reason) == "" {
			return errors.New("audit: restricted_closed requires risk acceptance reason")
		}
		approvalAction = "risk_accept"
		approvalDecision = "waived"
	}

	now := time.Now().UTC().UnixMilli()
	basisRaw, _ := json.Marshal(basis)
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		var accKind any
		switch target {
		case "restricted_closed":
			accKind = "risk_accepted"
		case "resolved":
			if evidence == "E4" || evidence == "E3" {
				accKind = "runtime"
			} else {
				accKind = "static"
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET disposition = ?, acceptance_kind = COALESCE(?, acceptance_kind), updated_at = ?
			WHERE occurrence_id = ? AND disposition = ?`, target, accKind, now, req.OccurrenceID, cur)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return fmt.Errorf("audit: disposition changed concurrently for occurrence %s", req.OccurrenceID)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, task_id, occurrence_id, action, target_ref, decision, actor, reason, basis_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ulid.Make().String(), req.ProjectID, taskID, req.OccurrenceID, approvalAction, req.OccurrenceID,
			approvalDecision, actor, req.Reason, string(basisRaw), now)
		return err
	})
}

// verifyRepairEvidenceFromDBAndDisk 独立核验：关联未取消 repair 任务、补丁原件项目/版本/问题归属、
// 通过的 regression_after_patch 执行记录、apply_hunks 审批覆盖完整文件集、以及磁盘上每个涉及文件的真实 SHA-256。
func verifyRepairEvidenceFromDBAndDisk(ctx context.Context, db *store.DB, projectID, occurrenceID string) (map[string]string, map[string]string, string, error) {
	var repairTaskID, revID, cfgRaw string
	err := db.ReadDB().QueryRowContext(ctx, `SELECT task_id, revision_id, config_json FROM tasks
		WHERE project_id = ? AND kind = 'repair' AND state NOT IN ('cancelled','failed')
		AND json_extract(config_json, '$.occurrence_id') = ?
		ORDER BY created_at DESC LIMIT 1`, projectID, occurrenceID).Scan(&repairTaskID, &revID, &cfgRaw)
	if err != nil {
		return nil, nil, "", errors.New("audit: cannot resolve without an associated repair task")
	}
	var cfg struct {
		PatchArtID     string            `json:"patch_art_id"`
		VerifiedExecID string            `json:"verified_exec_id"`
		PatchedHashes  map[string]string `json:"patched_hashes"`
	}
	_ = json.Unmarshal([]byte(cfgRaw), &cfg)
	payload, err := loadAndVerifyPatchArtifact(ctx, db, cfg.PatchArtID, projectID, revID, occurrenceID)
	if err != nil {
		return nil, nil, "", fmt.Errorf("audit: invalid repair patch evidence: %w", err)
	}
	if cfg.VerifiedExecID != "" && cfg.VerifiedExecID != payload.VerifiedExecID {
		return nil, nil, "", errors.New("audit: repair verified_exec_id does not match patch artifact")
	}

	// 读取全部已批准 apply_hunks 记录的 applied_files，确保多文件补丁没有只应用其中一部分。
	appliedSet := map[string]bool{}
	aRows, err := db.ReadDB().QueryContext(ctx, `SELECT basis_json FROM approvals
		WHERE project_id = ? AND task_id = ? AND action = 'apply_hunks' AND decision = 'approved'`,
		projectID, repairTaskID)
	if err != nil {
		return nil, nil, "", err
	}
	approvalCount := 0
	for aRows.Next() {
		var basisRaw string
		if aRows.Scan(&basisRaw) == nil {
			approvalCount++
			var ab struct {
				AppliedFiles []string `json:"applied_files"`
				DeletedFiles []string `json:"deleted_files"`
			}
			if json.Unmarshal([]byte(basisRaw), &ab) == nil {
				for _, f := range ab.AppliedFiles {
					appliedSet[normPath(f)] = true
				}
				for _, f := range ab.DeletedFiles {
					appliedSet[normPath(f)] = true
				}
			}
		}
	}
	if err := errors.Join(aRows.Err(), aRows.Close()); err != nil {
		return nil, nil, "", err
	}
	if approvalCount == 0 {
		return nil, nil, "", errors.New("audit: cannot resolve before repair worktree hunks are approved and applied")
	}

	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, nil, "", err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, nil, "", err
	}

	verifiedHashes := map[string]string{}
	appliedHashes := map[string]string{}
	paths := make([]string, 0, len(payload.PatchedHashes))
	for p := range payload.PatchedHashes {
		paths = append(paths, normPath(p))
	}
	slices.Sort(paths)
	for _, p := range paths {
		want := payload.PatchedHashes[p]
		verifiedHashes[p] = want
		if !appliedSet[p] {
			return verifiedHashes, appliedHashes, payload.VerifiedExecID, fmt.Errorf("audit: patch partially applied (missing approved file %s); re-verify final code", p)
		}
		diskData, rErr := workspace.ReadAllowedFile(scope, p, 2<<20)
		if rErr != nil {
			return verifiedHashes, appliedHashes, payload.VerifiedExecID, fmt.Errorf("audit: read applied file %s from disk: %w", p, rErr)
		}
		got := "sha256:" + hex.EncodeToString(sha256Bytes(diskData))
		appliedHashes[p] = got
		if got != want {
			return verifiedHashes, appliedHashes, payload.VerifiedExecID, fmt.Errorf("audit: disk file %s hash %s != verified hash %s; remain verifying", p, got, want)
		}
	}
	return verifiedHashes, appliedHashes, payload.VerifiedExecID, nil
}

func sha256Bytes(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func sha256Text(s string) string {
	return "sha256:" + hex.EncodeToString(sha256Bytes([]byte(s)))
}

func isAllowedTransition(from, to string, allowReopen bool) bool {
	if from == to {
		return false
	}
	if allowReopen && to == "pending" && (from == "excluded" || from == "resolved" || from == "restricted_closed") {
		return true
	}
	switch from {
	case "pending":
		return to == "confirmed" || to == "excluded"
	case "confirmed":
		return to == "fixing"
	case "fixing":
		return to == "verifying" || to == "confirmed"
	case "verifying":
		return to == "resolved" || to == "restricted_closed" || to == "fixing"
	default:
		return false
	}
}

// MarkUncheckedOnRevision 在新版本产生后，将本项目内仍为 pending/confirmed 且所属文件已变更或删除的旧实例
// 标记为 change_kind='unchecked'、validity='needs_recheck'（不触碰 fixing/verifying 修复中实例或终态记录）。
func MarkUncheckedOnRevision(ctx context.Context, db *store.DB, projectID, newRevisionID string) (int, error) {
	rev, err := db.GetRevision(ctx, newRevisionID)
	if err != nil {
		return 0, err
	}
	if rev.ProjectID != projectID {
		return 0, fmt.Errorf("audit: revision %s does not belong to project %s", newRevisionID, projectID)
	}
	manifest, err := workspace.ReadManifest(ctx, db, rev)
	if err != nil {
		return 0, err
	}
	hashes := make(map[string]string, len(manifest))
	for _, f := range manifest {
		hashes[normPath(f.Path)] = f.SHA256
	}

	rows, err := db.ReadDB().QueryContext(ctx, `SELECT o.occurrence_id, o.file_path, o.file_hash
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE f.project_id = ? AND o.revision_id != ?
		AND o.disposition IN ('pending', 'confirmed')
		AND o.change_kind != 'unchecked'`, projectID, newRevisionID)
	if err != nil {
		return 0, err
	}
	var staleIDs []string
	for rows.Next() {
		var occID, filePath, oldHash string
		if err := rows.Scan(&occID, &filePath, &oldHash); err != nil {
			return 0, errors.Join(err, rows.Close())
		}
		if newHash, ok := hashes[normPath(filePath)]; !ok || newHash != oldHash {
			staleIDs = append(staleIDs, occID)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	if len(staleIDs) == 0 {
		return 0, nil
	}
	now := time.Now().UTC().UnixMilli()
	updated := 0
	err = db.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range staleIDs {
			res, uErr := tx.ExecContext(ctx, `UPDATE finding_occurrences
				SET change_kind = 'unchecked', validity = 'needs_recheck', updated_at = ?
				WHERE occurrence_id = ? AND disposition IN ('pending', 'confirmed') AND change_kind != 'unchecked'`,
				now, id)
			if uErr != nil {
				return uErr
			}
			n, rErr := res.RowsAffected()
			if rErr != nil {
				return rErr
			}
			updated += int(n)
		}
		return nil
	})
	return updated, err
}

// SummarizeCoverage 校验项目/任务/版本归属并按真实分母计算五维覆盖率（同文件所有切片完成才计 1 文件）。
func SummarizeCoverage(ctx context.Context, db *store.DB, projectID, taskID, revisionID string) (*CoverageSummary, error) {
	var tProj, tRev, tCfg string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT project_id, revision_id, config_json FROM tasks
		WHERE task_id = ? AND session_id IS NULL`, taskID).Scan(&tProj, &tRev, &tCfg); err != nil {
		return nil, err
	}
	if tProj != projectID || tRev != revisionID {
		return nil, errors.New("audit: task does not belong to selected project and revision")
	}
	sum := &CoverageSummary{Dimensions: make([]CoverageDimension, 0, 5)}

	// 文件维度：该文件全部 work_items 都为 completed 才算 1 个已覆盖文件（8 切片完成 1 项 -> 0/1）。
	fRows, err := db.ReadDB().QueryContext(ctx, `SELECT file_path, COUNT(*),
		COALESCE(SUM(CASE WHEN state = 'completed' THEN 1 ELSE 0 END), 0)
		FROM work_items WHERE task_id = ? GROUP BY file_path`, taskID)
	if err != nil {
		return nil, err
	}
	totalFiles, doneFiles := 0, 0
	for fRows.Next() {
		var fp string
		var tot, done int
		if fRows.Scan(&fp, &tot, &done) == nil {
			totalFiles++
			if tot > 0 && done == tot {
				doneFiles++
			}
		}
	}
	_ = fRows.Close()
	fileGaps := []string{}
	if totalFiles > doneFiles {
		fileGaps = append(fileGaps, fmt.Sprintf("%d 个文件存在未完成或跳过切片", totalFiles-doneFiles))
	}

	var totalItems, doneItems, skippedItems, stoppedEarlyItems int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN state = 'completed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'skipped' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'completed' AND COALESCE(skip_reason,'') LIKE 'stopped:%' THEN 1 ELSE 0 END), 0)
		FROM work_items WHERE task_id = ?`, taskID).Scan(&totalItems, &doneItems, &skippedItems, &stoppedEarlyItems)
	itemGaps := []string{}
	if skippedItems > 0 {
		itemGaps = append(itemGaps, fmt.Sprintf("%d 个工作项被跳过", skippedItems))
	}
	if totalItems > doneItems+skippedItems {
		itemGaps = append(itemGaps, fmt.Sprintf("%d 个工作项未完成", totalItems-doneItems-skippedItems))
	}
	if stoppedEarlyItems > 0 {
		itemGaps = append(itemGaps, fmt.Sprintf("%d 个工作项因步数或空转提前停止（非充分完成）", stoppedEarlyItems))
	}

	var cfg struct {
		HasBizDoc               bool     `json:"has_biz_doc"`
		ChangedFiles            []string `json:"changed_files"`
		UncheckableChangedFiles []string `json:"uncheckable_changed_files"`
		HeadMismatch            string   `json:"head_mismatch"`
	}
	_ = json.Unmarshal([]byte(tCfg), &cfg)
	bizDenom, bizNum := 0, 0
	bizGaps := []string{}
	if cfg.HasBizDoc {
		bizDenom = 1
		if totalFiles > 0 && doneFiles == totalFiles {
			bizNum = 1
		} else {
			bizGaps = append(bizGaps, "业务覆盖所需文件尚未全部完成")
		}
	}

	// 变更分母使用原始变更清单（包含已删除或无法检查的文件，严禁从 work_items 反推造成假 1/1）。
	changeDenom, changeNum := len(cfg.ChangedFiles), 0
	var uncheckable []string
	uncheckableSet := map[string]bool{}
	for _, uf := range cfg.UncheckableChangedFiles {
		uncheckableSet[uf] = true
		uncheckable = append(uncheckable, uf)
	}
	for _, cf := range cfg.ChangedFiles {
		if uncheckableSet[cf] {
			continue
		}
		var tot, done int
		_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN state = 'completed' THEN 1 ELSE 0 END), 0)
			FROM work_items WHERE task_id = ? AND file_path = ?`, taskID, cf).Scan(&tot, &done)
		if tot > 0 && done == tot {
			changeNum++
		}
	}

	// 独立复核与状态计数严格限定当前 task_id（不混入同版本其他任务）。
	var totalOcc, e1Plus, reviewed, unchecked int
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT o.occurrence_id, o.disposition, o.change_kind, o.evidence_level,
		(SELECT COUNT(*) FROM finding_reviews r WHERE r.occurrence_id = o.occurrence_id)
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE f.project_id = ? AND o.task_id = ? AND o.revision_id = ?`, projectID, taskID, revisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, disp, ck, ev string
		var rcnt int
		if err := rows.Scan(&id, &disp, &ck, &ev, &rcnt); err != nil {
			return nil, err
		}
		totalOcc++
		if isEvidenceAtLeast(ev, "E1") {
			e1Plus++
		}
		if rcnt > 0 {
			reviewed++
		}
		if ck == "unchecked" {
			unchecked++
		}
		switch disp {
		case "pending":
			sum.Pending++
		case "confirmed":
			sum.Confirmed++
		case "excluded":
			sum.Excluded++
		case "fixing":
			sum.Fixing++
		case "verifying":
			sum.Verifying++
		case "resolved":
			sum.Resolved++
		case "restricted_closed":
			sum.RestrictedClosed++
		}
	}
	sum.TotalOccurrences = totalOcc

	changeGaps := []string{}
	if changeDenom == 0 {
		changeDenom = totalOcc
		changeNum = max(totalOcc-unchecked, 0)
	}
	if len(uncheckable) > 0 {
		changeGaps = append(changeGaps, fmt.Sprintf("含 %d 个已删除或无法检查的变更文件：%s", len(uncheckable), strings.Join(uncheckable, ", ")))
	}
	if cfg.HeadMismatch != "" {
		changeGaps = append(changeGaps, cfg.HeadMismatch)
	}
	if changeDenom > changeNum {
		changeGaps = append(changeGaps, fmt.Sprintf("%d 个变更单元尚未完成复核", changeDenom-changeNum))
	}
	reviewGaps := []string{}
	if e1Plus > reviewed {
		reviewGaps = append(reviewGaps, fmt.Sprintf("%d 条 E1+ 实例尚未完成独立盲复核", e1Plus-reviewed))
	}

	sum.Dimensions = []CoverageDimension{
		{Name: "文件", Numerator: doneFiles, Denominator: totalFiles, GapReasons: fileGaps},
		{Name: "A/B/C 工作项", Numerator: doneItems, Denominator: totalItems, GapReasons: itemGaps},
		{Name: "业务要求", Numerator: bizNum, Denominator: bizDenom, GapReasons: bizGaps},
		{Name: "变更", Numerator: changeNum, Denominator: changeDenom, GapReasons: changeGaps},
		{Name: "独立复核", Numerator: reviewed, Denominator: e1Plus, GapReasons: reviewGaps},
	}
	return sum, rows.Err()
}

// ListFindings 查询项目指定版本下的问题实例列表（可选按 disposition 过滤），并附带所属 task_id/revision_id 及最新通过补丁 ID。
func ListFindings(ctx context.Context, db *store.DB, projectID, revisionID, disposition string) ([]FindingItemView, error) {
	q := `SELECT o.occurrence_id, o.finding_id, o.task_id, o.revision_id, f.title, f.vuln_class, o.file_path, o.start_line, o.end_line,
		o.disposition, o.change_kind, o.validity, o.evidence_level, o.severity, o.variant_round
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE f.project_id = ? AND o.revision_id = ?`
	args := []any{projectID, revisionID}
	if d := strings.TrimSpace(disposition); d != "" {
		q += ` AND o.disposition = ?`
		args = append(args, d)
	}
	q += ` ORDER BY o.updated_at DESC`
	return queryFindingItems(ctx, db, projectID, q, args...)
}

// ListActiveRepairs 跨版本查询当前项目仍处于 fixing/verifying 的修复问题（确保 Coding 应用补丁更新版本后验收入口不消失）。
func ListActiveRepairs(ctx context.Context, db *store.DB, projectID string) ([]FindingItemView, error) {
	q := `SELECT o.occurrence_id, o.finding_id, o.task_id, o.revision_id, f.title, f.vuln_class, o.file_path, o.start_line, o.end_line,
		o.disposition, o.change_kind, o.validity, o.evidence_level, o.severity, o.variant_round
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE f.project_id = ? AND o.disposition IN ('fixing','verifying')
		ORDER BY o.updated_at DESC`
	return queryFindingItems(ctx, db, projectID, q, projectID)
}

func queryFindingItems(ctx context.Context, db *store.DB, projectID, query string, args ...any) ([]FindingItemView, error) {
	rows, err := db.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out := []FindingItemView{}
	for rows.Next() {
		var v FindingItemView
		if err := rows.Scan(&v.OccurrenceID, &v.FindingID, &v.TaskID, &v.RevisionID, &v.Title, &v.VulnClass, &v.FilePath, &v.StartLine, &v.EndLine,
			&v.Disposition, &v.ChangeKind, &v.Validity, &v.EvidenceLevel, &v.Severity, &v.VariantRound); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, v)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	targets := map[string]string{}
	for i := range out {
		if isEvidenceAtLeast(out[i].EvidenceLevel, "E4") {
			targets[out[i].OccurrenceID] = out[i].RevisionID
		}
	}
	if len(targets) > 0 {
		latest := FindLatestVerifiedPatchArtIDs(ctx, db, projectID, targets)
		for i := range out {
			if artID, ok := latest[out[i].OccurrenceID]; ok {
				out[i].LatestPatchArtID = artID
			}
		}
	}
	return out, nil
}
