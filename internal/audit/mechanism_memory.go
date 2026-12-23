package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"yuanjian/internal/knowledge"
	"yuanjian/internal/store"
)

// MechanismMemoryEntry 记录从真实漏洞或误报中沉淀的 L4 机制记忆结构。
type MechanismMemoryEntry struct {
	MemoryKind      string `json:"memory_kind"` // vuln_pattern | false_positive_pattern
	VulnClass       string `json:"vuln_class"`
	SourcePattern   string `json:"source_pattern,omitempty"`
	SinkPattern     string `json:"sink_pattern,omitempty"`
	GuardReason     string `json:"guard_reason,omitempty"`
	SampleFindingID string `json:"sample_finding_id"`
	SampleFilePath  string `json:"sample_file_path"`
}

// ExtractMechanismMemory 从 E2+ 真实漏洞或 Verifier 驳回的误报提炼 L4 candidate 知识原件。
func ExtractMechanismMemory(ctx context.Context, db *store.DB, dataDir, projectID, occurrenceID string) (*knowledge.Entry, error) {
	var (
		findingID, title, vulnClass, filePath, level, detailArtID string
	)
	err := db.ReadDB().QueryRowContext(ctx, `SELECT o.finding_id, f.title, f.vuln_class, o.file_path, o.evidence_level, o.detail_art_id
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.occurrence_id = ? AND f.project_id = ?`, occurrenceID, projectID).Scan(
		&findingID, &title, &vulnClass, &filePath, &level, &detailArtID,
	)
	if err != nil {
		return nil, err
	}
	rawDet, _, err := db.ReadArtifact(ctx, detailArtID)
	if err != nil {
		return nil, err
	}
	var det occurrenceDetail
	if err := json.Unmarshal(rawDet, &det); err != nil {
		return nil, err
	}

	mem := MechanismMemoryEntry{
		VulnClass:       vulnClass,
		SourcePattern:   det.SourceExpr,
		SinkPattern:     det.SinkExpr,
		SampleFindingID: findingID,
		SampleFilePath:  filePath,
	}
	var totalReviews, rejectReviews int
	var lastRejectEvID string
	rRows, err := db.ReadDB().QueryContext(ctx, `SELECT verdict, evidence_art_id FROM finding_reviews WHERE occurrence_id = ? ORDER BY round`, occurrenceID)
	if err != nil {
		return nil, err
	}
	for rRows.Next() {
		var v, evID string
		if rRows.Scan(&v, &evID) == nil {
			totalReviews++
			if v == "reject" {
				rejectReviews++
				lastRejectEvID = evID
			}
		}
	}
	_ = rRows.Close()

	var humanRejected int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals WHERE occurrence_id = ? AND action = 'finding_decide' AND decision = 'rejected'`, occurrenceID).Scan(&humanRejected)

	switch {
	case isEvidenceAtLeast(level, "E2"):
		mem.MemoryKind = "vuln_pattern"
	case humanRejected > 0 || (totalReviews > 0 && rejectReviews == totalReviews):
		// 仅当人工明确驳回或全部复核轮次一致 reject（无分歧）时沉淀误报模式。
		mem.MemoryKind = "false_positive_pattern"
		if lastRejectEvID != "" {
			if evRaw, _, rErr := db.ReadArtifact(ctx, lastRejectEvID); rErr == nil {
				var v VerifierVerdict
				if json.Unmarshal(evRaw, &v) == nil {
					mem.GuardReason = strings.Join(v.CounterEvid, "; ")
				}
			}
		}
	default:
		return nil, fmt.Errorf("audit: occurrence %s lacks unambiguous consensus for L4 memory (level=%s reviews=%d rejects=%d)", occurrenceID, level, totalReviews, rejectReviews)
	}

	bodyBytes, err := json.MarshalIndent(mem, "", "  ")
	if err != nil {
		return nil, err
	}
	entryTitle := fmt.Sprintf("L4 %s: %s (%s)", mem.MemoryKind, vulnClass, title)
	return knowledge.SaveEntry(ctx, db, filepath.Join(dataDir, "knowledge", projectID), &projectID, &knowledge.Document{
		ID:    "l4_" + occurrenceID,
		Layer: "L4",
		Scope: "project",
		Title: entryTitle,
		Body:  "```json\n" + string(bodyBytes) + "\n```\n",
	}, "candidate")
}

// LoadActiveL4Memories 按 S4-04 要求仅读取本项目已人工批准为 active 的 L4 机制记忆原件（严禁注入未审批 candidate 或 stale）。
func LoadActiveL4Memories(ctx context.Context, db *store.DB, projectID string, limit int) ([]string, error) {
	return loadActiveKnowledgeSnippets(ctx, db, projectID, "L4", limit, 600)
}

// LoadActiveL3BusinessContext 读取本项目已人工批准为 active 的 L3 业务背景/规则原件，供阶段 0–3 自动融入业务上下文。
func LoadActiveL3BusinessContext(ctx context.Context, db *store.DB, projectID string, limit int) (string, error) {
	snippets, err := loadActiveKnowledgeSnippets(ctx, db, projectID, "L3", limit, 1200)
	if err != nil || len(snippets) == 0 {
		return "", err
	}
	joined := strings.Join(snippets, "\n\n---\n\n")
	if runes := []rune(joined); len(runes) > 6000 {
		joined = string(runes[:6000]) + "\n..."
	}
	return joined, nil
}

func loadActiveKnowledgeSnippets(ctx context.Context, db *store.DB, projectID, layer string, limit, maxPerItem int) ([]string, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT title, markdown_path FROM knowledge_entries
		WHERE project_id = ? AND layer = ? AND status = 'active'
		ORDER BY updated_at DESC LIMIT ?`, projectID, layer, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var title, mdPath string
		if err := rows.Scan(&title, &mdPath); err != nil {
			return nil, err
		}
		entry := title
		if raw, rErr := os.ReadFile(mdPath); rErr == nil {
			snippet := strings.TrimSpace(string(raw))
			if maxPerItem > 0 {
				if runes := []rune(snippet); len(runes) > maxPerItem {
					snippet = string(runes[:maxPerItem]) + "..."
				}
			}
			if snippet != "" {
				entry = title + "\n" + snippet
			}
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

func isEvidenceAtLeast(level, minLevel string) bool {
	return evidenceRank(level) >= evidenceRank(minLevel)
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
