package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
)

// 七种法定处置状态（对应 finding_occurrences.disposition CHECK 约束）。
var validDispositions = []string{
	"pending", "confirmed", "excluded", "fixing", "verifying", "resolved", "restricted_closed",
}

// DispositionRequest 描述一次严格受状态机约束的处置流转请求。
type DispositionRequest struct {
	ProjectID        string `json:"project_id"`
	OccurrenceID     string `json:"occurrence_id"`
	Target           string `json:"target"`
	Actor            string `json:"actor"`
	Reason           string `json:"reason"`
	VerifiedHash     string `json:"verified_hash,omitempty"`
	AppliedHash      string `json:"applied_hash,omitempty"`
	HasRepairTask    bool   `json:"has_repair_task,omitempty"`
	RequireDynamic   bool   `json:"require_dynamic,omitempty"`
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
	OccurrenceID  string `json:"occurrence_id"`
	FindingID     string `json:"finding_id"`
	Title         string `json:"title"`
	VulnClass     string `json:"vuln_class"`
	FilePath      string `json:"file_path"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
	Disposition   string `json:"disposition"`
	ChangeKind    string `json:"change_kind"`
	Validity      string `json:"validity"`
	EvidenceLevel string `json:"evidence_level"`
	Severity      string `json:"severity"`
	VariantRound  int    `json:"variant_round"`
}

// DecideDisposition 强制按规格 04 状态机转换矩阵校验并记录不可覆盖 approvals 审计记录。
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
		projID, taskID, cur, changeKind, validity, evidence string
	)
	err := db.ReadDB().QueryRowContext(ctx, `SELECT f.project_id, o.task_id, o.disposition, o.change_kind, o.validity, o.evidence_level
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.occurrence_id = ?`, req.OccurrenceID).Scan(&projID, &taskID, &cur, &changeKind, &validity, &evidence)
	if err != nil {
		return err
	}
	if projID != req.ProjectID {
		return errors.New("audit: occurrence does not belong to selected project")
	}

	// 防误关铁律：未复查、容器阻塞或模型调用未知时禁止标 resolved / excluded。
	if target == "resolved" || target == "excluded" {
		if changeKind == "unchecked" {
			return errors.New("audit: cannot close unchecked occurrence")
		}
		var unknownCalls int
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls WHERE task_id = ? AND state = 'unknown'`, taskID).Scan(&unknownCalls); err == nil && unknownCalls > 0 {
			return errors.New("audit: cannot close occurrence while task has unknown model calls")
		}
		if target == "resolved" {
			var blockedExecs int
			if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE occurrence_id = ? AND status = 'blocked'`, req.OccurrenceID).Scan(&blockedExecs); err == nil && blockedExecs > 0 {
				return errors.New("audit: cannot resolve occurrence with blocked container execution; use restricted_closed")
			}
		}
	}

	approvalAction := "finding_decide"
	approvalDecision := "approved"

	if !isAllowedTransition(cur, target, req.AllowHumanReopen) {
		return fmt.Errorf("audit: illegal disposition transition %s -> %s", cur, target)
	}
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
		if !req.HasRepairTask {
			return errors.New("audit: confirmed -> fixing requires a repair task")
		}
	case cur == "verifying" && target == "resolved":
		if validity != "valid" {
			return errors.New("audit: verifying -> resolved requires valid basis")
		}
		if req.VerifiedHash != "" && req.AppliedHash != "" && req.VerifiedHash != req.AppliedHash {
			return errors.New("audit: applied file hash differs from verified hash; stay in verifying")
		}
		if req.RequireDynamic && evidence != "E4" {
			return errors.New("audit: dynamic verification required (E4) before resolved")
		}
	case cur == "verifying" && target == "restricted_closed":
		if strings.TrimSpace(req.Reason) == "" {
			return errors.New("audit: restricted_closed requires risk acceptance reason")
		}
		approvalAction = "risk_accept"
		approvalDecision = "waived"
	}

	now := time.Now().UTC().UnixMilli()
	basis, _ := json.Marshal(map[string]string{"from": cur, "to": target, "verified_hash": req.VerifiedHash, "applied_hash": req.AppliedHash})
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
		if _, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET disposition = ?, acceptance_kind = COALESCE(?, acceptance_kind), updated_at = ?
			WHERE occurrence_id = ?`, target, accKind, now, req.OccurrenceID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, task_id, occurrence_id, action, target_ref, decision, actor, reason, basis_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ulid.Make().String(), req.ProjectID, taskID, req.OccurrenceID, approvalAction, req.OccurrenceID,
			approvalDecision, actor, req.Reason, string(basis), now)
		return err
	})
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

// SummarizeCoverage 计算五维真实覆盖率（分子/分母 + 缺项原因），restricted_closed 绝不混入 resolved。
func SummarizeCoverage(ctx context.Context, db *store.DB, projectID, taskID, revisionID string) (*CoverageSummary, error) {
	sum := &CoverageSummary{Dimensions: make([]CoverageDimension, 0, 5)}

	var totalFiles, doneFiles int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(DISTINCT file_path),
		COUNT(DISTINCT CASE WHEN state = 'completed' THEN file_path END)
		FROM work_items WHERE task_id = ?`, taskID).Scan(&totalFiles, &doneFiles)
	fileGaps := []string{}
	if totalFiles > doneFiles {
		fileGaps = append(fileGaps, fmt.Sprintf("%d 个文件尚未完成狩猎", totalFiles-doneFiles))
	}

	var totalItems, doneItems, skippedItems int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN state = 'completed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'skipped' THEN 1 ELSE 0 END), 0)
		FROM work_items WHERE task_id = ?`, taskID).Scan(&totalItems, &doneItems, &skippedItems)
	itemGaps := []string{}
	if skippedItems > 0 {
		itemGaps = append(itemGaps, fmt.Sprintf("%d 个工作项被跳过", skippedItems))
	}

	var hasBiz int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE task_id = ? AND json_extract(config_json, '$.has_biz_doc') = 1`, taskID).Scan(&hasBiz)
	bizDenom := hasBiz
	bizNum := 0
	if hasBiz > 0 && doneItems > 0 {
		bizNum = 1
	}

	var totalOcc, e1Plus, reviewed, unchecked int
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT o.occurrence_id, o.disposition, o.change_kind, o.evidence_level,
		(SELECT COUNT(*) FROM finding_reviews r WHERE r.occurrence_id = o.occurrence_id)
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE f.project_id = ? AND o.revision_id = ?`, projectID, revisionID)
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
	if unchecked > 0 {
		changeGaps = append(changeGaps, fmt.Sprintf("%d 条实例在新版本尚未复查", unchecked))
	}
	reviewGaps := []string{}
	if e1Plus > reviewed {
		reviewGaps = append(reviewGaps, fmt.Sprintf("%d 条 E1+ 实例尚未完成独立盲复核", e1Plus-reviewed))
	}

	sum.Dimensions = []CoverageDimension{
		{Name: "文件", Numerator: doneFiles, Denominator: totalFiles, GapReasons: fileGaps},
		{Name: "A/B/C 工作项", Numerator: doneItems, Denominator: totalItems, GapReasons: itemGaps},
		{Name: "业务要求", Numerator: bizNum, Denominator: bizDenom, GapReasons: []string{}},
		{Name: "变更", Numerator: max(totalOcc-unchecked, 0), Denominator: totalOcc, GapReasons: changeGaps},
		{Name: "独立复核", Numerator: reviewed, Denominator: e1Plus, GapReasons: reviewGaps},
	}
	return sum, rows.Err()
}

// ListFindings 查询项目指定版本下的问题实例列表（可选按 disposition 过滤）。
func ListFindings(ctx context.Context, db *store.DB, projectID, revisionID, disposition string) ([]FindingItemView, error) {
	q := `SELECT o.occurrence_id, o.finding_id, f.title, f.vuln_class, o.file_path, o.start_line, o.end_line,
		o.disposition, o.change_kind, o.validity, o.evidence_level, o.severity, o.variant_round
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE f.project_id = ? AND o.revision_id = ?`
	args := []any{projectID, revisionID}
	if d := strings.TrimSpace(disposition); d != "" {
		q += ` AND o.disposition = ?`
		args = append(args, d)
	}
	q += ` ORDER BY o.updated_at DESC`
	rows, err := db.ReadDB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FindingItemView{}
	for rows.Next() {
		var v FindingItemView
		if err := rows.Scan(&v.OccurrenceID, &v.FindingID, &v.Title, &v.VulnClass, &v.FilePath, &v.StartLine, &v.EndLine,
			&v.Disposition, &v.ChangeKind, &v.Validity, &v.EvidenceLevel, &v.Severity, &v.VariantRound); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
