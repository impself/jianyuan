package audit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const (
	MaxHunterSteps     = 15
	MaxHunterStaleRuns = 4
	maxSliceReadBytes  = 256 << 10
)

// HunterAllowedTools 是阶段 2 ReAct Hunter 的 6 个受控只读工具单一事实源。
var HunterAllowedTools = []string{
	"read_code_slice",
	"get_callers",
	"get_callees",
	"find_symbol",
	"search_code",
	"read_business_doc",
}

// CandidateFinding 是 Hunter 上报的结构化候选漏洞（严禁模型自填 evidence_level）。
type CandidateFinding struct {
	Title           string   `json:"title"`
	VulnClass       string   `json:"vuln_class"`
	CWEID           string   `json:"cwe_id,omitempty"`
	FilePath        string   `json:"file_path"`
	StartLine       int      `json:"start_line"`
	EndLine         int      `json:"end_line"`
	SymbolRef       string   `json:"symbol_ref,omitempty"`
	SourceExpr      string   `json:"source_expr,omitempty"`
	SinkExpr        string   `json:"sink_expr,omitempty"`
	Trace           []string `json:"trace,omitempty"`
	BusinessContext string   `json:"business_context,omitempty"`
	Reachability    string   `json:"reachability,omitempty"`
	BusinessImpact  string   `json:"business_impact,omitempty"`
	AnalysisSteps   []string `json:"analysis_steps,omitempty"`
	Preconditions   string   `json:"preconditions,omitempty"`
	ExploitIdea     string   `json:"exploit_idea,omitempty"`
	Reasoning       string   `json:"reasoning,omitempty"`
	Severity        string   `json:"severity,omitempty"`
	Confidence      float64  `json:"confidence,omitempty"`
}

// HunterToolExec 允许模型代理回调受控只读工具，并受 15 步/4 步空转护栏约束。
type HunterToolExec func(ctx context.Context, tool string, args json.RawMessage) (string, error)

// HunterInvocation 描述一次独立 Hunter 会话输入。
type HunterInvocation struct {
	SessionID    string
	ProjectID    string
	RevisionID   string
	WorkItem     scanflow.WorkItem
	Brief        WorkItemBrief
	L4Memories   []string
	MaxSteps     int
	MaxStaleRuns int
	CallTool     HunterToolExec
}

// HunterFunc 由真实 piworker 或单元测试实现。
type HunterFunc func(ctx context.Context, inv HunterInvocation) ([]CandidateFinding, error)

// HunterResult 汇总单个工作项入库的候选实例及其 Go 核验后的证据等级（E0 或 E1）。
type HunterResult struct {
	SessionID     string
	OccurrenceIDs []string
	EvidenceMap   map[string]string
	StopReason    string
	StepsUsed     int
}

type occurrenceDetail struct {
	CandidateFinding
	VerifyNote string `json:"verify_note,omitempty"`
}

// RunHunter 执行单个工作项的阶段 2 狩猎：新建独立 session(role='hunter')，装配护栏工具路由，
// 并由 Go 逐条核实文件路径/SHA-256/行范围/符号存在性，核实通过方晋升 E1，否则拦在 E0。
func RunHunter(ctx context.Context, db *store.DB, dataDir, projectID, revisionID, taskID string, item scanflow.WorkItem, l4Memories []string, runner HunterFunc) (*HunterResult, error) {
	if runner == nil {
		return nil, errors.New("audit: hunter runner is nil")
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

	var brief WorkItemBrief
	if item.BriefArtID != "" {
		raw, _, err := db.ReadArtifact(ctx, item.BriefArtID)
		if err != nil {
			return nil, fmt.Errorf("audit: read brief %s: %w", item.BriefArtID, err)
		}
		if err := json.Unmarshal(raw, &brief); err != nil {
			return nil, fmt.Errorf("audit: decode brief: %w", err)
		}
	}

	sessID := ulid.Make().String()
	sessPath := filepath.Join(dataDir, "sessions", sessID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(sessPath), 0o700); err != nil {
		return nil, err
	}
	sess := &store.Session{
		SessionID: sessID, ProjectID: projectID, RevisionID: revisionID,
		Mode: "audit", Role: "hunter", PISessionPath: sessPath,
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateSession(ctx, tx, sess); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE work_items SET session_id = ?, updated_at = ? WHERE item_id = ?`,
			sessID, time.Now().UTC().UnixMilli(), item.ItemID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("audit: work_item %q not persisted before hunter call", item.ItemID)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	guard := newReadOnlyToolGuard(db, scope.WithRevisionFiles(manifestMap), revisionID, manifest, brief.BusinessDoc, MaxHunterSteps, MaxHunterStaleRuns)
	candidates, err := runner(ctx, HunterInvocation{
		SessionID: sessID, ProjectID: projectID, RevisionID: revisionID,
		WorkItem: item, Brief: brief, L4Memories: l4Memories,
		MaxSteps: MaxHunterSteps, MaxStaleRuns: MaxHunterStaleRuns,
		CallTool: guard.call,
	})
	if err != nil {
		return nil, err
	}

	stepsUsed, stopReason := guard.snapshot()
	res := &HunterResult{
		SessionID:   sessID,
		EvidenceMap: map[string]string{},
		StopReason:  stopReason,
		StepsUsed:   stepsUsed,
	}
	// 严格区分“完成分析目标”与“因步数/空转提前停止”：截断原因必须持久化到工作项，杜绝假完成。
	if stopReason != "" {
		_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
			_, uErr := tx.ExecContext(ctx, `UPDATE work_items SET skip_reason = ?, updated_at = ? WHERE item_id = ?`,
				"stopped:"+stopReason, time.Now().UTC().UnixMilli(), item.ItemID)
			return uErr
		})
	}
	// 先对整批候选做分层全局匹配（精确行 -> 同符号重叠 -> 唯一近距），禁止近距候选抢占精确目标。
	assignedRecheck := assignRecheckTargets(candidates, brief)
	for i, cand := range candidates {
		level, fileHash, note := verifyCandidateSource(ctx, db, scope.WithRevisionFiles(manifestMap), revisionID, manifestMap, cand)
		validity := "valid"
		if level == "E0" {
			validity = "needs_recheck"
		}
		detailRaw, err := json.Marshal(occurrenceDetail{CandidateFinding: cand, VerifyNote: note})
		if err != nil {
			return nil, err
		}
		detailArt, err := db.PutArtifact(ctx, projectID, "review", detailRaw, false)
		if err != nil {
			return nil, err
		}
		findingID := ""
		changeKind := "new"
		matchedRecheckID := assignedRecheck[i]
		if matchedRecheckID != "" {
			var prevDisp string
			qErr := db.ReadDB().QueryRowContext(ctx, `SELECT f.finding_id, COALESCE((
				SELECT o.disposition FROM finding_occurrences o WHERE o.finding_id = f.finding_id ORDER BY o.updated_at DESC LIMIT 1
			), '') FROM findings f WHERE f.finding_id = ? AND f.project_id = ?`, matchedRecheckID, projectID).Scan(&findingID, &prevDisp)
			if qErr == nil && findingID != "" {
				if prevDisp == "resolved" || prevDisp == "excluded" || prevDisp == "restricted_closed" {
					changeKind = "regressed"
				} else {
					changeKind = "persisted"
				}
			}
		}
		createFinding := findingID == ""
		if createFinding {
			findingID = ulid.Make().String()
		}
		occID := ulid.Make().String()
		sev := normalizeSeverity(cand.Severity)
		title := strings.TrimSpace(cand.Title)
		if title == "" {
			title = fmt.Sprintf("%s in %s", cand.VulnClass, cand.FilePath)
		}
		vulnClass := strings.TrimSpace(cand.VulnClass)
		if vulnClass == "" {
			vulnClass = "unknown"
		}
		now := time.Now().UTC().UnixMilli()
		if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
			var cwe, sym any
			if cand.CWEID != "" {
				cwe = cand.CWEID
			}
			if cand.SymbolRef != "" {
				sym = cand.SymbolRef
			}
			if createFinding {
				if _, err := tx.ExecContext(ctx, `INSERT INTO findings (finding_id, project_id, title, vuln_class, cwe_id, created_at)
					VALUES (?, ?, ?, ?, ?, ?)`, findingID, projectID, title, vulnClass, cwe, now); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO finding_occurrences
				(occurrence_id, finding_id, task_id, revision_id, file_path, start_line, end_line, symbol_ref, file_hash,
				 disposition, change_kind, validity, evidence_level, severity, variant_round, detail_art_id, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, 0, ?, ?)`,
				occID, findingID, taskID, revisionID, normPath(cand.FilePath),
				max(cand.StartLine, 1), max(cand.EndLine, max(cand.StartLine, 1)), sym, fileHash,
				changeKind, validity, level, sev, detailArt.ArtifactID, now)
			return err
		}); err != nil {
			return nil, err
		}
		res.OccurrenceIDs = append(res.OccurrenceIDs, occID)
		res.EvidenceMap[occID] = level
	}
	return res, nil
}

type lineRange struct{ start, end int }

type hunterToolGuard struct {
	db           *store.DB
	scope        workspace.Scope
	revisionID   string
	manifest     []workspace.FileManifest
	businessDoc  string
	mu           sync.Mutex // piworker 并发分发同回合多条 tool call，保护步数与去重状态。
	steps        int
	staleStreak  int
	maxSteps     int
	maxStale     int
	stopReason   string
	seenEvidence map[string]bool
	readRanges   map[string][]lineRange
}

func newReadOnlyToolGuard(db *store.DB, scope workspace.Scope, revisionID string, manifest []workspace.FileManifest, businessDoc string, maxSteps, maxStale int) *hunterToolGuard {
	return &hunterToolGuard{
		db: db, scope: scope, revisionID: revisionID, manifest: manifest, businessDoc: businessDoc,
		seenEvidence: map[string]bool{}, readRanges: map[string][]lineRange{},
		maxSteps: maxSteps, maxStale: maxStale,
	}
}

func (g *hunterToolGuard) snapshot() (int, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.steps, g.stopReason
}

func (g *hunterToolGuard) recordSliceProgress(path string, start, end int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.readRanges[path] {
		if start >= r.start && end <= r.end {
			return false
		}
	}
	g.readRanges[path] = append(g.readRanges[path], lineRange{start: start, end: end})
	return true
}

func (g *hunterToolGuard) call(ctx context.Context, tool string, args json.RawMessage) (string, error) {
	if !slices.Contains(HunterAllowedTools, tool) {
		return "", fmt.Errorf("audit: tool %q not allowed for hunter", tool)
	}
	g.mu.Lock()
	if g.steps >= g.maxSteps {
		g.stopReason = "max_steps_reached"
		g.mu.Unlock()
		return "", errors.New("audit: hunter max tool steps reached")
	}
	if g.staleStreak >= g.maxStale {
		g.stopReason = "stale_no_new_evidence"
		g.mu.Unlock()
		return "", errors.New("audit: hunter stopped after consecutive steps without new evidence")
	}
	g.steps++
	g.mu.Unlock()

	out, evKey, err := g.dispatch(ctx, tool, args)

	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.staleStreak++
		if g.staleStreak >= g.maxStale {
			g.stopReason = "stale_no_new_evidence"
		} else if g.steps >= g.maxSteps {
			g.stopReason = "max_steps_reached"
		}
		return "", err
	}
	if evKey != "" && !g.seenEvidence[evKey] {
		g.seenEvidence[evKey] = true
		g.staleStreak = 0
	} else {
		g.staleStreak++
	}
	if g.staleStreak >= g.maxStale {
		g.stopReason = "stale_no_new_evidence"
	} else if g.steps >= g.maxSteps {
		g.stopReason = "max_steps_reached"
	}
	return out, nil
}

func (g *hunterToolGuard) dispatch(ctx context.Context, tool string, args json.RawMessage) (string, string, error) {
	switch tool {
	case "read_code_slice":
		var in struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		}
		if err := json.Unmarshal(args, &in); err != nil || in.Path == "" {
			return "", "", errors.New("audit: bad read_code_slice arguments")
		}
		data, err := workspace.ReadAllowedFile(g.scope, in.Path, maxSliceReadBytes)
		if err != nil {
			return "", "", err
		}
		lines := strings.Split(string(data), "\n")
		start := max(in.StartLine, 1)
		end := in.EndLine
		if end < start || end > len(lines) {
			end = len(lines)
		}
		sliced := sliceLines(string(data), start, end)
		np := normPath(in.Path)
		evKey := ""
		if g.recordSliceProgress(np, start, end) {
			evKey = fmt.Sprintf("slice:%s:%d-%d", np, start, end)
		}
		return sliced, evKey, nil
	case "get_callers", "get_callees":
		var in struct {
			SymbolRef string `json:"symbol_ref"`
			MaxDepth  int    `json:"max_depth"`
		}
		if err := json.Unmarshal(args, &in); err != nil || in.SymbolRef == "" {
			return "", "", errors.New("audit: bad graph arguments")
		}
		var (
			edges []analyzer.SymbolEdge
			err   error
		)
		if tool == "get_callers" {
			edges, err = analyzer.GetCallers(ctx, g.db, g.revisionID, in.SymbolRef, in.MaxDepth)
		} else {
			edges, err = analyzer.GetCallees(ctx, g.db, g.revisionID, in.SymbolRef, in.MaxDepth)
		}
		if err != nil {
			return "", "", err
		}
		raw, _ := json.Marshal(edges)
		evKey := ""
		if len(edges) > 0 {
			evKey = fmt.Sprintf("graph:%s:%s:%d", tool, in.SymbolRef, in.MaxDepth)
		}
		return string(raw), evKey, nil
	case "find_symbol":
		var in struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &in); err != nil || in.Query == "" {
			return "", "", errors.New("audit: bad find_symbol arguments")
		}
		syms, err := analyzer.FindSymbols(ctx, g.db, g.revisionID, in.Query, in.Limit)
		if err != nil {
			return "", "", err
		}
		raw, _ := json.Marshal(syms)
		evKey := ""
		if len(syms) > 0 {
			evKey = "sym:" + in.Query
		}
		return string(raw), evKey, nil
	case "search_code":
		var in struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &in); err != nil || in.Query == "" {
			return "", "", errors.New("audit: bad search_code arguments")
		}
		limit := min(max(in.Limit, 1), 50)
		q := strings.ToLower(in.Query)
		var hits []string
		for _, f := range g.manifest {
			if len(hits) >= limit {
				break
			}
			data, err := workspace.ReadAllowedFile(g.scope, f.Path, maxSliceReadBytes)
			if err != nil {
				continue
			}
			for i, line := range strings.Split(string(data), "\n") {
				if strings.Contains(strings.ToLower(line), q) {
					hits = append(hits, fmt.Sprintf("%s:%d: %s", f.Path, i+1, strings.TrimSpace(line)))
					if len(hits) >= limit {
						break
					}
				}
			}
		}
		evKey := ""
		if len(hits) > 0 {
			evKey = "search:" + q
		}
		return strings.Join(hits, "\n"), evKey, nil
	case "read_business_doc":
		if strings.TrimSpace(g.businessDoc) == "" {
			return "（未挂载业务规则文档）", "", nil
		}
		return g.businessDoc, "bizdoc", nil
	default:
		return "", "", errors.New("audit: unsupported tool")
	}
}

// verifyCandidateSource 由 Go 独立核实文件路径、SHA-256、行范围与符号，严禁模型自填等级。
func verifyCandidateSource(ctx context.Context, db *store.DB, scope workspace.Scope, revisionID string, manifestMap map[string]string, c CandidateFinding) (string, string, string) {
	rel := normPath(c.FilePath)
	expectedHash, exists := manifestMap[rel]
	if !exists {
		return "E0", "sha256:missing", "file_not_in_revision"
	}
	data, err := workspace.ReadAllowedFile(scope, rel, 2<<20)
	if err != nil {
		return "E0", expectedHash, "file_unreadable:" + err.Error()
	}
	sum := sha256.Sum256(data)
	actualHash := "sha256:" + hex.EncodeToString(sum[:])
	if actualHash != expectedHash {
		return "E0", expectedHash, "file_hash_mismatch"
	}
	lines := strings.Split(string(data), "\n")
	if c.StartLine < 1 || c.EndLine < c.StartLine || c.EndLine > len(lines) {
		return "E0", actualHash, fmt.Sprintf("invalid_line_range:%d-%d(total=%d)", c.StartLine, c.EndLine, len(lines))
	}
	if strings.TrimSpace(c.SymbolRef) != "" {
		var cnt int
		err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM symbols WHERE revision_id = ? AND path = ? AND symbol_ref = ?`,
			revisionID, rel, c.SymbolRef).Scan(&cnt)
		if err == nil && cnt > 0 {
			return "E1", actualHash, "verified_e1"
		}
		// 仅允许同一文件内唯一的嵌套作用域后缀补齐（如 f.py::handler -> f.py::init.handler），杜绝模糊匹配。
		if suffix, ok := strings.CutPrefix(strings.TrimSpace(c.SymbolRef), rel+"::"); ok && suffix != "" && !strings.Contains(suffix, "::") {
			rows, qErr := db.ReadDB().QueryContext(ctx, `SELECT symbol_ref FROM symbols WHERE revision_id = ? AND path = ?`, revisionID, rel)
			if qErr == nil {
				matches := 0
				for rows.Next() {
					var sym string
					if rows.Scan(&sym) == nil && strings.HasPrefix(sym, rel+"::") && strings.HasSuffix(sym, "."+suffix) {
						matches++
					}
				}
				_ = rows.Close()
				if matches == 1 {
					return "E1", actualHash, "verified_e1_nested_scope"
				}
			}
		}
		return "E0", actualHash, "symbol_not_found:" + c.SymbolRef
	}
	return "E1", actualHash, "verified_e1"
}

// assignRecheckTargets 按「精确行范围 -> 同符号重叠 -> 唯一近距(<=5行)」三轮全局分配历史目标，
// 确保近距候选（如第 11 行）绝不抢占同批中另一条精确候选（如第 10 行）的历史编号。
func assignRecheckTargets(candidates []CandidateFinding, brief WorkItemBrief) []string {
	out := make([]string, len(candidates))
	used := map[string]bool{}
	for pass := 1; pass <= 3; pass++ {
		for i, cand := range candidates {
			if out[i] != "" {
				continue
			}
			if fid := matchRecheckTargetPass(cand, brief, used, pass); fid != "" {
				out[i] = fid
				used[fid] = true
			}
		}
	}
	return out
}

// matchRecheckTarget 对单个候选按「精确位置 -> 同符号重叠 -> 最近单义近距」匹配历史目标，禁止跨不同符号或远距误认领。
func matchRecheckTarget(cand CandidateFinding, brief WorkItemBrief, used map[string]bool) string {
	for pass := 1; pass <= 3; pass++ {
		if fid := matchRecheckTargetPass(cand, brief, used, pass); fid != "" {
			return fid
		}
	}
	return ""
}

func matchRecheckTargetPass(cand CandidateFinding, brief WorkItemBrief, used map[string]bool, pass int) string {
	if len(brief.RecheckTargets) == 0 {
		if pass == 1 && brief.RecheckFindingID != "" && !used[brief.RecheckFindingID] {
			return brief.RecheckFindingID
		}
		return ""
	}
	candClass := strings.ToLower(strings.TrimSpace(cand.VulnClass))
	candSym := strings.TrimSpace(cand.SymbolRef)
	candPath := normPath(cand.FilePath)
	candStart := max(cand.StartLine, 1)
	candEnd := max(cand.EndLine, candStart)

	eligible := func(t RecheckTarget) bool {
		if used[t.FindingID] || normPath(t.FilePath) != candPath {
			return false
		}
		if strings.ToLower(strings.TrimSpace(t.VulnClass)) != candClass {
			return false
		}
		// 双方都有明确符号且不一致时，严禁通过行距强行认领。
		if candSym != "" && t.SymbolRef != "" && candSym != t.SymbolRef {
			return false
		}
		return true
	}

	switch pass {
	case 1:
		// 1) 精确行范围匹配（同位置优先，避免 11/14 行候选抢占 10 行精确历史问题）。
		for _, t := range brief.RecheckTargets {
			if !eligible(t) {
				continue
			}
			tStart := max(t.StartLine, 1)
			tEnd := max(t.EndLine, tStart)
			if candStart == tStart && candEnd == tEnd {
				return t.FindingID
			}
		}
	case 2:
		// 2) 同符号且行范围重叠匹配。
		for _, t := range brief.RecheckTargets {
			if !eligible(t) || candSym == "" || t.SymbolRef == "" || candSym != t.SymbolRef {
				continue
			}
			tStart := max(t.StartLine, 1)
			tEnd := max(t.EndLine, tStart)
			if candStart <= tEnd && tStart <= candEnd {
				return t.FindingID
			}
		}
	case 3:
		// 3) 至少一方无符号时，仅取行距最近且 ≤5 行的唯一目标（绝不抢占精确相等项）。
		bestID := ""
		bestDist := 6
		tie := false
		for _, t := range brief.RecheckTargets {
			if !eligible(t) {
				continue
			}
			if candSym != "" && t.SymbolRef != "" {
				continue
			}
			tStart := max(t.StartLine, 1)
			tEnd := max(t.EndLine, tStart)
			overlap := candStart <= tEnd && tStart <= candEnd
			dist := absInt(candStart - tStart)
			if !overlap && dist > 5 {
				continue
			}
			if dist < bestDist {
				bestDist = dist
				bestID = t.FindingID
				tie = false
			} else if dist == bestDist {
				tie = true
			}
		}
		if tie {
			return ""
		}
		return bestID
	}
	return ""
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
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

func normPath(p string) string {
	return strings.ReplaceAll(strings.TrimPrefix(strings.TrimSpace(p), "./"), "\\", "/")
}

func normalizeSeverity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical", "high", "medium", "low", "info":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "medium"
	}
}
