package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"yuanjian/internal/scanflow"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// MaxVariantRounds 是阶段 5 变体狩猎循环的硬上限（最多 3 轮）。
const MaxVariantRounds = 3

// VariantHuntResult 汇总变体循环执行轮次与新增变体实例（全部已回流独立盲复核）。
type VariantHuntResult struct {
	RoundsExecuted int
	NewOccurrences []string
	ReviewedIDs    []string
	StopReason     string // max_rounds_reached | no_new_variants | no_candidates
}

// RunVariantHunting 基于已证实漏洞的指纹/关键词全仓搜索相似候选点，派发 Variant Hunter，
// 并强制将每条 E1 新变体回流 RunBlindReview 独立对抗盲复核；最多执行 3 轮。
func RunVariantHunting(
	ctx context.Context,
	db *store.DB,
	dataDir, projectID, revisionID, taskID, seedOccID string,
	hunter HunterFunc,
	verifier VerifierFunc,
	hunterModel, verifierModel string,
) (*VariantHuntResult, error) {
	if hunter == nil || verifier == nil {
		return nil, errors.New("audit: variant hunter and verifier are required")
	}
	var vulnClass, detailArtID, seedPath string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT f.vuln_class, o.detail_art_id, o.file_path
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.occurrence_id = ? AND f.project_id = ?`, seedOccID, projectID).Scan(&vulnClass, &detailArtID, &seedPath); err != nil {
		return nil, err
	}
	detRaw, _, err := db.ReadArtifact(ctx, detailArtID)
	if err != nil {
		return nil, err
	}
	var det occurrenceDetail
	if err := json.Unmarshal(detRaw, &det); err != nil {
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
	rev, err := db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	manifest, err := workspace.ReadManifest(ctx, db, rev)
	if err != nil {
		return nil, err
	}
	manifestMap := map[string]string{}
	for _, f := range manifest {
		manifestMap[f.Path] = f.SHA256
	}
	locked := scope.WithRevisionFiles(manifestMap)

	seenLocations := map[string]bool{}
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT file_path, start_line FROM finding_occurrences WHERE revision_id = ?`, revisionID)
	if err == nil {
		for rows.Next() {
			var fp string
			var ln int
			if rows.Scan(&fp, &ln) == nil {
				seenLocations[locKey(fp, ln)] = true
			}
		}
		_ = rows.Close()
	}

	keywords := buildVariantKeywords(vulnClass, det.SinkExpr, det.SourceExpr)
	res := &VariantHuntResult{}
	for round := 1; round <= MaxVariantRounds; round++ {
		res.RoundsExecuted = round
		candidates := scanVariantCandidateFiles(locked, manifest, keywords)
		if len(candidates) == 0 {
			res.StopReason = "no_candidates"
			break
		}
		roundNew := 0
		for _, fp := range candidates {
			wi := scanflow.WorkItem{ItemID: "variant-" + fp, TaskID: taskID, FilePath: fp, Tier: "A"}
			hRes, err := RunHunter(ctx, db, dataDir, projectID, revisionID, taskID, wi, []string{"variant_of:" + vulnClass}, hunter)
			if err != nil {
				return res, err
			}
			for _, occID := range hRes.OccurrenceIDs {
				var oPath string
				var oLine int
				if err := db.ReadDB().QueryRowContext(ctx, `SELECT file_path, start_line FROM finding_occurrences WHERE occurrence_id = ?`, occID).Scan(&oPath, &oLine); err != nil {
					continue
				}
				key := locKey(oPath, oLine)
				if seenLocations[key] {
					// 已有同位置记录时清理重复变体占位，避免死循环。
					_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
						_, dErr := tx.ExecContext(ctx, `DELETE FROM finding_occurrences WHERE occurrence_id = ?`, occID)
						return dErr
					})
					continue
				}
				seenLocations[key] = true
				_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
					_, uErr := tx.ExecContext(ctx, `UPDATE finding_occurrences SET variant_round = ?, updated_at = ? WHERE occurrence_id = ?`,
						round, time.Now().UTC().UnixMilli(), occID)
					return uErr
				})
				res.NewOccurrences = append(res.NewOccurrences, occID)
				roundNew++

				// 强制回流独立对抗盲复核（仅针对已核验 E1+ 的新变体）。
				if hRes.EvidenceMap[occID] == "E1" {
					br, err := RunBlindReview(ctx, db, BlindReviewRequest{
						OccurrenceID: occID, DataDir: dataDir,
						HunterModel: hunterModel, VerifierModel: verifierModel,
						MaxRounds: 1, RunVerifier: verifier,
					})
					if err != nil {
						return res, err
					}
					res.ReviewedIDs = append(res.ReviewedIDs, br.ReviewIDs...)
				}
			}
		}
		if roundNew == 0 {
			res.StopReason = "no_new_variants"
			break
		}
		if round == MaxVariantRounds {
			res.StopReason = "max_rounds_reached"
		}
	}
	return res, nil
}

func buildVariantKeywords(vulnClass, sink, source string) []string {
	var out []string
	for _, raw := range []string{sink, source, vulnClass} {
		tok := strings.TrimSpace(strings.TrimSuffix(raw, "(...)"))
		if len(tok) >= 3 {
			out = append(out, strings.ToLower(tok))
		}
	}
	return out
}

func scanVariantCandidateFiles(scope workspace.Scope, manifest []workspace.FileManifest, keywords []string) []string {
	var out []string
	for _, f := range manifest {
		data, err := workspace.ReadAllowedFile(scope, f.Path, maxSliceReadBytes)
		if err != nil {
			continue
		}
		lower := strings.ToLower(string(data))
		for _, kw := range keywords {
			if strings.Contains(lower, kw) {
				out = append(out, f.Path)
				break
			}
		}
	}
	return out
}

func locKey(fp string, line int) string {
	return normPath(fp) + ":" + string(rune(0)) + fmtInt(line)
}

func fmtInt(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
