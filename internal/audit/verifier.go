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

// RunBlindReview 执行阶段 3 对抗独立盲复核：每轮全新 verifier 会话、不可覆盖写入 finding_reviews；
// 两轮分歧或证据不足时保持 pending 待人工裁决（严禁多数票自动通过）。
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

	var curLevel, curDisp string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level, disposition FROM finding_occurrences WHERE occurrence_id = ?`,
		req.OccurrenceID).Scan(&curLevel, &curDisp); err != nil {
		return nil, err
	}
	if curLevel == "E0" {
		return nil, errors.New("audit: cannot run blind review on unverified E0 occurrence")
	}

	pkg, pkgArtID, projectID, severity, err := BuildBlindPackage(ctx, db, req.OccurrenceID)
	if err != nil {
		return nil, err
	}
	// 严重/高危默认触发双审策略（若调用方允许最多 2 轮）。
	if severity == "critical" || severity == "high" {
		maxRounds = 2
	}

	outcome := &BlindReviewOutcome{
		OccurrenceID:  req.OccurrenceID,
		EvidenceLevel: curLevel,
		Disposition:   curDisp,
	}
	for round := 1; round <= maxRounds; round++ {
		sessID := ulid.Make().String()
		sessPath := filepath.Join(req.DataDir, "sessions", sessID+".jsonl")
		if err := os.MkdirAll(filepath.Dir(sessPath), 0o700); err != nil {
			return nil, err
		}
		sess := &store.Session{
			SessionID: sessID, ProjectID: projectID, RevisionID: pkg.RevisionID,
			Mode: "audit", Role: "verifier", PISessionPath: sessPath,
		}
		if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateSession(ctx, tx, sess) }); err != nil {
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
			_, err := tx.ExecContext(ctx, `INSERT INTO finding_reviews
				(review_id, occurrence_id, round, session_id, model_name, is_heterogeneous, package_art_id, verdict, evidence_art_id, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				reviewID, req.OccurrenceID, round, sessID, modelName, isHetero, pkgArtID, verdict, evArt.ArtifactID, now)
			return err
		}); err != nil {
			return nil, err
		}
		outcome.ReviewIDs = append(outcome.ReviewIDs, reviewID)
		outcome.PackageArtIDs = append(outcome.PackageArtIDs, pkgArtID)
		outcome.Verdicts = append(outcome.Verdicts, verdict)

		// 非 support 时如尚未到第 2 轮则自动追加第 2 轮独立复核。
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
				WHERE occurrence_id = ? AND evidence_level IN ('E0','E1')`,
				time.Now().UTC().UnixMilli(), req.OccurrenceID)
			return err
		}); err != nil {
			return nil, err
		}
	} else {
		// 存在分歧或证据不足：保持 disposition='pending' 待人工裁决，绝不按多数票自动通过。
		outcome.NeedsHuman = true
		outcome.Disposition = "pending"
	}
	return outcome, nil
}

// RecordHumanBlindDecision 记录人工对分歧盲复核的裁决（支持时晋升 E2 并可确认，拒绝则记录 approvals）。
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
		approvalDecision := "approved"
		if decision == "reject" {
			approvalDecision = "rejected"
		}
		basis, _ := json.Marshal(map[string]string{"decision": decision})
		if _, err := tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, occurrence_id, action, target_ref, decision, actor, reason, basis_json, created_at)
			VALUES (?, ?, ?, 'finding_decide', ?, ?, ?, ?, ?, ?)`,
			ulid.Make().String(), projectID, occurrenceID, occurrenceID, approvalDecision, actor, reason, string(basis), now); err != nil {
			return err
		}
		if decision == "support" {
			_, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET evidence_level = CASE WHEN evidence_level IN ('E0','E1') THEN 'E2' ELSE evidence_level END, updated_at = ?
				WHERE occurrence_id = ?`, now, occurrenceID)
			return err
		}
		return nil
	})
}

func normalizeVerdict(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "support", "reject", "insufficient":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "insufficient"
	}
}
