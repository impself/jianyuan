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

	"yuanjian/internal/analyzer"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// MaxVariantRounds 是阶段 5 变体狩猎循环的硬上限（最多 3 轮）。
// MaxVariantCandidatesPerRound 是单种子单轮变体候选文件 Top-K 硬上限，防止高频 Sink 诱发近似全量重审膨胀。
const (
	MaxVariantRounds             = 3
	MaxVariantCandidatesPerRound = 10
)

// VariantHuntResult 汇总变体循环执行轮次与新增变体实例（全部已回流独立盲复核）。
type VariantHuntResult struct {
	RoundsExecuted      int
	NewOccurrences      []string
	ReviewedIDs         []string
	CandidatesMatched   int
	CandidatesTruncated int
	StopReason          string // max_rounds_reached | no_new_variants | no_candidates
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
	return RunVariantHuntingWithTools(ctx, db, dataDir, projectID, revisionID, taskID, seedOccID, hunter, verifier, nil, hunterModel, verifierModel)
}

// RunVariantHuntingWithTools 支持变体复核使用带受控只读查证工具的 Verifier。
func RunVariantHuntingWithTools(
	ctx context.Context,
	db *store.DB,
	dataDir, projectID, revisionID, taskID, seedOccID string,
	hunter HunterFunc,
	verifier VerifierFunc,
	verifierWithTools VerifierToolFunc,
	hunterModel, verifierModel string,
) (*VariantHuntResult, error) {
	if hunter == nil || (verifier == nil && verifierWithTools == nil) {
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

	callTokens := buildVariantCallTokens(det.SinkExpr, det.SourceExpr)
	sinkKind := inferVariantSinkKind(vulnClass, det.SinkExpr)
	// 复用阶段 0 确定性 AST/Sink 缓存（命中缓存时零重算），避免退化为全仓盲搜。
	bundle, _ := analyzer.AnalyzeRevision(ctx, db, projectID, revisionID, analyzer.AnalyzeOpts{EnableSemgrep: false})

	res := &VariantHuntResult{}
	for round := 1; round <= MaxVariantRounds; round++ {
		res.RoundsExecuted = round
		candidates, totalMatched := selectVariantCandidateFiles(ctx, db, revisionID, bundle, locked, manifest, callTokens, sinkKind, MaxVariantCandidatesPerRound)
		if round == 1 {
			res.CandidatesMatched = totalMatched
			if totalMatched > len(candidates) {
				res.CandidatesTruncated = totalMatched - len(candidates)
			}
		}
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
						MaxRounds: 1, RunVerifier: verifier, RunVerifierWithTools: verifierWithTools,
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

func buildVariantCallTokens(sink, source string) []string {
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
	return out
}

func inferVariantSinkKind(vulnClass, sinkExpr string) string {
	joined := strings.ToLower(strings.TrimSpace(vulnClass + " " + sinkExpr))
	switch {
	case strings.Contains(joined, "overflow") || strings.Contains(joined, "buffer") ||
		strings.Contains(joined, "strcpy") || strings.Contains(joined, "memcpy") || strings.Contains(joined, "sprintf"):
		return "buffer_copy"
	case strings.Contains(joined, "cmd") || strings.Contains(joined, "command") ||
		strings.Contains(joined, "subprocess") || strings.Contains(joined, "os.system") || strings.Contains(joined, "popen"):
		return "cmd_exec"
	case strings.Contains(joined, "sql"):
		return "sql_concat"
	case strings.Contains(joined, "deserial") || strings.Contains(joined, "pickle") || strings.Contains(joined, "yaml.load"):
		return "deserialization"
	case strings.Contains(joined, "path") || strings.Contains(joined, "traversal"):
		return "path_traversal"
	case strings.Contains(joined, "format_string") || strings.Contains(joined, "printf"):
		return "format_string"
	case strings.Contains(joined, "uaf") || strings.Contains(joined, "double_free") || strings.Contains(joined, "use_after_free"):
		return "memory_free"
	case strings.Contains(joined, "ssti") || strings.Contains(joined, "template"):
		return "template_inj"
	case strings.Contains(joined, "ssrf") || strings.Contains(joined, "requests."):
		return "ssrf"
	default:
		return ""
	}
}

type scoredVariantCandidate struct {
	path  string
	score int
}

// selectVariantCandidateFiles 优先通过阶段 0 AST DangerousSinks 与 symbol_edges 精准召回变体候选，
// 按「AST 同调用/同 Sink 类 > 调用图边 > 攻击者可达性 > 调用标识符兜底」打分，并严格截断为 Top-K 防膨胀。
func selectVariantCandidateFiles(
	ctx context.Context,
	db *store.DB,
	revisionID string,
	bundle *analyzer.StaticAnalysisBundle,
	scope workspace.Scope,
	manifest []workspace.FileManifest,
	callTokens []string,
	sinkKind string,
	topK int,
) ([]string, int) {
	if topK <= 0 {
		topK = MaxVariantCandidatesPerRound
	}
	scores := map[string]int{}
	allowedSet := make(map[string]bool, len(manifest))
	for _, f := range manifest {
		allowedSet[normPath(f.Path)] = true
	}

	// 1) AST 精准 Sink 命中 + 攻击者可达性加权（来自阶段 0 确定性画像）。
	if bundle != nil {
		for _, fp := range bundle.Files {
			p := normPath(fp.Path)
			if !allowedSet[p] {
				continue
			}
			astHit := 0
			for _, s := range fp.DangerousSinks {
				calleeLower := strings.ToLower(s.Callee)
				matchedTok := false
				for _, tok := range callTokens {
					if calleeLower == tok || strings.HasSuffix(calleeLower, "."+tok) || strings.Contains(calleeLower, tok) {
						matchedTok = true
						break
					}
				}
				if matchedTok {
					astHit = max(astHit, 60)
				} else if sinkKind != "" && s.Kind == sinkKind {
					astHit = max(astHit, 35)
				}
			}
			if astHit > 0 {
				reachBonus := 0
				if fp.AttackerReachable {
					reachBonus = 20 - min(max(fp.MinEntryDistance, 0)*2, 10)
				}
				scores[p] += astHit + reachBonus
			}
		}
	}

	// 2) 调用图 symbol_edges 精准匹配同名被调符号（覆盖自定义安全封装/业务核心函数）。
	if db != nil && len(callTokens) > 0 {
		if rows, err := db.ReadDB().QueryContext(ctx, `SELECT DISTINCT caller_path, callee_ref FROM symbol_edges WHERE revision_id = ?`, revisionID); err == nil {
			for rows.Next() {
				var callerPath, calleeRef string
				if rows.Scan(&callerPath, &calleeRef) == nil {
					cp := normPath(callerPath)
					if !allowedSet[cp] {
						continue
					}
					lowerRef := strings.ToLower(calleeRef)
					for _, tok := range callTokens {
						if strings.HasSuffix(lowerRef, "::"+tok) || strings.HasSuffix(lowerRef, "."+tok) || lowerRef == tok {
							scores[cp] += 45
							break
						}
					}
				}
			}
			_ = rows.Close()
		}
	}

	// 3) 仅当 AST 与调用图均无命中时，使用稳定调用标识符做受控词法兜底（严禁把自然语言 vulnClass 当代码词搜全仓）。
	if len(scores) == 0 && len(callTokens) > 0 {
		for _, fp := range scanVariantCandidateFiles(scope, manifest, callTokens) {
			scores[normPath(fp)] = 15
		}
	}

	ranked := make([]scoredVariantCandidate, 0, len(scores))
	for p, sc := range scores {
		ranked = append(ranked, scoredVariantCandidate{path: p, score: sc})
	}
	slices.SortFunc(ranked, func(a, b scoredVariantCandidate) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.path, b.path)
	})
	total := len(ranked)
	if len(ranked) > topK {
		ranked = ranked[:topK]
	}
	out := make([]string, 0, len(ranked))
	for _, r := range ranked {
		out = append(out, r.path)
	}
	return out, total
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
