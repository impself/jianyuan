package audit

import (
	"context"
	"slices"
	"strings"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const (
	maxCrossFileRefsPerItem = 12
	maxSharedSecurityHubs   = 6
	maxBusinessRelatedFiles = 5
	maxAuditObjectives      = 8
	maxHubExcerptLines      = 10
)

// CrossFileSymbolRef 描述与当前工作项直接相连的 1 跳跨文件上游调用者或下游被调用者摘要。
type CrossFileSymbolRef struct {
	Direction  string `json:"direction"` // caller | callee
	SymbolRef  string `json:"symbol_ref"`
	FilePath   string `json:"file_path"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	Confidence string `json:"confidence,omitempty"`
	Signature  string `json:"signature,omitempty"`
}

// SecurityHubSummary 描述项目内高频公共组件/安全关键封装的确定性摘要（零 LLM 幻觉，仅喂给 Hunter 减少重复读盘，严禁喂给 Verifier）。
type SecurityHubSummary struct {
	SymbolRef string `json:"symbol_ref"`
	FilePath  string `json:"file_path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	FileHash  string `json:"file_hash"`
	InDegree  int    `json:"in_degree"`
	Category  string `json:"category"` // auth | sanitizer | data_exec | shared_hub
	Excerpt   string `json:"excerpt,omitempty"`
}

type revisionGraphCache struct {
	fileHashByPath map[string]string
	fileLinesCache map[string][]string
	scope          workspace.Scope
	hasScope       bool
	symMeta        map[string]symSpan
	edges          []crossEdge
	securityHubs   []SecurityHubSummary
}

type symSpan struct {
	path      string
	startLine int
	endLine   int
	fileHash  string
}

type crossEdge struct {
	callerPath string
	callerRef  string
	calleePath string
	calleeRef  string
	confidence string
}

// loadRevisionGraphCache 在阶段 0-1 规划期间一次性确定性加载本 revision 的符号跨度、跨文件调用边与公共热点安全组件摘要。
func loadRevisionGraphCache(ctx context.Context, db *store.DB, project *store.Project, revisionID string, files []analyzer.FileProfile) *revisionGraphCache {
	c := &revisionGraphCache{
		fileHashByPath: make(map[string]string, len(files)),
		fileLinesCache: map[string][]string{},
		symMeta:        map[string]symSpan{},
	}
	for _, f := range files {
		c.fileHashByPath[normPath(f.Path)] = f.FileHash
	}
	if project != nil {
		if sc, err := workspace.ScopeOf(project); err == nil {
			c.scope = sc.WithRevisionFiles(c.fileHashByPath)
			c.hasScope = true
		}
	}
	if db == nil || strings.TrimSpace(revisionID) == "" {
		return c
	}

	if rows, err := db.ReadDB().QueryContext(ctx, `SELECT path, symbol_ref, start_line, end_line, file_hash
		FROM symbols WHERE revision_id = ?`, revisionID); err == nil {
		for rows.Next() {
			var p, ref, fh string
			var sl, el int
			if rows.Scan(&p, &ref, &sl, &el, &fh) == nil {
				np := normPath(p)
				c.symMeta[ref] = symSpan{path: np, startLine: sl, endLine: el, fileHash: fh}
			}
		}
		_ = rows.Close()
	}

	if rows, err := db.ReadDB().QueryContext(ctx, `SELECT caller_path, caller_ref, callee_path, callee_ref, confidence
		FROM symbol_edges WHERE revision_id = ? AND caller_path != callee_path`, revisionID); err == nil {
		for rows.Next() {
			var e crossEdge
			if rows.Scan(&e.callerPath, &e.callerRef, &e.calleePath, &e.calleeRef, &e.confidence) == nil {
				e.callerPath = normPath(e.callerPath)
				e.calleePath = normPath(e.calleePath)
				c.edges = append(c.edges, e)
			}
		}
		_ = rows.Close()
	}

	c.securityHubs = c.buildSharedSecurityHubs()
	return c
}

func (c *revisionGraphCache) readLines(relPath string) []string {
	np := normPath(relPath)
	if lines, ok := c.fileLinesCache[np]; ok {
		return lines
	}
	if !c.hasScope {
		c.fileLinesCache[np] = nil
		return nil
	}
	data, err := workspace.ReadAllowedFile(c.scope, np, maxSliceReadBytes)
	if err != nil {
		c.fileLinesCache[np] = nil
		return nil
	}
	lines := strings.Split(string(data), "\n")
	c.fileLinesCache[np] = lines
	return lines
}

func (c *revisionGraphCache) lineExcerpt(relPath string, startLine, endLine, maxLines int) string {
	lines := c.readLines(relPath)
	if len(lines) == 0 || startLine < 1 {
		return ""
	}
	s := min(startLine, len(lines))
	e := endLine
	if e < s || e > len(lines) {
		e = len(lines)
	}
	if maxLines > 0 && e-s+1 > maxLines {
		e = s + maxLines - 1
	}
	var b strings.Builder
	for i := s; i <= e; i++ {
		if i > s {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimRight(lines[i-1], "\r"))
	}
	return strings.TrimSpace(b.String())
}

// buildSharedSecurityHubs 确定性识别项目公共热点组件（跨文件入度 >= 2 或命中安全关键命名模式），按优先级取 Top-6。
func (c *revisionGraphCache) buildSharedSecurityHubs() []SecurityHubSummary {
	inDegreeByRef := map[string]int{}
	callersByRef := map[string]map[string]bool{}
	for _, e := range c.edges {
		if _, ok := c.fileHashByPath[e.calleePath]; !ok {
			continue
		}
		if callersByRef[e.calleeRef] == nil {
			callersByRef[e.calleeRef] = map[string]bool{}
		}
		if !callersByRef[e.calleeRef][e.callerPath] {
			callersByRef[e.calleeRef][e.callerPath] = true
			inDegreeByRef[e.calleeRef]++
		}
	}

	type rankedHub struct {
		hub   SecurityHubSummary
		score int
	}
	var ranked []rankedHub
	for ref, meta := range c.symMeta {
		if _, ok := c.fileHashByPath[meta.path]; !ok {
			continue
		}
		inDeg := inDegreeByRef[ref]
		cat, secBonus := classifySecurityHub(meta.path, ref)
		if secBonus == 0 && inDeg < 2 {
			continue
		}
		if cat == "" {
			cat = "shared_hub"
		}
		score := secBonus + inDeg*15
		ranked = append(ranked, rankedHub{
			score: score,
			hub: SecurityHubSummary{
				SymbolRef: ref,
				FilePath:  meta.path,
				StartLine: meta.startLine,
				EndLine:   meta.endLine,
				FileHash:  meta.fileHash,
				InDegree:  inDeg,
				Category:  cat,
				Excerpt:   c.lineExcerpt(meta.path, meta.startLine, meta.endLine, maxHubExcerptLines),
			},
		})
	}
	slices.SortFunc(ranked, func(a, b rankedHub) int {
		if a.score != b.score {
			return b.score - a.score
		}
		if a.hub.InDegree != b.hub.InDegree {
			return b.hub.InDegree - a.hub.InDegree
		}
		return strings.Compare(a.hub.SymbolRef, b.hub.SymbolRef)
	})
	if len(ranked) > maxSharedSecurityHubs {
		ranked = ranked[:maxSharedSecurityHubs]
	}
	out := make([]SecurityHubSummary, 0, len(ranked))
	for _, r := range ranked {
		out = append(out, r.hub)
	}
	return out
}

// crossFileContextFor 返回与指定文件（或大文件内的符号簇）直接相连的 1 跳跨文件 caller/callee 摘要。
func (c *revisionGraphCache) crossFileContextFor(filePath string, cluster map[string]bool) []CrossFileSymbolRef {
	np := normPath(filePath)
	type scoredRef struct {
		ref   CrossFileSymbolRef
		score int
	}
	seen := map[string]bool{}
	var list []scoredRef
	add := func(dir, symRef, fp, conf string) {
		if fp == np {
			return
		}
		if _, ok := c.fileHashByPath[fp]; !ok {
			return
		}
		key := dir + "\x00" + symRef
		if seen[key] {
			return
		}
		seen[key] = true
		meta := c.symMeta[symRef]
		_, secBonus := classifySecurityHub(fp, symRef)
		sc := secBonus
		if conf == "exact" {
			sc += 10
		}
		if dir == "caller" {
			sc += 5
		}
		list = append(list, scoredRef{
			score: sc,
			ref: CrossFileSymbolRef{
				Direction:  dir,
				SymbolRef:  symRef,
				FilePath:   fp,
				StartLine:  meta.startLine,
				EndLine:    meta.endLine,
				Confidence: conf,
				Signature:  c.lineExcerpt(fp, meta.startLine, meta.startLine, 1),
			},
		})
	}
	for _, e := range c.edges {
		if e.callerPath == np && (len(cluster) == 0 || cluster[e.callerRef]) {
			add("callee", e.calleeRef, e.calleePath, e.confidence)
		}
		if e.calleePath == np && (len(cluster) == 0 || cluster[e.calleeRef]) {
			add("caller", e.callerRef, e.callerPath, e.confidence)
		}
	}
	slices.SortFunc(list, func(a, b scoredRef) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.ref.SymbolRef, b.ref.SymbolRef)
	})
	if len(list) > maxCrossFileRefsPerItem {
		list = list[:maxCrossFileRefsPerItem]
	}
	out := make([]CrossFileSymbolRef, 0, len(list))
	for _, item := range list {
		out = append(out, item.ref)
	}
	return out
}

// businessRelatedFiles 聚合与当前文件处于同一业务敏感面或有 1 跳跨文件调用关联的文件清单（最多 5 个），
// 让 Hunter 在执行业务专项审计时具备跨接口/跨模块业务状态机视野，而不破坏细粒度文件覆盖统计。
func (c *revisionGraphCache) businessRelatedFiles(filePath string, bizFiles map[string]bool, crossRefs []CrossFileSymbolRef) []string {
	np := normPath(filePath)
	var out []string
	add := func(p string) {
		p = normPath(p)
		if p == "" || p == np || slices.Contains(out, p) || len(out) >= maxBusinessRelatedFiles {
			return
		}
		out = append(out, p)
	}
	// 优先加入与当前文件存在直接跨文件调用关系的关联文件（如中间件/鉴权/共享服务）。
	for _, ref := range crossRefs {
		add(ref.FilePath)
	}
	// 再补充同属业务敏感前缀集的其他文件，支持跨平行接口的业务逻辑/状态机越权检查。
	if bizFiles[np] {
		peers := make([]string, 0, len(bizFiles))
		for p := range bizFiles {
			if p != np {
				peers = append(peers, p)
			}
		}
		slices.Sort(peers)
		for _, p := range peers {
			add(p)
		}
	}
	return out
}

func classifySecurityHub(filePath, symRef string) (string, int) {
	lower := strings.ToLower(filePath + " " + symRef)
	switch {
	case containsAny(lower, "auth", "jwt", "token", "session", "perm", "rbac", "acl", "middleware", "guard", "login", "verify_"):
		return "auth", 40
	case containsAny(lower, "sanitize", "validate", "filter", "escape", "clean", "whitelist", "check_"):
		return "sanitizer", 35
	case containsAny(lower, "sql", "query", "exec", "crypto", "encrypt", "decrypt", "sign", "pay", "settle", "transfer"):
		return "data_exec", 30
	default:
		return "", 0
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// extractAuditObjectives 从业务规则文档中提取结构化安全/业务检查目标（解耦审计目标与单文件切片）。
func extractAuditObjectives(bizDoc string) []string {
	if strings.TrimSpace(bizDoc) == "" {
		return nil
	}
	var out []string
	for _, rawLine := range strings.Split(bizDoc, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "---" || strings.HasPrefix(line, "[项目已激活") || strings.HasPrefix(line, "```") {
			continue
		}
		line = strings.TrimLeft(line, "#-*• ")
		line = strings.TrimSpace(line)
		if len([]rune(line)) < 6 {
			continue
		}
		if runes := []rune(line); len(runes) > 160 {
			line = string(runes[:160]) + "..."
		}
		if !slices.Contains(out, line) {
			out = append(out, line)
			if len(out) >= maxAuditObjectives {
				break
			}
		}
	}
	return out
}
