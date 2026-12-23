package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// BlindReviewPackage 是落盘存证（finding_reviews.package_art_id）的严格中性盲复核材料包。
// 绝不包含 Hunter 的 Reasoning、Confidence、Severity、ExploitIdea、历史处置或其他 Verifier 意见。
type BlindReviewPackage struct {
	FindingID     string   `json:"finding_id"`
	OccurrenceID  string   `json:"occurrence_id"`
	RevisionID    string   `json:"revision_id"`
	FilePath      string   `json:"file_path"`
	FileHash      string   `json:"file_hash"`
	StartLine     int      `json:"start_line"`
	EndLine       int      `json:"end_line"`
	SymbolRef     string   `json:"symbol_ref,omitempty"`
	VulnClass     string   `json:"vuln_class"`
	ClaimedPath   []string `json:"claimed_path,omitempty"`
	Preconditions string   `json:"preconditions,omitempty"`
	CodeSlice     string   `json:"code_slice"`
}

// VerifierVerdict 表示对抗盲复核模型返回的结构化证伪结论。
type VerifierVerdict struct {
	Verdict        string   `json:"verdict"` // support | reject | insufficient
	SupportingRefs []string `json:"supporting_refs,omitempty"`
	CounterEvid    []string `json:"counter_evidence,omitempty"`
	MissingInfo    []string `json:"missing_info,omitempty"`
}

// VerifierFunc 执行独立对抗盲复核并返回结论与实际模型名。
type VerifierFunc func(ctx context.Context, pkg BlindReviewPackage, round int, sessionID string) (VerifierVerdict, string, error)

// BlindReviewRequest 配置一次对抗独立盲复核流程。
type BlindReviewRequest struct {
	OccurrenceID  string
	DataDir       string
	HunterModel   string
	VerifierModel string
	MaxRounds     int // 默认 1；高危或分歧时最多 2
	RunVerifier   VerifierFunc
}

// BlindReviewOutcome 返回全部轮次复核记录 ID、最终证据等级与是否待人工裁决。
type BlindReviewOutcome struct {
	OccurrenceID  string
	ReviewIDs     []string
	PackageArtIDs []string
	EvidenceLevel string
	Disposition   string
	NeedsHuman    bool
	Verdicts      []string
}

// BuildBlindPackage 构造并持久化严格中性的 BlindReviewPackage 原件（零 Hunter 倾向推理）。
func BuildBlindPackage(ctx context.Context, db *store.DB, occurrenceID string) (BlindReviewPackage, string, string, string, error) {
	var (
		findingID, revID, projectID, filePath, fileHash, vulnClass, detailArtID, severity string
		startLine, endLine                                                                int
		symRef                                                                            sql.NullString
	)
	err := db.ReadDB().QueryRowContext(ctx, `SELECT o.finding_id, o.revision_id, f.project_id, o.file_path, o.file_hash,
		o.start_line, o.end_line, o.symbol_ref, f.vuln_class, o.detail_art_id, o.severity
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.occurrence_id = ?`, occurrenceID).Scan(
		&findingID, &revID, &projectID, &filePath, &fileHash, &startLine, &endLine, &symRef, &vulnClass, &detailArtID, &severity,
	)
	if err != nil {
		return BlindReviewPackage{}, "", "", "", err
	}
	rawDetail, _, err := db.ReadArtifact(ctx, detailArtID)
	if err != nil {
		return BlindReviewPackage{}, "", "", "", err
	}
	var det occurrenceDetail
	if err := json.Unmarshal(rawDetail, &det); err != nil {
		return BlindReviewPackage{}, "", "", "", err
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return BlindReviewPackage{}, "", "", "", err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return BlindReviewPackage{}, "", "", "", err
	}
	data, err := workspace.ReadAllowedFile(scope.WithRevisionFiles(map[string]string{filePath: fileHash}), filePath, 2<<20)
	if err != nil {
		return BlindReviewPackage{}, "", "", "", err
	}
	// 上下各扩 5 行中性上下文供 Verifier 自行寻找边界校验/鉴权反证。
	sliceText := sliceLines(string(data), max(startLine-5, 1), endLine+5)
	pkg := BlindReviewPackage{
		FindingID:     findingID,
		OccurrenceID:  occurrenceID,
		RevisionID:    revID,
		FilePath:      filePath,
		FileHash:      fileHash,
		StartLine:     startLine,
		EndLine:       endLine,
		SymbolRef:     symRef.String,
		VulnClass:     vulnClass,
		ClaimedPath:   det.Trace,
		Preconditions: det.Preconditions,
		CodeSlice:     sliceText,
	}
	pkgRaw, err := json.Marshal(pkg)
	if err != nil {
		return BlindReviewPackage{}, "", "", "", err
	}
	art, err := db.PutArtifact(ctx, projectID, "review", pkgRaw, false)
	if err != nil {
		return BlindReviewPackage{}, "", "", "", err
	}
	return pkg, art.ArtifactID, projectID, severity, nil
}

// BlindReviewRoundDetail 是供前端 BlindReviewDrawer 展示的真实复核轮次记录。
type BlindReviewRoundDetail struct {
	Round           int      `json:"round"`
	ModelName       string   `json:"model_name"`
	IsHeterogeneous bool     `json:"is_heterogeneous"`
	Verdict         string   `json:"verdict"`
	SupportingRefs  []string `json:"supporting_refs"`
	CounterEvidence []string `json:"counter_evidence"`
	MissingInfo     []string `json:"missing_info"`
}

// BlindReviewDetail 汇聚真实源码切片、Hunter 中性陈述、多轮盲复核原件与容器补丁判据日志。
type BlindReviewDetail struct {
	OccurrenceID   string                   `json:"occurrence_id"`
	Title          string                   `json:"title"`
	VulnClass      string                   `json:"vuln_class"`
	FilePath       string                   `json:"file_path"`
	StartLine      int                      `json:"start_line"`
	EndLine        int                      `json:"end_line"`
	EvidenceLevel  string                   `json:"evidence_level"`
	Disposition    string                   `json:"disposition"`
	Validity       string                   `json:"validity"`
	ChangeKind     string                   `json:"change_kind"`
	HunterClaim    string                   `json:"hunter_claim"`
	CodeSlice      string                   `json:"code_slice"`
	Reviews        []BlindReviewRoundDetail `json:"reviews"`
	PatchProofLogs []string                 `json:"patch_proof_logs"`
}

// GetBlindReviewDetail 读取真实源码、复核记录与容器日志，杜绝前端渲染空材料。
func GetBlindReviewDetail(ctx context.Context, db *store.DB, projectID, occurrenceID string) (*BlindReviewDetail, error) {
	var (
		ownerID, title, vulnClass, filePath, fileHash, disp, validity, changeKind, evLevel, detailArtID string
		startLine, endLine                                                                              int
	)
	err := db.ReadDB().QueryRowContext(ctx, `SELECT f.project_id, f.title, f.vuln_class, o.file_path, o.file_hash,
		o.start_line, o.end_line, o.disposition, o.validity, o.change_kind, o.evidence_level, o.detail_art_id
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.occurrence_id = ?`, occurrenceID).Scan(
		&ownerID, &title, &vulnClass, &filePath, &fileHash, &startLine, &endLine, &disp, &validity, &changeKind, &evLevel, &detailArtID,
	)
	if err != nil {
		return nil, err
	}
	if ownerID != projectID {
		return nil, errors.New("audit: occurrence does not belong to selected project")
	}
	detail := &BlindReviewDetail{
		OccurrenceID: occurrenceID, Title: title, VulnClass: vulnClass,
		FilePath: filePath, StartLine: startLine, EndLine: endLine,
		EvidenceLevel: evLevel, Disposition: disp, Validity: validity, ChangeKind: changeKind,
		Reviews: []BlindReviewRoundDetail{}, PatchProofLogs: []string{},
	}
	if rawDet, _, dErr := db.ReadArtifact(ctx, detailArtID); dErr == nil {
		var det occurrenceDetail
		if json.Unmarshal(rawDet, &det) == nil {
			detail.HunterClaim = fmt.Sprintf("%s (%s:%d-%d) %s", det.VulnClass, det.FilePath, det.StartLine, det.EndLine, det.Preconditions)
		}
	}
	if project, pErr := db.GetProject(ctx, projectID); pErr == nil {
		if scope, sErr := workspace.ScopeOf(project); sErr == nil {
			if data, rErr := workspace.ReadAllowedFile(scope.WithRevisionFiles(map[string]string{filePath: fileHash}), filePath, 2<<20); rErr == nil {
				detail.CodeSlice = sliceLines(string(data), max(startLine-5, 1), endLine+5)
			}
		}
	}
	rRows, err := db.ReadDB().QueryContext(ctx, `SELECT round, model_name, is_heterogeneous, verdict, evidence_art_id
		FROM finding_reviews WHERE occurrence_id = ? ORDER BY round`, occurrenceID)
	if err != nil {
		return nil, err
	}
	for rRows.Next() {
		var rv BlindReviewRoundDetail
		var hetero int
		var evArtID string
		if err := rRows.Scan(&rv.Round, &rv.ModelName, &hetero, &rv.Verdict, &evArtID); err != nil {
			_ = rRows.Close()
			return nil, err
		}
		rv.IsHeterogeneous = hetero != 0
		rv.SupportingRefs, rv.CounterEvidence, rv.MissingInfo = []string{}, []string{}, []string{}
		if evRaw, _, eErr := db.ReadArtifact(ctx, evArtID); eErr == nil {
			var parsed VerifierVerdict
			if json.Unmarshal(evRaw, &parsed) == nil {
				if parsed.SupportingRefs != nil {
					rv.SupportingRefs = parsed.SupportingRefs
				}
				if parsed.CounterEvid != nil {
					rv.CounterEvidence = parsed.CounterEvid
				}
				if parsed.MissingInfo != nil {
					rv.MissingInfo = parsed.MissingInfo
				}
			}
		}
		detail.Reviews = append(detail.Reviews, rv)
	}
	if err := errors.Join(rRows.Err(), rRows.Close()); err != nil {
		return nil, err
	}
	eRows, err := db.ReadDB().QueryContext(ctx, `SELECT kind, status, COALESCE(build_art_hash,''), COALESCE(output_art_id,''), COALESCE(reason,'')
		FROM executions WHERE occurrence_id = ? ORDER BY started_at`, occurrenceID)
	if err == nil {
		for eRows.Next() {
			var kind, st, hash, outID, reason string
			if eRows.Scan(&kind, &st, &hash, &outID, &reason) == nil {
				line := fmt.Sprintf("[%s] status=%s", kind, st)
				if hash != "" {
					line += " build=" + hash
				}
				if reason != "" {
					line += " reason=" + reason
				}
				if outID != "" {
					if raw, _, lErr := db.ReadArtifact(ctx, outID); lErr == nil && len(raw) > 0 {
						snippet := strings.TrimSpace(string(raw))
						if runes := []rune(snippet); len(runes) > 600 {
							snippet = string(runes[:600]) + "..."
						}
						line += "\n" + snippet
					}
				}
				detail.PatchProofLogs = append(detail.PatchProofLogs, line)
			}
		}
		_ = eRows.Close()
	}
	return detail, nil
}

// RunBlindReview 执行阶段 3 对抗独立盲复核：每轮全新 verifier 会话、不可覆盖写入 finding_reviews；
// 中断续跑时会复用已有轮次与原 package_art_id，仅补跑缺失轮次；两轮分歧保持 pending 待人工裁决。
func RunBlindReview(ctx context.Context, db *store.DB, req BlindReviewRequest) (*BlindReviewOutcome, error) {
	if req.RunVerifier == nil {
		return nil, errors.New("audit: verifier runner is nil")
	}
	maxRounds := req.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 1
	}
	if maxRounds > 2 {
		maxRounds = 2
	}

	var curLevel, curDisp, curValidity, ownerTaskID string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level, disposition, validity, task_id FROM finding_occurrences WHERE occurrence_id = ?`,
		req.OccurrenceID).Scan(&curLevel, &curDisp, &curValidity, &ownerTaskID); err != nil {
		return nil, err
	}
	if curLevel == "E0" || curValidity != "valid" {
		return nil, fmt.Errorf("audit: cannot run blind review on level=%s validity=%s occurrence", curLevel, curValidity)
	}

	// 检查发送前登记但尚未落盘 finding_reviews 的在途复核会话：若存在 unknown/sending 调用严禁重发。
	if pendErr := checkPendingReviewSessionUnknown(ctx, db, ownerTaskID, req.OccurrenceID); pendErr != nil {
		return nil, pendErr
	}

	// 读取已完成轮次以便中断后直接续跑缺失轮次（绝不重复调用第 1 轮或触发 UNIQUE 冲突）。
	type existingRound struct {
		reviewID, pkgArtID, verdict, sessionID string
	}
	existing := map[int]existingRound{}
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT round, review_id, package_art_id, verdict, session_id
		FROM finding_reviews WHERE occurrence_id = ? ORDER BY round`, req.OccurrenceID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r int
		var er existingRound
		if err := rows.Scan(&r, &er.reviewID, &er.pkgArtID, &er.verdict, &er.sessionID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		// 若已有轮次的模型调用存在未处置 unknown 状态，严禁自动重跑，提示人工核实；查询出错亦拒绝（fail-closed）。
		unknown, qErr := countUnresolvedUnknownCallsBySession(ctx, db, er.sessionID)
		if qErr != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("audit: check unknown model calls for blind review round %d: %w", r, qErr)
		}
		if unknown > 0 {
			_ = rows.Close()
			return nil, errors.New("audit: previous blind review round has unknown model call; human inspection required")
		}
		existing[r] = er
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}

	var (
		pkg       BlindReviewPackage
		pkgArtID  string
		projectID string
		severity  string
	)
	if r1, ok := existing[1]; ok && r1.pkgArtID != "" {
		rawPkg, _, pErr := db.ReadArtifact(ctx, r1.pkgArtID)
		if pErr != nil {
			return nil, pErr
		}
		if err := json.Unmarshal(rawPkg, &pkg); err != nil {
			return nil, err
		}
		pkgArtID = r1.pkgArtID
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT f.project_id, o.severity FROM finding_occurrences o
			JOIN findings f ON f.finding_id = o.finding_id WHERE o.occurrence_id = ?`, req.OccurrenceID).Scan(&projectID, &severity); err != nil {
			return nil, err
		}
	} else {
		pkg, pkgArtID, projectID, severity, err = BuildBlindPackage(ctx, db, req.OccurrenceID)
		if err != nil {
			return nil, err
		}
	}
	// 严重/高危默认触发双审策略（最多 2 轮）。
	if severity == "critical" || severity == "high" {
		maxRounds = 2
	}

	outcome := &BlindReviewOutcome{
		OccurrenceID:  req.OccurrenceID,
		EvidenceLevel: curLevel,
		Disposition:   curDisp,
	}
	for round := 1; round <= maxRounds; round++ {
		if prev, ok := existing[round]; ok {
			outcome.ReviewIDs = append(outcome.ReviewIDs, prev.reviewID)
			outcome.PackageArtIDs = append(outcome.PackageArtIDs, prev.pkgArtID)
			outcome.Verdicts = append(outcome.Verdicts, prev.verdict)
			if round == 1 && prev.verdict != "support" && maxRounds < 2 {
				maxRounds = 2
			}
			continue
		}
		sessID := ulid.Make().String()
		sessPath := filepath.Join(req.DataDir, "sessions", sessID+".jsonl")
		if err := os.MkdirAll(filepath.Dir(sessPath), 0o700); err != nil {
			return nil, err
		}
		sess := &store.Session{
			SessionID: sessID, ProjectID: projectID, RevisionID: pkg.RevisionID,
			Mode: "audit", Role: "verifier", PISessionPath: sessPath,
		}
		// 发送模型请求前在同一单写事务内登记待落盘复核会话，防止请求发出后、写入 finding_reviews 前中断导致恢复重发。
		pendingKey := fmt.Sprintf("%s:%d", req.OccurrenceID, round)
		if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
			if err := db.CreateSession(ctx, tx, sess); err != nil {
				return err
			}
			return setPendingReviewTx(ctx, tx, ownerTaskID, pendingKey, sessID)
		}); err != nil {
			return nil, err
		}

		v, modelName, err := req.RunVerifier(ctx, pkg, round, sessID)
		if err != nil {
			return nil, err
		}
		verdict := normalizeVerdict(v.Verdict)
		if modelName == "" {
			modelName = req.VerifierModel
		}
		isHetero := 0
		if req.HunterModel != "" && modelName != "" && req.HunterModel != modelName {
			isHetero = 1
		}
		evRaw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		evArt, err := db.PutArtifact(ctx, projectID, "review", evRaw, false)
		if err != nil {
			return nil, err
		}
		reviewID := ulid.Make().String()
		now := time.Now().UTC().UnixMilli()
		if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO finding_reviews
				(review_id, occurrence_id, round, session_id, model_name, is_heterogeneous, package_art_id, verdict, evidence_art_id, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				reviewID, req.OccurrenceID, round, sessID, modelName, isHetero, pkgArtID, verdict, evArt.ArtifactID, now); err != nil {
				return err
			}
			return setPendingReviewTx(ctx, tx, ownerTaskID, pendingKey, "")
		}); err != nil {
			return nil, err
		}
		outcome.ReviewIDs = append(outcome.ReviewIDs, reviewID)
		outcome.PackageArtIDs = append(outcome.PackageArtIDs, pkgArtID)
		outcome.Verdicts = append(outcome.Verdicts, verdict)

		if round == 1 && verdict != "support" && maxRounds < 2 {
			maxRounds = 2
		}
	}

	allSupport := len(outcome.Verdicts) > 0
	for _, v := range outcome.Verdicts {
		if v != "support" {
			allSupport = false
		}
	}
	if allSupport {
		outcome.EvidenceLevel = "E2"
		if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET evidence_level = 'E2', updated_at = ?
				WHERE occurrence_id = ? AND evidence_level = 'E1' AND validity = 'valid'`,
				time.Now().UTC().UnixMilli(), req.OccurrenceID)
			return err
		}); err != nil {
			return nil, err
		}
	} else {
		outcome.NeedsHuman = true
		outcome.Disposition = "pending"
	}
	return outcome, nil
}

// RecordHumanBlindDecision 在同一单写事务内强制核验项目归属、pending 状态、valid 依据与 evidence>=E1，
// 严禁未经源码核验的 E0 通过人工支持直接晋升 E2。
func RecordHumanBlindDecision(ctx context.Context, db *store.DB, projectID, occurrenceID, actor, decision, reason string) error {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return errors.New("audit: actor is required")
	}
	if decision != "support" && decision != "reject" {
		return fmt.Errorf("audit: invalid human decision %q", decision)
	}
	now := time.Now().UTC().UnixMilli()
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		var ownerID, disp, validity, evLevel string
		if err := tx.QueryRowContext(ctx, `SELECT f.project_id, o.disposition, o.validity, o.evidence_level
			FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
			WHERE o.occurrence_id = ?`, occurrenceID).Scan(&ownerID, &disp, &validity, &evLevel); err != nil {
			return err
		}
		if ownerID != projectID {
			return errors.New("audit: occurrence does not belong to selected project")
		}
		if disp != "pending" {
			return fmt.Errorf("audit: human blind decision requires pending occurrence, got %s", disp)
		}
		if decision == "support" && (validity != "valid" || !isEvidenceAtLeast(evLevel, "E1")) {
			return fmt.Errorf("audit: cannot promote level=%s validity=%s to E2; verify source first", evLevel, validity)
		}
		approvalDecision := "approved"
		if decision == "reject" {
			approvalDecision = "rejected"
		}
		basis, _ := json.Marshal(map[string]string{"decision": decision, "from_level": evLevel, "validity": validity})
		if _, err := tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, occurrence_id, action, target_ref, decision, actor, reason, basis_json, created_at)
			VALUES (?, ?, ?, 'finding_decide', ?, ?, ?, ?, ?, ?)`,
			ulid.Make().String(), projectID, occurrenceID, occurrenceID, approvalDecision, actor, reason, string(basis), now); err != nil {
			return err
		}
		if decision == "support" {
			_, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET evidence_level = CASE WHEN evidence_level = 'E1' THEN 'E2' ELSE evidence_level END, updated_at = ?
				WHERE occurrence_id = ?`, now, occurrenceID)
			return err
		}
		return nil
	})
}

func checkPendingReviewSessionUnknown(ctx context.Context, db *store.DB, taskID, occurrenceID string) error {
	var cfgRaw string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
		return fmt.Errorf("audit: check pending review state for task %s: %w", taskID, err)
	}
	if strings.TrimSpace(cfgRaw) == "" {
		return nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		return fmt.Errorf("audit: corrupt task config_json while checking pending reviews for %s: %w", taskID, err)
	}
	rawPending, ok := cfg["pending_reviews"].(map[string]any)
	if !ok {
		return nil
	}
	prefix := occurrenceID + ":"
	for k, v := range rawPending {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		sid, ok := v.(string)
		if !ok || sid == "" {
			continue
		}
		unknown, err := countUnresolvedUnknownCallsBySession(ctx, db, sid)
		if err != nil {
			return fmt.Errorf("audit: check unknown model calls for pending review %s: %w", k, err)
		}
		if unknown > 0 {
			return fmt.Errorf("audit: blind review %s has unknown model call in session %s; human inspection required", k, sid)
		}
	}
	return nil
}

func setPendingReviewTx(ctx context.Context, tx *sql.Tx, taskID, key, sessID string) error {
	var cfgRaw string
	if err := tx.QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
		return err
	}
	cfg := map[string]any{}
	if strings.TrimSpace(cfgRaw) != "" {
		if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
			return fmt.Errorf("audit: corrupt task config_json for %s: %w", taskID, err)
		}
	}
	pending, _ := cfg["pending_reviews"].(map[string]any)
	if pending == nil {
		pending = map[string]any{}
	}
	if sessID == "" {
		delete(pending, key)
	} else {
		pending[key] = sessID
	}
	if len(pending) == 0 {
		delete(cfg, "pending_reviews")
	} else {
		cfg["pending_reviews"] = pending
	}
	nextRaw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET config_json = ?, updated_at = ? WHERE task_id = ?`, string(nextRaw), time.Now().UTC().UnixMilli(), taskID)
	return err
}

func normalizeVerdict(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "support", "reject", "insufficient":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "insufficient"
	}
}
