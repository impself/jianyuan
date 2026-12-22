package coding

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const (
	defaultTokenBudget = 8000
	explicitMatchBoost = 200.0
	neighborBoost      = 30.0
)

// KnowledgeSnippet 是留给 S3-03 知识注入槽位的紧凑条目表示。
type KnowledgeSnippet struct {
	EntryID string `json:"entry_id"`
	Layer   string `json:"layer"`
	Title   string `json:"title"`
	Content string `json:"content"`
}

// SymbolSummary 描述排好序的文件内符号摘要。
type SymbolSummary struct {
	Path         string  `json:"path"`
	SymbolRef    string  `json:"symbol_ref"`
	Kind         string  `json:"kind"`
	Language     string  `json:"language"`
	StartLine    int     `json:"start_line"`
	EndLine      int     `json:"end_line"`
	Reachability string  `json:"reachability"`
	IsDeprecated bool    `json:"is_deprecated"`
	Score        float64 `json:"score"`
}

// FileSlice 表示按 P0/P2 优先级装配后的单个文件骨架条目。
type FileSlice struct {
	Path      string          `json:"path"`
	Reason    string          `json:"reason"` // mentioned | direct | neighbor | ranked
	Symbols   []SymbolSummary `json:"symbols"`
	EstTokens int             `json:"est_tokens"`
}

// FilteredItem 记录被静态可达性降权（而非硬屏蔽）的符号线索。
type FilteredItem struct {
	Path         string `json:"path"`
	SymbolRef    string `json:"symbol_ref"`
	Reachability string `json:"reachability"`
	Reason       string `json:"reason"`
}

// ContextRequest 描述一次上下文装配请求。
type ContextRequest struct {
	DB             *store.DB
	ProjectID      string
	RevisionID     string
	Query          string
	MentionedPaths []string
	Flags          FeatureFlags
	TokenBudget    int
	Signals        *RuntimeSignals
	L2Rules        []KnowledgeSnippet
	L3L4Snippets   []KnowledgeSnippet
}

// ContextBundle 是正交排序与预算裁剪后的上下文包。
type ContextBundle struct {
	ActiveFiles        []FileSlice        `json:"active_files"`
	DeprioritizedItems []FilteredItem     `json:"deprioritized_items"`
	IgnoredByUser      []string           `json:"ignored_by_user"`
	FilteredDenied     []string           `json:"filtered_denied"`
	L2Rules            []KnowledgeSnippet `json:"l2_rules"`
	L3L4Snippets       []KnowledgeSnippet `json:"l3_l4_snippets"`
	TotalEstTokens     int                `json:"total_est_tokens"`
	Bypassed           bool               `json:"bypassed"`
}

type rawSymbol struct {
	path, ref, kind, language, reachability string
	startLine, endLine                      int
	deprecated                              bool
}

// BuildContext 按 P0-P3 优先级和五档可达性装配编码上下文。
// 静态可达性绝不硬屏蔽任何代码；硬屏蔽严格限于 denied_paths（连 @ 显式引用也拒）与用户 context_ignore_paths（@ 可临时覆盖）。
func BuildContext(ctx context.Context, req ContextRequest) (*ContextBundle, error) {
	if req.DB == nil {
		return nil, errors.New("coding: db is required")
	}
	if strings.TrimSpace(req.ProjectID) == "" || strings.TrimSpace(req.RevisionID) == "" {
		return nil, errors.New("coding: project_id and revision_id are required")
	}
	project, err := req.DB.GetProject(ctx, req.ProjectID)
	if err != nil {
		return nil, err
	}
	revision, err := req.DB.GetRevision(ctx, req.RevisionID)
	if err != nil {
		return nil, err
	}
	if revision.ProjectID != project.ProjectID {
		return nil, fmt.Errorf("coding: revision does not belong to project: %w", workspace.ErrPathDenied)
	}
	deniedScope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	// 传入非 nil 切片，避免空忽略列表被 workspace.NewScope 回填默认禁读名单。
	ignoreRules := slices.Clone(project.ContextIgnorePaths)
	if ignoreRules == nil {
		ignoreRules = []string{}
	}
	ignoreScope, err := workspace.NewScope(project.RootPath, []string{"."}, ignoreRules)
	if err != nil {
		return nil, err
	}

	bundle := &ContextBundle{
		ActiveFiles:        []FileSlice{},
		DeprioritizedItems: []FilteredItem{},
		IgnoredByUser:      []string{},
		FilteredDenied:     []string{},
		L2Rules:            []KnowledgeSnippet{},
		L3L4Snippets:       []KnowledgeSnippet{},
	}
	budget := cmp.Or(req.TokenBudget, defaultTokenBudget)
	mentioned := make(map[string]bool, len(req.MentionedPaths))
	deniedSeen := map[string]bool{}
	ignoredSeen := map[string]bool{}
	recordDenied := func(rel string) {
		if !deniedSeen[rel] {
			deniedSeen[rel] = true
			bundle.FilteredDenied = append(bundle.FilteredDenied, rel)
		}
	}
	recordIgnored := func(rel string) {
		if !ignoredSeen[rel] {
			ignoredSeen[rel] = true
			bundle.IgnoredByUser = append(bundle.IgnoredByUser, rel)
		}
	}

	for _, raw := range req.MentionedPaths {
		rel := normalizeRelPath(raw)
		if rel == "" {
			continue
		}
		if deniedScope.Allows(rel, false) != nil {
			recordDenied(rel)
			continue
		}
		mentioned[rel] = true
	}

	if req.Flags.EnableKnowledge {
		// 严格按 P0-P3 预算隔离：L2 上限 25%，L3/L4 上限 20%，至少为代码摘要保留 55% 预算。
		l2Cap := budget * 25 / 100
		l3Cap := budget * 20 / 100
		var l2Used, l3Used int
		bundle.L2Rules, l2Used = trimKnowledgeToBudget(req.L2Rules, l2Cap)
		bundle.L3L4Snippets, l3Used = trimKnowledgeToBudget(req.L3L4Snippets, l3Cap)
		bundle.TotalEstTokens += l2Used + l3Used
	}

	// 关闭上下文排序开关时退化为 G0：仍拦截 denied_paths，但完全跳过符号查询与排序降权。
	if !req.Flags.EnableContextRanking {
		bundle.Bypassed = true
		for _, rel := range sortedKeys(mentioned) {
			slice := FileSlice{Path: rel, Reason: "mentioned", Symbols: []SymbolSummary{}, EstTokens: estimateTokens(rel) + 8}
			bundle.ActiveFiles = append(bundle.ActiveFiles, slice)
			bundle.TotalEstTokens += slice.EstTokens
		}
		slices.Sort(bundle.FilteredDenied)
		return bundle, nil
	}

	symbols, err := loadRevisionSymbols(ctx, req.DB, req.RevisionID)
	if err != nil {
		return nil, err
	}
	neighbors, err := loadNeighborFiles(ctx, req.DB, req.RevisionID, mentioned)
	if err != nil {
		return nil, err
	}

	tokens := queryTerms(req.Query)
	byFile := map[string][]SymbolSummary{}
	fileScore := map[string]float64{}
	fileReason := map[string]string{}

	for rel := range mentioned {
		byFile[rel] = []SymbolSummary{}
		fileReason[rel] = "mentioned"
	}

	for _, sym := range symbols {
		if deniedScope.Allows(sym.path, false) != nil {
			recordDenied(sym.path)
			continue
		}
		if !mentioned[sym.path] && ignoreScope.Allows(sym.path, false) != nil {
			recordIgnored(sym.path)
			continue
		}
		if sym.reachability == "unreferenced" || sym.reachability == "unreachable" {
			bundle.DeprioritizedItems = append(bundle.DeprioritizedItems, FilteredItem{
				Path:         sym.path,
				SymbolRef:    sym.ref,
				Reachability: sym.reachability,
				Reason:       sym.reachability,
			})
		}

		score := reachabilityWeight(sym.reachability) + req.Signals.Boost(sym.path, sym.ref)
		reason := "ranked"
		switch {
		case mentioned[sym.path]:
			reason = "mentioned"
		case matchesQuery(tokens, sym.path, sym.ref):
			score += explicitMatchBoost
			reason = "direct"
		case neighbors[sym.path]:
			score += neighborBoost
			reason = "neighbor"
		}
		summary := SymbolSummary{
			Path:         sym.path,
			SymbolRef:    sym.ref,
			Kind:         sym.kind,
			Language:     sym.language,
			StartLine:    sym.startLine,
			EndLine:      sym.endLine,
			Reachability: sym.reachability,
			IsDeprecated: sym.deprecated,
			Score:        score,
		}
		byFile[sym.path] = append(byFile[sym.path], summary)
		if score > fileScore[sym.path] {
			fileScore[sym.path] = score
		}
		if reasonPriority(reason) > reasonPriority(fileReason[sym.path]) {
			fileReason[sym.path] = reason
		}
	}

	candidates := make([]FileSlice, 0, len(byFile))
	for rel, syms := range byFile {
		slices.SortFunc(syms, func(a, b SymbolSummary) int {
			if c := cmp.Compare(b.Score, a.Score); c != 0 {
				return c
			}
			return cmp.Compare(a.StartLine, b.StartLine)
		})
		candidates = append(candidates, FileSlice{
			Path:      rel,
			Reason:    cmp.Or(fileReason[rel], "ranked"),
			Symbols:   syms,
			EstTokens: estimateSliceTokens(rel, syms),
		})
	}
	slices.SortFunc(candidates, func(a, b FileSlice) int {
		if a.Reason == "mentioned" && b.Reason != "mentioned" {
			return -1
		}
		if b.Reason == "mentioned" && a.Reason != "mentioned" {
			return 1
		}
		if c := cmp.Compare(fileScore[b.Path], fileScore[a.Path]); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})

	for _, slice := range candidates {
		if slice.Reason == "mentioned" || bundle.TotalEstTokens+slice.EstTokens <= budget {
			bundle.ActiveFiles = append(bundle.ActiveFiles, slice)
			bundle.TotalEstTokens += slice.EstTokens
		}
	}
	slices.Sort(bundle.FilteredDenied)
	slices.Sort(bundle.IgnoredByUser)
	slices.SortFunc(bundle.DeprioritizedItems, func(a, b FilteredItem) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.SymbolRef, b.SymbolRef)
	})
	return bundle, nil
}

func loadRevisionSymbols(ctx context.Context, db *store.DB, revisionID string) ([]rawSymbol, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT path, symbol_ref, kind, language,
		start_line, end_line, reachability, is_deprecated
		FROM symbols WHERE revision_id = ? ORDER BY path, start_line, symbol_ref`, revisionID)
	if err != nil {
		return nil, fmt.Errorf("coding: query symbols: %w", err)
	}
	defer rows.Close()
	var out []rawSymbol
	for rows.Next() {
		var sym rawSymbol
		if err := rows.Scan(&sym.path, &sym.ref, &sym.kind, &sym.language,
			&sym.startLine, &sym.endLine, &sym.reachability, &sym.deprecated); err != nil {
			return nil, fmt.Errorf("coding: scan symbol: %w", err)
		}
		out = append(out, sym)
	}
	return out, rows.Err()
}

func loadNeighborFiles(ctx context.Context, db *store.DB, revisionID string, mentioned map[string]bool) (map[string]bool, error) {
	neighbors := map[string]bool{}
	if len(mentioned) == 0 {
		return neighbors, nil
	}
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT caller_path, callee_path FROM symbol_edges WHERE revision_id = ?`, revisionID)
	if err != nil {
		return nil, fmt.Errorf("coding: query symbol edges: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var caller, callee string
		if err := rows.Scan(&caller, &callee); err != nil {
			return nil, fmt.Errorf("coding: scan symbol edge: %w", err)
		}
		if mentioned[caller] && !mentioned[callee] {
			neighbors[callee] = true
		}
		if mentioned[callee] && !mentioned[caller] {
			neighbors[caller] = true
		}
	}
	return neighbors, rows.Err()
}

func reachabilityWeight(tier string) float64 {
	switch tier {
	case "entry":
		return 100
	case "reachable":
		return 60
	case "unknown":
		return 50
	case "unreferenced":
		return 15
	case "unreachable":
		return 10
	default:
		return 50
	}
}

func reasonPriority(reason string) int {
	switch reason {
	case "mentioned":
		return 4
	case "direct":
		return 3
	case "neighbor":
		return 2
	case "ranked":
		return 1
	default:
		return 0
	}
}

func queryTerms(query string) []string {
	fields := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '/' || r == '-')
	})
	terms := make([]string, 0, len(fields))
	for _, f := range fields {
		if len([]rune(f)) >= 2 {
			terms = append(terms, f)
		}
	}
	return terms
}

func matchesQuery(terms []string, filePath, symbolRef string) bool {
	if len(terms) == 0 {
		return false
	}
	lowerPath := strings.ToLower(filePath)
	lowerRef := strings.ToLower(symbolRef)
	for _, term := range terms {
		if strings.Contains(lowerPath, term) || strings.Contains(lowerRef, term) {
			return true
		}
	}
	return false
}

func estimateTokens(text string) int {
	if text == "" {
		return 0
	}
	return max(1, (len(text)+3)/4)
}

func trimKnowledgeToBudget(items []KnowledgeSnippet, capTokens int) ([]KnowledgeSnippet, int) {
	if len(items) == 0 || capTokens <= 0 {
		return []KnowledgeSnippet{}, 0
	}
	out := make([]KnowledgeSnippet, 0, len(items))
	used := 0
	for _, item := range items {
		cost := estimateTokens(item.Title) + estimateTokens(item.Content)
		if used+cost <= capTokens {
			out = append(out, item)
			used += cost
			continue
		}
		remain := capTokens - used - estimateTokens(item.Title)
		if remain < 16 {
			continue
		}
		maxBytes := remain * 4
		if len(item.Content) > maxBytes {
			item.Content = truncateUTF8(item.Content, maxBytes) + "..."
		}
		cost = estimateTokens(item.Title) + estimateTokens(item.Content)
		if used+cost <= capTokens {
			out = append(out, item)
			used += cost
		}
		break
	}
	return out, used
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func estimateSliceTokens(rel string, syms []SymbolSummary) int {
	total := estimateTokens(rel) + 8
	for _, sym := range syms {
		total += estimateTokens(sym.SymbolRef) + estimateTokens(sym.Kind) + 6
	}
	return total
}

func normalizeRelPath(raw string) string {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
