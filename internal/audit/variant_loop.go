package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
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

	type locEntry struct {
		occID string
		rank  int
	}
	seenLocations := map[string]locEntry{}
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT o.occurrence_id, o.file_path, o.start_line, f.vuln_class, o.evidence_level
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.revision_id = ? AND f.project_id = ?`, revisionID, projectID)
	if err == nil {
		for rows.Next() {
			var oid, fp, vc, ev string
			var ln int
			if rows.Scan(&oid, &fp, &ln, &vc, &ev) == nil {
				k := locClassKey(fp, ln, vc)
				if r := evidenceRank(ev); r >= seenLocations[k].rank {
					seenLocations[k] = locEntry{occID: oid, rank: r}
				}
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
			// 在发起变体 Hunter 前将确定性工作项真实落入 work_items，防止请求状态未知时恢复重发。
			itemID := fmt.Sprintf("variant:%s:%d:%s", seedOccID, round, fp)
			skipCompleted, guardErr := ensureVariantWorkItem(ctx, db, itemID, taskID, fp)
			if guardErr != nil {
				return res, guardErr
			}
			if skipCompleted {
				continue
			}
			wi := scanflow.WorkItem{ItemID: itemID, TaskID: taskID, FilePath: fp, Tier: "A"}
			hRes, err := RunHunter(ctx, db, dataDir, projectID, revisionID, taskID, wi, []string{"variant_of:" + vulnClass}, hunter)
			if err != nil {
				markVariantWorkItemFailed(context.Background(), db, itemID, err)
				return res, err
			}
			markVariantWorkItemDone(context.Background(), db, itemID)
			for _, occID := range hRes.OccurrenceIDs {
				var oPath, oClass, oEv string
				var oLine int
				if err := db.ReadDB().QueryRowContext(ctx, `SELECT o.file_path, o.start_line, f.vuln_class, o.evidence_level
					FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id WHERE o.occurrence_id = ?`, occID).
					Scan(&oPath, &oLine, &oClass, &oEv); err != nil {
					continue
				}
				key := locClassKey(oPath, oLine, oClass)
				newRank := evidenceRank(oEv)
				if prev, exists := seenLocations[key]; exists && newRank <= prev.rank {
					// 已有同位置同类且证据不弱于新候选时，清理重复占位。
					_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
						_, dErr := tx.ExecContext(ctx, `DELETE FROM finding_occurrences WHERE occurrence_id = ?`, occID)
						return dErr
					})
					continue
				}
				// 新候选证据更强（如之前仅 E0、本次核验达 E1）时保留更强候选。
				seenLocations[key] = locEntry{occID: occID, rank: newRank}
				_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
					_, uErr := tx.ExecContext(ctx, `UPDATE finding_occurrences SET variant_round = ?, updated_at = ? WHERE occurrence_id = ?`,
						round, time.Now().UTC().UnixMilli(), occID)
					return uErr
				})
				res.NewOccurrences = append(res.NewOccurrences, occID)
				roundNew++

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

func ensureVariantWorkItem(ctx context.Context, db *store.DB, itemID, taskID, filePath string) (bool, error) {
	var state, sessID, skipReason string
	err := db.ReadDB().QueryRowContext(ctx, `SELECT state, COALESCE(session_id,''), COALESCE(skip_reason,'')
		FROM work_items WHERE item_id = ?`, itemID).Scan(&state, &sessID, &skipReason)
	if err == nil {
		if state == "completed" || state == "skipped" {
			return true, nil
		}
		if skipReason == "unknown_model_call_requires_human" {
			return false, fmt.Errorf("audit: variant work_item %s has unknown model call; human inspection required", itemID)
		}
		if sessID != "" {
			unknown, qErr := countUnresolvedUnknownCallsBySession(ctx, db, sessID)
			if qErr != nil {
				return false, fmt.Errorf("audit: check unknown model calls for variant %s: %w", itemID, qErr)
			}
			if unknown > 0 {
				return false, fmt.Errorf("audit: variant work_item %s has unknown model call in session %s; human inspection required", itemID, sessID)
			}
		}
		return false, db.WriteTx(ctx, func(tx *sql.Tx) error {
			_, uErr := tx.ExecContext(ctx, `UPDATE work_items SET state = 'running', updated_at = ? WHERE item_id = ?`, time.Now().UTC().UnixMilli(), itemID)
			return uErr
		})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	now := time.Now().UTC().UnixMilli()
	return false, db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, iErr := tx.ExecContext(ctx, `INSERT INTO work_items (item_id, task_id, file_path, tier, risk_score, state, updated_at)
			VALUES (?, ?, ?, 'A', 100, 'running', ?)`, itemID, taskID, filePath, now)
		return iErr
	})
}

func markVariantWorkItemDone(ctx context.Context, db *store.DB, itemID string) {
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'completed', updated_at = ? WHERE item_id = ?`, time.Now().UTC().UnixMilli(), itemID)
		return err
	}); err != nil {
		log.Printf("audit: mark variant work_item %s done failed: %v", itemID, err)
	}
}

func markVariantWorkItemFailed(ctx context.Context, db *store.DB, itemID string, cause error) {
	reason := cause.Error()
	var sessID string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(session_id,'') FROM work_items WHERE item_id = ?`, itemID).Scan(&sessID); err != nil {
		log.Printf("audit: read session_id for variant work_item %s failed: %v", itemID, err)
		reason = "unknown_model_call_requires_human"
	} else if sessID != "" {
		unknown, err := countUnresolvedUnknownCallsBySession(ctx, db, sessID)
		if err != nil {
			log.Printf("audit: check unknown model calls for variant %s failed: %v", itemID, err)
			reason = "unknown_model_call_requires_human"
		} else if unknown > 0 {
			reason = "unknown_model_call_requires_human"
		}
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'failed', skip_reason = ?, updated_at = ? WHERE item_id = ?`, reason, time.Now().UTC().UnixMilli(), itemID)
		return err
	}); err != nil {
		log.Printf("audit: mark variant work_item %s failed state error: %v", itemID, err)
	}
}

func buildVariantKeywords(vulnClass, sink, source string) []string {
	var out []string
	add := func(tok string) {
		k := strings.ToLower(strings.TrimSpace(tok))
		if len(k) < 3 || slices.Contains(out, k) {
			return
		}
		out = append(out, k)
	}
	for _, raw := range []string{sink, source} {
		for _, tok := range extractCallTokens(raw) {
			add(tok)
		}
	}
	add(vulnClass)
	return out
}

// extractCallTokens 从模型输出的 Sink/Source 表达式（如 `subprocess.run(f"printf %s {v}", shell=True)`）
// 中抽取稳定调用标识符（如 `subprocess.run`），忽略引号字面量与 `param:` 等泛化前缀。
func extractCallTokens(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(strings.ToLower(s), "param:") {
		return nil
	}
	stripped := stripQuotedLiterals(s)
	trimmed := strings.TrimSpace(strings.TrimSuffix(stripped, "(...)"))
	if trimmed != "" && isIdentChain(trimmed) {
		return []string{trimmed}
	}
	var tokens []string
	n := len(stripped)
	for i := 0; i < n; {
		if !isIdentStart(stripped[i]) {
			i++
			continue
		}
		start := i
		for i < n && isIdentPart(stripped[i]) {
			i++
		}
		tok := strings.Trim(stripped[start:i], ".")
		j := i
		for j < n && (stripped[j] == ' ' || stripped[j] == '\t') {
			j++
		}
		isCall := j < n && stripped[j] == '('
		hasDot := strings.Contains(tok, ".")
		if tok == "" || isNoisyVariantToken(strings.ToLower(tok)) {
			continue
		}
		if (isCall && len(tok) >= 4) || (hasDot && len(tok) >= 5) {
			tokens = append(tokens, tok)
		}
	}
	return tokens
}

func stripQuotedLiterals(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isIdentChain(s string) bool {
	if !isIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isIdentPart(s[i]) {
			return false
		}
	}
	return !strings.HasSuffix(s, ".") && !strings.Contains(s, "..")
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '.'
}

func isNoisyVariantToken(tok string) bool {
	switch tok {
	case "true", "false", "none", "self", "print", "format", "shell", "text", "check", "input", "value", "args":
		return true
	default:
		return false
	}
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

func locClassKey(fp string, line int, vulnClass string) string {
	return normPath(fp) + "\x00" + fmtInt(line) + "\x00" + strings.ToLower(strings.TrimSpace(vulnClass))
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
