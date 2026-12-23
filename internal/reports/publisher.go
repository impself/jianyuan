// Package reports 实现不可变三区冻结安全报告发布、脱敏预览与多格式同源导出（JSON / SARIF 2.1.0 / Markdown / HTML / PDF）。
package reports

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/audit"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const (
	// ZeroFormalDisclaimer 在正式问题区为空时强制写入所有报告与导出视图。
	ZeroFormalDisclaimer = "本报告未收录正式确认问题，不代表项目无安全漏洞。请结合待核查事项与覆盖限制综合判断。"

	VerifyLabelPatchProof = "补丁判据证实"
	VerifyLabelRuntime    = "已运行验证"
	VerifyLabelStaticOnly = "未经运行验证"
)

// ReportManifest 是发布瞬间固化的不可变三区快照（存入 artifacts kind='report_manifest', protected=1）。
type ReportManifest struct {
	SchemaVersion       string          `json:"schema_version"`
	ReportID            string          `json:"report_id"`
	ProjectID           string          `json:"project_id"`
	ProjectName         string          `json:"project_name"`
	ProjectRoot         string          `json:"project_root,omitempty"`
	AuditTaskID         string          `json:"audit_task_id"`
	RevisionID          string          `json:"revision_id"`
	RevisionLabel       string          `json:"revision_label"`
	Version             int             `json:"version"`
	PublishedBy         string          `json:"published_by"`
	PublishedAt         int64           `json:"published_at"`
	ZeroFormalNote      string          `json:"zero_formal_note,omitempty"`
	FormalFindings      []ReportFinding `json:"formal_findings"`
	PendingItems        []ReportFinding `json:"pending_items"`
	ExcludedCount       int             `json:"excluded_count"`
	Coverage            ReportCoverage  `json:"coverage"`
	EvidenceArtifactIDs []string        `json:"evidence_artifact_ids"`
}

// ReportFinding 保存单条问题在报告发布瞬间的冻结内容（后续改库不污染历史报告）。
type ReportFinding struct {
	FindingID         string                `json:"finding_id"`
	OccurrenceID      string                `json:"occurrence_id"`
	Title             string                `json:"title"`
	VulnClass         string                `json:"vuln_class"`
	CWEID             string                `json:"cwe_id,omitempty"`
	Severity          string                `json:"severity"`
	Disposition       string                `json:"disposition"`
	ChangeKind        string                `json:"change_kind"`
	Validity          string                `json:"validity"`
	EvidenceLevel     string                `json:"evidence_level"`
	VerificationLabel string                `json:"verification_label"`
	AcceptanceKind    string                `json:"acceptance_kind,omitempty"`
	FilePath          string                `json:"file_path"`
	StartLine         int                   `json:"start_line"`
	EndLine           int                   `json:"end_line"`
	SymbolRef         string                `json:"symbol_ref,omitempty"`
	FileHash          string                `json:"file_hash"`
	Preconditions     string                `json:"preconditions,omitempty"`
	BusinessContext   string                `json:"business_context,omitempty"`
	Reachability      string                `json:"reachability,omitempty"`
	BusinessImpact    string                `json:"business_impact,omitempty"`
	SourceExpr        string                `json:"source_expr,omitempty"`
	SinkExpr          string                `json:"sink_expr,omitempty"`
	Trace             []string              `json:"trace,omitempty"`
	AnalysisSteps     []string              `json:"analysis_steps,omitempty"`
	ExploitIdea       string                `json:"exploit_idea,omitempty"`
	Reasoning         string                `json:"reasoning,omitempty"`
	VerifyNote        string                `json:"verify_note,omitempty"`
	CodeSnippet       string                `json:"code_snippet,omitempty"`
	Reviews           []ReportReviewSummary `json:"reviews,omitempty"`
	Executions        []ReportExecSummary   `json:"executions,omitempty"`
	PendingReason     string                `json:"pending_reason,omitempty"`
}

// ReportReviewSummary 记录盲复核轮次的冻结摘要。
type ReportReviewSummary struct {
	Round               int                     `json:"round"`
	ModelName           string                  `json:"model_name"`
	IsHeterogeneous     bool                    `json:"is_heterogeneous"`
	Verdict             string                  `json:"verdict"`
	SupportingRefs      []string                `json:"supporting_refs,omitempty"`
	CounterEvidence     []string                `json:"counter_evidence,omitempty"`
	MissingInfo         []string                `json:"missing_info,omitempty"`
	Obligations         []audit.ProofObligation `json:"obligations,omitempty"`
	ReachabilityCheck   string                  `json:"reachability_check,omitempty"`
	BusinessImpactCheck string                  `json:"business_impact_check,omitempty"`
	AnalysisProcess     string                  `json:"analysis_process,omitempty"`
}

// ReportExecSummary 记录容器执行与补丁判据的冻结摘要。
type ReportExecSummary struct {
	ExecutionID  string `json:"execution_id"`
	Kind         string `json:"kind"`
	Status       string `json:"status"`
	BuildArtHash string `json:"build_art_hash,omitempty"`
	Reason       string `json:"reason,omitempty"`
	OutputArtID  string `json:"output_art_id,omitempty"`
	LogSnippet   string `json:"log_snippet,omitempty"`
}

// ReportCoverage 记录分区 3（五维覆盖分子/分母与缺项原因/限制）。
type ReportCoverage struct {
	Dimensions       []audit.CoverageDimension `json:"dimensions"`
	TotalOccurrences int                       `json:"total_occurrences"`
	FormalCount      int                       `json:"formal_count"`
	PendingCount     int                       `json:"pending_count"`
	ExcludedCount    int                       `json:"excluded_count"`
	ResolvedCount    int                       `json:"resolved_count"`
	RestrictedClosed int                       `json:"restricted_closed"`
	Limitations      []string                  `json:"limitations"`
}

// ExportRecord 对应 reports.exports_json 数组中的单次导出回执。
type ExportRecord struct {
	Format     string `json:"format"`
	Audience   string `json:"audience"`
	Path       string `json:"path"`
	Status     string `json:"status"` // succeeded | failed
	SHA256     string `json:"sha256,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
	Redacted   bool   `json:"redacted"`
	ArtifactID string `json:"artifact_id,omitempty"`
	Error      string `json:"error,omitempty"`
	At         int64  `json:"at"`
}

// ReportSummary 是供列表与详情接口返回的报告元数据与三区统计。
type ReportSummary struct {
	ReportID       string         `json:"report_id"`
	ProjectID      string         `json:"project_id"`
	AuditTaskID    string         `json:"audit_task_id"`
	RevisionID     string         `json:"revision_id"`
	RevisionLabel  string         `json:"revision_label"`
	Version        int            `json:"version"`
	ManifestArtID  string         `json:"manifest_art_id"`
	PublishedBy    string         `json:"published_by"`
	PublishedAt    int64          `json:"published_at"`
	FormalCount    int            `json:"formal_count"`
	PendingCount   int            `json:"pending_count"`
	ExcludedCount  int            `json:"excluded_count"`
	ZeroFormalNote string         `json:"zero_formal_note,omitempty"`
	Coverage       ReportCoverage `json:"coverage"`
	Exports        []ExportRecord `json:"exports"`
}

// PublishedReport 包含报告元数据与冻结快照本体。
type PublishedReport struct {
	ReportSummary
	Manifest ReportManifest `json:"manifest"`
}

type detailJSON struct {
	Preconditions   string   `json:"preconditions"`
	BusinessContext string   `json:"business_context"`
	Reachability    string   `json:"reachability"`
	BusinessImpact  string   `json:"business_impact"`
	SourceExpr      string   `json:"source_expr"`
	SinkExpr        string   `json:"sink_expr"`
	Trace           []string `json:"trace"`
	AnalysisSteps   []string `json:"analysis_steps"`
	ExploitIdea     string   `json:"exploit_idea"`
	Reasoning       string   `json:"reasoning"`
	VerifyNote      string   `json:"verify_note"`
}

type reviewEvidenceJSON struct {
	SupportingRefs      []string                `json:"supporting_refs"`
	CounterEvid         []string                `json:"counter_evidence"`
	MissingInfo         []string                `json:"missing_info"`
	Obligations         []audit.ProofObligation `json:"obligations"`
	ReachabilityCheck   string                  `json:"reachability_check"`
	BusinessImpactCheck string                  `json:"business_impact_check"`
	AnalysisProcess     string                  `json:"analysis_process"`
}

type rawOccurrenceRow struct {
	occID       string
	findingID   string
	title       string
	vulnClass   string
	cweID       string
	severity    string
	filePath    string
	startLine   int
	endLine     int
	symbolRef   string
	fileHash    string
	disposition string
	changeKind  string
	validity    string
	evLevel     string
	accKind     string
	detailArtID string
}

// PublishReport 将指定正式审计任务在当前时刻的三区内容固化为不可变 JSON Manifest，
// 将 Manifest 与全部关联证据的 artifacts.protected 置 1，并新增 reports 记录（版本号按任务递增）。
func PublishReport(ctx context.Context, db *store.DB, auditTaskID, actor string) (*PublishedReport, error) {
	auditTaskID = strings.TrimSpace(auditTaskID)
	actor = strings.TrimSpace(actor)
	if auditTaskID == "" {
		return nil, errors.New("reports: audit_task_id is required")
	}
	if actor == "" {
		return nil, errors.New("reports: actor is required")
	}

	var projectID, revisionID, taskState, pauseReason string
	var sessionID sql.NullString
	err := db.ReadDB().QueryRowContext(ctx, `SELECT project_id, revision_id, state, COALESCE(pause_reason,''), session_id
		FROM tasks WHERE task_id = ?`, auditTaskID).Scan(&projectID, &revisionID, &taskState, &pauseReason, &sessionID)
	if err != nil {
		return nil, fmt.Errorf("reports: load audit task %s: %w", auditTaskID, err)
	}
	if sessionID.Valid {
		return nil, errors.New("reports: chat task cannot be published as formal audit report")
	}

	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("reports: load project: %w", err)
	}
	rev, err := db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, fmt.Errorf("reports: load revision: %w", err)
	}
	scope, scopeErr := workspace.ScopeOf(project)
	revLabel := rev.RevisionID
	if rev.CommitOID != nil && *rev.CommitOID != "" {
		oid := *rev.CommitOID
		revLabel = oid[:min(12, len(oid))]
	} else if rev.ManifestHash != "" {
		trimmed := strings.TrimPrefix(rev.ManifestHash, "sha256:")
		revLabel = "rev-" + trimmed[:min(12, len(trimmed))]
	}

	cov, err := audit.SummarizeCoverage(ctx, db, projectID, auditTaskID, revisionID)
	if err != nil {
		return nil, fmt.Errorf("reports: summarize coverage: %w", err)
	}

	protectedSet := map[string]bool{}
	if rev.ManifestArtID != "" {
		protectedSet[rev.ManifestArtID] = true
	}

	rows, err := db.ReadDB().QueryContext(ctx, `SELECT o.occurrence_id, o.finding_id, f.title, f.vuln_class,
		COALESCE(f.cwe_id,''), o.severity, o.file_path, o.start_line, o.end_line, COALESCE(o.symbol_ref,''),
		o.file_hash, o.disposition, o.change_kind, o.validity, o.evidence_level, COALESCE(o.acceptance_kind,''),
		o.detail_art_id
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE f.project_id = ? AND o.task_id = ? AND o.revision_id = ?
		ORDER BY CASE o.severity
			WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END,
			o.file_path, o.start_line, o.occurrence_id`,
		projectID, auditTaskID, revisionID)
	if err != nil {
		return nil, fmt.Errorf("reports: query occurrences: %w", err)
	}
	var rawRows []rawOccurrenceRow
	for rows.Next() {
		var r rawOccurrenceRow
		if err := rows.Scan(&r.occID, &r.findingID, &r.title, &r.vulnClass, &r.cweID, &r.severity,
			&r.filePath, &r.startLine, &r.endLine, &r.symbolRef, &r.fileHash, &r.disposition,
			&r.changeKind, &r.validity, &r.evLevel, &r.accKind, &r.detailArtID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("reports: scan occurrence: %w", err)
		}
		rawRows = append(rawRows, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("reports: iterate occurrences: %w", err)
	}

	formal := []ReportFinding{}
	pending := []ReportFinding{}
	excludedCount := 0
	var blockedReasons []string

	patchTargets := make(map[string]string, len(rawRows))
	for _, r := range rawRows {
		if r.disposition != "excluded" && evidenceRank(r.evLevel) >= 4 {
			patchTargets[r.occID] = revisionID
		}
	}
	latestPatches := audit.FindLatestVerifiedPatchArtIDs(ctx, db, projectID, patchTargets)

	for _, r := range rawRows {
		if r.disposition == "excluded" {
			excludedCount++
			continue
		}
		item := ReportFinding{
			FindingID:         r.findingID,
			OccurrenceID:      r.occID,
			Title:             r.title,
			VulnClass:         r.vulnClass,
			CWEID:             r.cweID,
			Severity:          r.severity,
			Disposition:       r.disposition,
			ChangeKind:        r.changeKind,
			Validity:          r.validity,
			EvidenceLevel:     r.evLevel,
			VerificationLabel: verificationLabel(r.evLevel),
			AcceptanceKind:    r.accKind,
			FilePath:          r.filePath,
			StartLine:         r.startLine,
			EndLine:           r.endLine,
			SymbolRef:         r.symbolRef,
			FileHash:          r.fileHash,
		}
		if r.detailArtID != "" {
			protectedSet[r.detailArtID] = true
			if rawDet, _, dErr := db.ReadArtifact(ctx, r.detailArtID); dErr == nil {
				var det detailJSON
				if json.Unmarshal(rawDet, &det) == nil {
					item.Preconditions = det.Preconditions
					item.BusinessContext = det.BusinessContext
					item.Reachability = det.Reachability
					item.BusinessImpact = det.BusinessImpact
					item.SourceExpr = det.SourceExpr
					item.SinkExpr = det.SinkExpr
					item.Trace = det.Trace
					item.AnalysisSteps = det.AnalysisSteps
					item.ExploitIdea = det.ExploitIdea
					item.Reasoning = det.Reasoning
					item.VerifyNote = det.VerifyNote
				}
			}
		}
		if scopeErr == nil && r.fileHash != "" && r.fileHash != "sha256:missing" {
			if data, rErr := workspace.ReadAllowedFile(scope.WithRevisionFiles(map[string]string{r.filePath: r.fileHash}), r.filePath, 2<<20); rErr == nil {
				item.CodeSnippet = sliceLines(string(data), max(r.startLine-3, 1), r.endLine+3)
			}
		}

		reviews, revArtIDs, err := loadReviews(ctx, db, r.occID)
		if err != nil {
			return nil, fmt.Errorf("reports: load reviews for %s: %w", r.occID, err)
		}
		item.Reviews = reviews
		for _, id := range revArtIDs {
			protectedSet[id] = true
		}

		execs, execArtIDs, execBlocked, err := loadExecutions(ctx, db, r.occID)
		if err != nil {
			return nil, fmt.Errorf("reports: load executions for %s: %w", r.occID, err)
		}
		item.Executions = execs
		for _, id := range execArtIDs {
			protectedSet[id] = true
		}
		blockedReasons = append(blockedReasons, execBlocked...)

		if patchID := latestPatches[r.occID]; patchID != "" {
			protectedSet[patchID] = true
		}

		hasHumanAccept, latestAcceptAt, err := loadHumanAcceptance(ctx, db, r.occID)
		if err != nil {
			return nil, fmt.Errorf("reports: load approvals for %s: %w", r.occID, err)
		}
		latestReviewAt := latestReviewTimestamp(ctx, db, r.occID)

		if reason := pendingReason(item, hasHumanAccept, latestAcceptAt, latestReviewAt); reason != "" {
			item.PendingReason = reason
			pending = append(pending, item)
		} else {
			formal = append(formal, item)
		}
	}

	limitations := collectLimitations(ctx, db, auditTaskID, taskState, pauseReason, blockedReasons)
	evidenceIDs := make([]string, 0, len(protectedSet))
	for id := range protectedSet {
		evidenceIDs = append(evidenceIDs, id)
	}
	slices.Sort(evidenceIDs)

	var nextVersion int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM reports WHERE audit_task_id = ?`, auditTaskID).Scan(&nextVersion); err != nil {
		return nil, fmt.Errorf("reports: query next version: %w", err)
	}

	now := time.Now().UTC().UnixMilli()
	reportID := ulid.Make().String()
	zeroNote := ""
	if len(formal) == 0 {
		zeroNote = ZeroFormalDisclaimer
	}
	manifest := ReportManifest{
		SchemaVersion:  "1.0",
		ReportID:       reportID,
		ProjectID:      projectID,
		ProjectName:    project.Name,
		ProjectRoot:    project.RootPath,
		AuditTaskID:    auditTaskID,
		RevisionID:     revisionID,
		RevisionLabel:  revLabel,
		Version:        nextVersion,
		PublishedBy:    actor,
		PublishedAt:    now,
		ZeroFormalNote: zeroNote,
		FormalFindings: formal,
		PendingItems:   pending,
		ExcludedCount:  excludedCount,
		Coverage: ReportCoverage{
			Dimensions:       cov.Dimensions,
			TotalOccurrences: cov.TotalOccurrences,
			FormalCount:      len(formal),
			PendingCount:     len(pending),
			ExcludedCount:    excludedCount,
			ResolvedCount:    cov.Resolved,
			RestrictedClosed: cov.RestrictedClosed,
			Limitations:      limitations,
		},
		EvidenceArtifactIDs: evidenceIDs,
	}

	rawManifest, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("reports: encode manifest: %w", err)
	}
	manifestArt, err := db.PutArtifact(ctx, projectID, "report_manifest", rawManifest, true)
	if err != nil {
		return nil, fmt.Errorf("reports: persist manifest artifact: %w", err)
	}

	allProtected := append(slices.Clone(evidenceIDs), manifestArt.ArtifactID)
	err = db.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range allProtected {
			if _, uErr := tx.ExecContext(ctx, `UPDATE artifacts SET protected = 1 WHERE artifact_id = ?`, id); uErr != nil {
				return fmt.Errorf("reports: protect artifact %s: %w", id, uErr)
			}
		}
		_, iErr := tx.ExecContext(ctx, `INSERT INTO reports
			(report_id, project_id, audit_task_id, revision_id, version, manifest_art_id, exports_json, published_by, published_at)
			VALUES (?, ?, ?, ?, ?, ?, '[]', ?, ?)`,
			reportID, projectID, auditTaskID, revisionID, nextVersion, manifestArt.ArtifactID, actor, now)
		return iErr
	})
	if err != nil {
		return nil, fmt.Errorf("reports: insert report record: %w", err)
	}

	return &PublishedReport{
		ReportSummary: ReportSummary{
			ReportID:       reportID,
			ProjectID:      projectID,
			AuditTaskID:    auditTaskID,
			RevisionID:     revisionID,
			RevisionLabel:  revLabel,
			Version:        nextVersion,
			ManifestArtID:  manifestArt.ArtifactID,
			PublishedBy:    actor,
			PublishedAt:    now,
			FormalCount:    len(formal),
			PendingCount:   len(pending),
			ExcludedCount:  excludedCount,
			ZeroFormalNote: zeroNote,
			Coverage:       manifest.Coverage,
			Exports:        []ExportRecord{},
		},
		Manifest: manifest,
	}, nil
}

// ListReports 列出项目下全部已发布冻结报告（按发布时间倒序），不触发任何模型或写操作。
func ListReports(ctx context.Context, db *store.DB, projectID string) ([]ReportSummary, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, errors.New("reports: project_id is required")
	}
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT report_id, project_id, audit_task_id, revision_id, version,
		manifest_art_id, exports_json, published_by, published_at
		FROM reports WHERE project_id = ? ORDER BY published_at DESC, version DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("reports: list reports: %w", err)
	}
	type rowData struct {
		sum        ReportSummary
		exportsRaw string
	}
	var list []rowData
	for rows.Next() {
		var rd rowData
		if err := rows.Scan(&rd.sum.ReportID, &rd.sum.ProjectID, &rd.sum.AuditTaskID, &rd.sum.RevisionID,
			&rd.sum.Version, &rd.sum.ManifestArtID, &rd.exportsRaw, &rd.sum.PublishedBy, &rd.sum.PublishedAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("reports: scan report row: %w", err)
		}
		list = append(list, rd)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}

	out := make([]ReportSummary, 0, len(list))
	for _, rd := range list {
		sum := rd.sum
		sum.Exports = decodeExports(rd.exportsRaw)
		manifest, err := loadVerifiedManifest(ctx, db, sum.ManifestArtID)
		if err != nil {
			sum.ZeroFormalNote = fmt.Sprintf("冻结快照校验失败：%v", err)
			out = append(out, sum)
			continue
		}
		sum.RevisionLabel = manifest.RevisionLabel
		sum.FormalCount = len(manifest.FormalFindings)
		sum.PendingCount = len(manifest.PendingItems)
		sum.ExcludedCount = manifest.ExcludedCount
		sum.ZeroFormalNote = manifest.ZeroFormalNote
		sum.Coverage = manifest.Coverage
		out = append(out, sum)
	}
	return out, nil
}

// GetReport 读取并校验 SHA-256 后返回指定冻结报告完整快照（校验项目归属）。
func GetReport(ctx context.Context, db *store.DB, projectID, reportID string) (*PublishedReport, error) {
	var sum ReportSummary
	var exportsRaw string
	err := db.ReadDB().QueryRowContext(ctx, `SELECT report_id, project_id, audit_task_id, revision_id, version,
		manifest_art_id, exports_json, published_by, published_at
		FROM reports WHERE report_id = ?`, reportID).Scan(
		&sum.ReportID, &sum.ProjectID, &sum.AuditTaskID, &sum.RevisionID, &sum.Version,
		&sum.ManifestArtID, &exportsRaw, &sum.PublishedBy, &sum.PublishedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("reports: load report %s: %w", reportID, err)
	}
	if projectID != "" && sum.ProjectID != projectID {
		return nil, errors.New("reports: report does not belong to selected project")
	}
	manifest, err := loadVerifiedManifest(ctx, db, sum.ManifestArtID)
	if err != nil {
		return nil, err
	}
	sum.RevisionLabel = manifest.RevisionLabel
	sum.FormalCount = len(manifest.FormalFindings)
	sum.PendingCount = len(manifest.PendingItems)
	sum.ExcludedCount = manifest.ExcludedCount
	sum.ZeroFormalNote = manifest.ZeroFormalNote
	sum.Coverage = manifest.Coverage
	sum.Exports = decodeExports(exportsRaw)
	return &PublishedReport{ReportSummary: sum, Manifest: manifest}, nil
}

func loadVerifiedManifest(ctx context.Context, db *store.DB, artID string) (ReportManifest, error) {
	raw, _, err := db.ReadArtifact(ctx, artID)
	if err != nil {
		return ReportManifest{}, fmt.Errorf("reports: verify manifest %s: %w", artID, err)
	}
	var m ReportManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return ReportManifest{}, fmt.Errorf("reports: decode manifest %s: %w", artID, err)
	}
	if m.FormalFindings == nil {
		m.FormalFindings = []ReportFinding{}
	}
	if m.PendingItems == nil {
		m.PendingItems = []ReportFinding{}
	}
	if m.Coverage.Dimensions == nil {
		m.Coverage.Dimensions = []audit.CoverageDimension{}
	}
	if m.Coverage.Limitations == nil {
		m.Coverage.Limitations = []string{}
	}
	return m, nil
}

func pendingReason(f ReportFinding, hasHumanAccept bool, latestAcceptAt, latestReviewAt int64) string {
	if evidenceRank(f.EvidenceLevel) < 2 {
		return "证据等级不足 E2"
	}
	if f.Validity != "valid" || f.ChangeKind == "unchecked" {
		return "依据已过期或尚未复查"
	}
	if strings.Contains(f.Preconditions, "冲突") || strings.Contains(strings.ToLower(f.Preconditions), "conflict") {
		if latestAcceptAt == 0 {
			return "业务前提存在冲突待裁决"
		}
	}
	if hasReviewDispute(f.Reviews) && (!hasHumanAccept || latestAcceptAt < latestReviewAt) {
		return "独立盲复核存在分歧或材料不足"
	}
	switch f.Disposition {
	case "confirmed", "fixing", "verifying", "resolved", "restricted_closed":
	default:
		return "尚未由人工确认接受"
	}
	if !hasHumanAccept {
		return "缺少人工接受审批记录"
	}
	return ""
}

func hasReviewDispute(reviews []ReportReviewSummary) bool {
	if len(reviews) == 0 {
		return false
	}
	for _, r := range reviews {
		if r.Verdict != "support" {
			return true
		}
	}
	return false
}

func verificationLabel(level string) string {
	switch level {
	case "E4":
		return VerifyLabelPatchProof
	case "E3":
		return VerifyLabelRuntime
	default:
		return VerifyLabelStaticOnly
	}
}

func evidenceRank(level string) int {
	switch level {
	case "E4":
		return 4
	case "E3":
		return 3
	case "E2":
		return 2
	case "E1":
		return 1
	default:
		return 0
	}
}

func loadReviews(ctx context.Context, db *store.DB, occID string) ([]ReportReviewSummary, []string, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT round, model_name, is_heterogeneous, verdict, package_art_id, evidence_art_id
		FROM finding_reviews WHERE occurrence_id = ? ORDER BY round`, occID)
	if err != nil {
		return nil, nil, err
	}
	var out []ReportReviewSummary
	var artIDs []string
	for rows.Next() {
		var r ReportReviewSummary
		var hetero int
		var pkgID, evID string
		if err := rows.Scan(&r.Round, &r.ModelName, &hetero, &r.Verdict, &pkgID, &evID); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		r.IsHeterogeneous = hetero != 0
		if pkgID != "" {
			artIDs = append(artIDs, pkgID)
		}
		if evID != "" {
			artIDs = append(artIDs, evID)
			if raw, _, rErr := db.ReadArtifact(ctx, evID); rErr == nil {
				var parsed reviewEvidenceJSON
				if json.Unmarshal(raw, &parsed) == nil {
					r.SupportingRefs = parsed.SupportingRefs
					r.CounterEvidence = parsed.CounterEvid
					r.MissingInfo = parsed.MissingInfo
					r.Obligations = parsed.Obligations
					r.ReachabilityCheck = parsed.ReachabilityCheck
					r.BusinessImpactCheck = parsed.BusinessImpactCheck
					r.AnalysisProcess = parsed.AnalysisProcess
				}
			}
		}
		out = append(out, r)
	}
	return out, artIDs, errors.Join(rows.Err(), rows.Close())
}

func loadExecutions(ctx context.Context, db *store.DB, occID string) ([]ReportExecSummary, []string, []string, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT execution_id, kind, status, COALESCE(build_art_hash,''), COALESCE(reason,''), COALESCE(output_art_id,'')
		FROM executions WHERE occurrence_id = ? ORDER BY started_at`, occID)
	if err != nil {
		return nil, nil, nil, err
	}
	var out []ReportExecSummary
	var artIDs, blocked []string
	for rows.Next() {
		var e ReportExecSummary
		if err := rows.Scan(&e.ExecutionID, &e.Kind, &e.Status, &e.BuildArtHash, &e.Reason, &e.OutputArtID); err != nil {
			_ = rows.Close()
			return nil, nil, nil, err
		}
		if e.Status == "blocked" {
			blocked = append(blocked, cmp.Or(e.Reason, "container_execution_blocked"))
		}
		if e.OutputArtID != "" {
			artIDs = append(artIDs, e.OutputArtID)
			if raw, _, rErr := db.ReadArtifact(ctx, e.OutputArtID); rErr == nil {
				e.LogSnippet = truncateRunes(strings.TrimSpace(string(raw)), 800)
			}
		}
		out = append(out, e)
	}
	return out, artIDs, blocked, errors.Join(rows.Err(), rows.Close())
}

func loadHumanAcceptance(ctx context.Context, db *store.DB, occID string) (bool, int64, error) {
	var ts sql.NullInt64
	err := db.ReadDB().QueryRowContext(ctx, `SELECT MAX(created_at) FROM approvals
		WHERE occurrence_id = ? AND action IN ('finding_decide','risk_accept') AND decision IN ('approved','waived')`, occID).Scan(&ts)
	if err != nil {
		return false, 0, err
	}
	return ts.Valid, ts.Int64, nil
}

func latestReviewTimestamp(ctx context.Context, db *store.DB, occID string) int64 {
	var ts sql.NullInt64
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT MAX(created_at) FROM finding_reviews WHERE occurrence_id = ?`, occID).Scan(&ts)
	return ts.Int64
}

func collectLimitations(ctx context.Context, db *store.DB, taskID, taskState, pauseReason string, execBlocked []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if taskState != "completed" {
		msg := fmt.Sprintf("审计任务当前状态为 %s", taskState)
		if pauseReason != "" {
			msg += "（" + pauseReason + "）"
		}
		add(msg)
	}
	for _, r := range execBlocked {
		switch r {
		case "container_runtime_unavailable":
			add("无可用容器运行时，跳过动态 PoC 与补丁判据验证")
		case "missing_patch_proof_spec":
			add("部分问题缺少阶段 4 PoC/回归验证材料，停留在静态结论")
		default:
			add("动态验证受阻：" + r)
		}
	}
	var skippedC int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM work_items WHERE task_id = ? AND tier = 'C' AND state = 'skipped'`, taskID).Scan(&skippedC)
	if skippedC > 0 {
		add(fmt.Sprintf("已跳过 %d 个 C 档低风险工作项", skippedC))
	}
	var stoppedEarly int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM work_items WHERE task_id = ? AND state = 'completed' AND COALESCE(skip_reason,'') LIKE 'stopped:%'`, taskID).Scan(&stoppedEarly)
	if stoppedEarly > 0 {
		add(fmt.Sprintf("有 %d 个工作项因步数上限或空转提前停止，未能确认已完成充分审查", stoppedEarly))
	}
	var unknownCalls int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls m
		WHERE m.task_id = ? AND m.state IN ('sending','unknown')
		AND NOT EXISTS (SELECT 1 FROM approvals a WHERE a.action='unknown_call_resolve' AND a.target_ref=m.call_id AND a.decision IN ('approved','waived'))`, taskID).Scan(&unknownCalls)
	if unknownCalls > 0 {
		add(fmt.Sprintf("存在 %d 条状态未知且未人工核实的模型调用", unknownCalls))
	}
	return out
}

func decodeExports(raw string) []ExportRecord {
	var out []ExportRecord
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out == nil {
		out = []ExportRecord{}
	}
	return out
}

func sliceLines(content string, start, end int) string {
	lines := strings.Split(content, "\n")
	if start < 1 {
		start = 1
	}
	if end < start || end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	for i := start; i <= end && i <= len(lines); i++ {
		fmt.Fprintf(&b, "%d: %s\n", i, lines[i-1])
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}
