package reports

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	htmltmpl "html/template"
	"os"
	"path/filepath"
	"strings"
	texttmpl "text/template"
	"time"

	"yuanjian/internal/store"
)

const (
	FormatJSON     = "json"
	FormatSARIF    = "sarif"
	FormatMarkdown = "markdown"
	FormatHTML     = "html"
	FormatPDF      = "pdf"

	AudienceDev  = "dev"
	AudienceExec = "exec"
)

//go:embed templates/*
var reportTemplates embed.FS

// PDFRendererFunc 接收脱敏后的同源 HTML 字节并写入 outPath；由 S5-02 WebView2 封装实现。
type PDFRendererFunc func(ctx context.Context, htmlContent []byte, outPath string) error

// ExportRequest 描述一次同源报告导出操作（不触发任何模型请求，不读取实时可变状态）。
type ExportRequest struct {
	ProjectID   string          `json:"project_id"`
	ReportID    string          `json:"report_id"`
	Format      string          `json:"format"`
	Audience    string          `json:"audience"` // dev | exec
	OutPath     string          `json:"out_path"`
	Redaction   RedactionPolicy `json:"redaction"`
	PDFRenderer PDFRendererFunc `json:"-"`
}

type templateData struct {
	Manifest        ReportManifest
	PublishedAtText string
	E4Count         int
}

// sarifDoc 遵循 OASIS SARIF 2.1.0 结构：正式问题进入 results，未决与覆盖进入 properties。
type sarifDoc struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool       sarifTool        `json:"tool"`
	Results    []sarifResult    `json:"results"`
	Properties sarifRunMetadata `json:"properties"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	Version        string      `json:"version"`
	InformationURI string      `json:"informationUri"`
	Rules          []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	ShortDescription sarifMessage      `json:"shortDescription"`
	Properties       map[string]string `json:"properties,omitempty"`
}

type sarifResult struct {
	RuleID     string            `json:"ruleId"`
	Level      string            `json:"level"`
	Message    sarifMessage      `json:"message"`
	Locations  []sarifLocation   `json:"locations"`
	Properties map[string]string `json:"properties"`
}

type sarifLocation struct {
	PhysicalLocation sarifPhysicalLocation `json:"physicalLocation"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
	Region           sarifRegion           `json:"region"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

type sarifRegion struct {
	StartLine int `json:"startLine"`
	EndLine   int `json:"endLine"`
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifRunMetadata struct {
	ReportID       string          `json:"report_id"`
	Version        int             `json:"version"`
	RevisionID     string          `json:"revision_id"`
	RevisionLabel  string          `json:"revision_label"`
	PublishedAt    int64           `json:"published_at"`
	Audience       string          `json:"audience"`
	Redacted       bool            `json:"redacted"`
	FormalCount    int             `json:"formal_count"`
	PendingCount   int             `json:"pending_count"`
	ExcludedCount  int             `json:"excluded_count"`
	ZeroFormalNote string          `json:"zero_formal_note,omitempty"`
	PendingItems   []ReportFinding `json:"pending_items"`
	Coverage       ReportCoverage  `json:"coverage"`
}

// RenderReport 从已冻结（且按需已脱敏）的 ReportManifest 确定性生成指定格式字节流。
func RenderReport(manifest ReportManifest, format, audience string, redacted bool) ([]byte, error) {
	format = normalizeFormat(format)
	audience = normalizeAudience(audience)
	switch format {
	case FormatJSON:
		return json.MarshalIndent(manifest, "", "  ")
	case FormatSARIF:
		return renderSARIF(manifest, audience, redacted)
	case FormatMarkdown:
		return renderMarkdown(manifest)
	case FormatHTML:
		return renderHTML(manifest, audience)
	default:
		return nil, fmt.Errorf("reports: unsupported render format %q", format)
	}
}

// PreviewRedactionForReport 读取冻结报告并生成脱敏预览摘要（不写库、不落盘导出文件、零模型调用）。
func PreviewRedactionForReport(ctx context.Context, db *store.DB, projectID, reportID string, policy RedactionPolicy) (*RedactionPreview, error) {
	rep, err := GetReport(ctx, db, projectID, reportID)
	if err != nil {
		return nil, err
	}
	preview := PreviewRedaction(rep.Manifest, policy)
	return &preview, nil
}

// ExportReport 从不可变冻结 Manifest 导出 JSON / SARIF / Markdown / HTML / PDF；
// 无论本次成功还是失败，均将记录追加到 reports.exports_json，且单次失败绝不损坏原报告记录或其他导出。
func ExportReport(ctx context.Context, db *store.DB, req ExportRequest) (*ExportRecord, error) {
	format := normalizeFormat(req.Format)
	audience := normalizeAudience(req.Audience)
	outPath := strings.TrimSpace(req.OutPath)
	now := time.Now().UTC().UnixMilli()

	rec := &ExportRecord{
		Format:   format,
		Audience: audience,
		Path:     outPath,
		Redacted: req.Redaction.isActive(),
		At:       now,
	}

	if format != FormatJSON && format != FormatSARIF && format != FormatMarkdown && format != FormatHTML && format != FormatPDF {
		return nil, fmt.Errorf("reports: unsupported export format %q", req.Format)
	}
	if outPath == "" {
		return nil, errors.New("reports: out_path is required")
	}

	rep, err := GetReport(ctx, db, req.ProjectID, req.ReportID)
	if err != nil {
		return nil, err
	}

	redactedManifest, _ := ApplyRedaction(rep.Manifest, req.Redaction)

	var (
		exportedBytes []byte
		writeErr      error
	)
	if format == FormatPDF {
		if req.PDFRenderer == nil {
			writeErr = errors.New("reports: pdf renderer is not configured")
		} else {
			htmlBytes, hErr := renderHTML(redactedManifest, audience)
			if hErr != nil {
				writeErr = hErr
			} else if err := ensureExportDir(outPath); err != nil {
				writeErr = err
			} else if err := req.PDFRenderer(ctx, htmlBytes, outPath); err != nil {
				writeErr = err
			} else {
				exportedBytes, writeErr = os.ReadFile(outPath)
			}
		}
	} else {
		payload, rErr := RenderReport(redactedManifest, format, audience, rec.Redacted)
		if rErr != nil {
			writeErr = rErr
		} else if err := writeFileAtomic(outPath, payload); err != nil {
			writeErr = err
		} else {
			exportedBytes = payload
		}
	}

	if writeErr != nil {
		rec.Status = "failed"
		rec.Error = writeErr.Error()
		_ = appendExportRecord(ctx, db, rep.ReportID, *rec)
		return rec, fmt.Errorf("reports: export %s failed: %w", format, writeErr)
	}

	sum := sha256.Sum256(exportedBytes)
	rec.Status = "succeeded"
	rec.SHA256 = "sha256:" + hex.EncodeToString(sum[:])
	rec.Bytes = int64(len(exportedBytes))

	if art, aErr := db.PutArtifact(ctx, rep.ProjectID, "report_export", exportedBytes, false); aErr == nil {
		rec.ArtifactID = art.ArtifactID
	}
	if err := appendExportRecord(ctx, db, rep.ReportID, *rec); err != nil {
		return rec, fmt.Errorf("reports: record export history: %w", err)
	}
	return rec, nil
}

func appendExportRecord(ctx context.Context, db *store.DB, reportID string, rec ExportRecord) error {
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT exports_json FROM reports WHERE report_id = ?`, reportID).Scan(&raw); err != nil {
			return err
		}
		list := decodeExports(raw)
		list = append(list, rec)
		next, err := json.Marshal(list)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE reports SET exports_json = ? WHERE report_id = ?`, string(next), reportID)
		return err
	})
}

func renderSARIF(m ReportManifest, audience string, redacted bool) ([]byte, error) {
	ruleIndex := map[string]bool{}
	rules := []sarifRule{}
	results := make([]sarifResult, 0, len(m.FormalFindings))
	for _, f := range m.FormalFindings {
		ruleID := cmp.Or(f.CWEID, f.VulnClass, "yuanjian-finding")
		if !ruleIndex[ruleID] {
			ruleIndex[ruleID] = true
			rules = append(rules, sarifRule{
				ID:               ruleID,
				Name:             cmp.Or(f.VulnClass, ruleID),
				ShortDescription: sarifMessage{Text: f.Title},
				Properties:       map[string]string{"vuln_class": f.VulnClass},
			})
		}
		results = append(results, sarifResult{
			RuleID:  ruleID,
			Level:   sarifLevel(f.Severity),
			Message: sarifMessage{Text: fmt.Sprintf("[%s] %s（%s）", f.VerificationLabel, f.Title, f.OccurrenceID)},
			Locations: []sarifLocation{{
				PhysicalLocation: sarifPhysicalLocation{
					ArtifactLocation: sarifArtifactLocation{URI: f.FilePath},
					Region: sarifRegion{
						StartLine: max(f.StartLine, 1),
						EndLine:   max(f.EndLine, max(f.StartLine, 1)),
					},
				},
			}},
			Properties: sarifResultProperties(f, m.RevisionID),
		})
	}
	doc := sarifDoc{
		Schema:  "https://json.schemastore.org/sarif-2.1.0.json",
		Version: "2.1.0",
		Runs: []sarifRun{{
			Tool: sarifTool{Driver: sarifDriver{
				Name:           "Yuanjian",
				Version:        "0.1.0",
				InformationURI: "https://example.invalid/yuanjian",
				Rules:          rules,
			}},
			Results: results,
			Properties: sarifRunMetadata{
				ReportID:       m.ReportID,
				Version:        m.Version,
				RevisionID:     m.RevisionID,
				RevisionLabel:  m.RevisionLabel,
				PublishedAt:    m.PublishedAt,
				Audience:       audience,
				Redacted:       redacted,
				FormalCount:    len(m.FormalFindings),
				PendingCount:   len(m.PendingItems),
				ExcludedCount:  m.ExcludedCount,
				ZeroFormalNote: m.ZeroFormalNote,
				PendingItems:   m.PendingItems,
				Coverage:       m.Coverage,
			},
		}},
	}
	return json.MarshalIndent(doc, "", "  ")
}

func sarifResultProperties(f ReportFinding, revisionID string) map[string]string {
	props := map[string]string{
		"occurrence_id":      f.OccurrenceID,
		"finding_id":         f.FindingID,
		"severity":           f.Severity,
		"evidence_level":     f.EvidenceLevel,
		"verification_label": f.VerificationLabel,
		"disposition":        f.Disposition,
		"file_hash":          f.FileHash,
		"revision_id":        revisionID,
	}
	if f.Reachability != "" {
		props["reachability"] = f.Reachability
	}
	if f.BusinessImpact != "" {
		props["business_impact"] = f.BusinessImpact
	}
	return props
}

func renderMarkdown(m ReportManifest) ([]byte, error) {
	funcs := texttmpl.FuncMap{
		"upper":            strings.ToUpper,
		"join":             strings.Join,
		"dispositionLabel": dispositionLabel,
	}
	raw, err := reportTemplates.ReadFile("templates/report.md.tmpl")
	if err != nil {
		return nil, err
	}
	tmpl, err := texttmpl.New("report.md").Funcs(funcs).Parse(string(raw))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, makeTemplateData(m)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func renderHTML(m ReportManifest, audience string) ([]byte, error) {
	name := "templates/report_dev.html.tmpl"
	if normalizeAudience(audience) == AudienceExec {
		name = "templates/report_exec.html.tmpl"
	}
	funcs := htmltmpl.FuncMap{
		"upper":            strings.ToUpper,
		"join":             strings.Join,
		"dispositionLabel": dispositionLabel,
	}
	raw, err := reportTemplates.ReadFile(name)
	if err != nil {
		return nil, err
	}
	tmpl, err := htmltmpl.New(name).Funcs(funcs).Parse(string(raw))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, makeTemplateData(m)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func makeTemplateData(m ReportManifest) templateData {
	e4 := 0
	for _, f := range m.FormalFindings {
		if f.EvidenceLevel == "E4" {
			e4++
		}
	}
	return templateData{
		Manifest:        m,
		PublishedAtText: time.UnixMilli(m.PublishedAt).UTC().Format("2006-01-02 15:04:05 UTC"),
		E4Count:         e4,
	}
}

func normalizeFormat(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "json":
		return FormatJSON
	case "sarif":
		return FormatSARIF
	case "md", "markdown":
		return FormatMarkdown
	case "html", "htm":
		return FormatHTML
	case "pdf":
		return FormatPDF
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeAudience(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), AudienceExec) {
		return AudienceExec
	}
	return AudienceDev
}

func sarifLevel(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical", "high":
		return "error"
	case "medium":
		return "warning"
	default:
		return "note"
	}
}

func dispositionLabel(d string) string {
	switch d {
	case "pending":
		return "待裁决"
	case "confirmed":
		return "已确认"
	case "excluded":
		return "已排除"
	case "fixing":
		return "修复中"
	case "verifying":
		return "验证中"
	case "resolved":
		return "已解决"
	case "restricted_closed":
		return "受限关闭"
	default:
		return d
	}
}

func ensureExportDir(outPath string) error {
	info, err := os.Stat(outPath)
	if err == nil && info.IsDir() {
		return fmt.Errorf("reports: target path %q is a directory", outPath)
	}
	return os.MkdirAll(filepath.Dir(outPath), 0o755)
}

func writeFileAtomic(outPath string, data []byte) error {
	if err := ensureExportDir(outPath); err != nil {
		return err
	}
	// 如果目标文件已存在且只读，直接报错而不是悄悄覆盖。
	if info, err := os.Stat(outPath); err == nil && info.Mode()&0o200 == 0 {
		return fmt.Errorf("reports: target file %q is read-only", outPath)
	}
	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".yuanjian-export-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, outPath)
}
