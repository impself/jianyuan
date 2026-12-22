package audit

import (
	"context"
	"encoding/json"
	"fmt"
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
	var rejectedReason string
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT r.evidence_art_id FROM finding_reviews r
		WHERE r.occurrence_id = ? AND r.verdict = 'reject' ORDER BY r.round DESC LIMIT 1`, occurrenceID).Scan(&rejectedReason)

	switch {
	case isEvidenceAtLeast(level, "E2"):
		mem.MemoryKind = "vuln_pattern"
	case rejectedReason != "":
		mem.MemoryKind = "false_positive_pattern"
		if evRaw, _, rErr := db.ReadArtifact(ctx, rejectedReason); rErr == nil {
			var v VerifierVerdict
			if json.Unmarshal(evRaw, &v) == nil {
				mem.GuardReason = strings.Join(v.CounterEvid, "; ")
			}
		}
	default:
		return nil, fmt.Errorf("audit: occurrence %s is neither E2+ nor verifier-rejected", occurrenceID)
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
