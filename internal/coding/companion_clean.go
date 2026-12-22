package coding

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/gitws"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// SymbolSnapshot 是用于前后引用差值比对的轻量符号快照。
type SymbolSnapshot struct {
	Path         string `json:"path"`
	SymbolRef    string `json:"symbol_ref"`
	Kind         string `json:"kind"`
	StartLine    int    `json:"start_line"`
	EndLine      int    `json:"end_line"`
	Reachability string `json:"reachability"`
	IsEntry      bool   `json:"is_entry"`
}

// OrphanCandidate 描述由本次修改直接导致的孤立符号或无用导入。
type OrphanCandidate struct {
	Path      string `json:"path"`
	SymbolRef string `json:"symbol_ref"`
	Kind      string `json:"kind"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Reason    string `json:"reason"` // newly_unreferenced | newly_unreachable | unused_import
}

var (
	pySimpleImportRe = regexp.MustCompile(`^import\s+([A-Za-z_][A-Za-z0-9_.]*(?:\s+as\s+[A-Za-z_][A-Za-z0-9_]*)?)$`)
	pyFromImportRe   = regexp.MustCompile(`^from\s+[A-Za-z0-9_.]+\s+import\s+(.+)$`)
	goImportLineRe   = regexp.MustCompile(`^(?:([A-Za-z_][A-Za-z0-9_]*)\s+)?"([^"]+)"$`)
)

// DetectUnusedImports 检测 Python / Go 文件中因本次修改而变得不再使用的 import（仅报基线正在使用或本次新增却未使用的项）。
func DetectUnusedImports(relPath, baseContent, currContent string) []OrphanCandidate {
	ext := strings.ToLower(path.Ext(relPath))
	var baseImps, currImps []parsedImport
	switch ext {
	case ".py":
		baseImps = parsePythonImports(baseContent)
		currImps = parsePythonImports(currContent)
	case ".go":
		baseImps = parseGoImports(baseContent)
		currImps = parseGoImports(currContent)
	default:
		return []OrphanCandidate{}
	}
	baseUsed := make(map[string]bool, len(baseImps))
	for _, imp := range baseImps {
		if identifierUsedOutsideLine(baseContent, imp.alias, imp.line) {
			baseUsed[imp.alias] = true
		}
	}
	basePresent := make(map[string]bool, len(baseImps))
	for _, imp := range baseImps {
		basePresent[imp.alias] = true
	}
	var out []OrphanCandidate
	for _, imp := range currImps {
		if imp.alias == "_" || imp.alias == "*" {
			continue
		}
		if identifierUsedOutsideLine(currContent, imp.alias, imp.line) {
			continue
		}
		// 仅报“基线正在使用但本次变未用”或“本次新引入却未使用”，不误报历史遗留未用导入。
		if baseUsed[imp.alias] || !basePresent[imp.alias] {
			out = append(out, OrphanCandidate{
				Path:      relPath,
				SymbolRef: relPath + "::import:" + imp.alias,
				Kind:      "import",
				StartLine: imp.line,
				EndLine:   imp.line,
				Reason:    "unused_import",
			})
		}
	}
	if out == nil {
		return []OrphanCandidate{}
	}
	return out
}

type parsedImport struct {
	alias string
	line  int
}

func parsePythonImports(content string) []parsedImport {
	var out []parsedImport
	for i, raw := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if m := pySimpleImportRe.FindStringSubmatch(line); m != nil {
			alias := m[1]
			if _, after, ok := strings.Cut(alias, " as "); ok {
				alias = strings.TrimSpace(after)
			} else {
				alias, _, _ = strings.Cut(strings.TrimSpace(alias), ".")
			}
			out = append(out, parsedImport{alias: alias, line: i + 1})
			continue
		}
		if m := pyFromImportRe.FindStringSubmatch(line); m != nil {
			items := strings.Trim(m[1], "() ")
			for part := range strings.SplitSeq(items, ",") {
				item := strings.TrimSpace(part)
				if item == "" || item == "*" {
					continue
				}
				if _, after, ok := strings.Cut(item, " as "); ok {
					item = strings.TrimSpace(after)
				}
				out = append(out, parsedImport{alias: item, line: i + 1})
			}
		}
	}
	return out
}

func parseGoImports(content string) []parsedImport {
	var out []parsedImport
	inBlock := false
	for i, raw := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if commentIdx := strings.Index(line, "//"); commentIdx >= 0 {
			line = strings.TrimSpace(line[:commentIdx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "import (") {
			inBlock = true
			continue
		}
		if inBlock && line == ")" {
			inBlock = false
			continue
		}
		spec := ""
		switch {
		case inBlock:
			spec = line
		case strings.HasPrefix(line, "import "):
			spec = strings.TrimSpace(strings.TrimPrefix(line, "import "))
		default:
			continue
		}
		m := goImportLineRe.FindStringSubmatch(spec)
		if m == nil {
			continue
		}
		alias := m[1]
		if alias == "" {
			alias = path.Base(m[2])
		}
		if alias == "." || alias == "_" {
			continue
		}
		out = append(out, parsedImport{alias: alias, line: i + 1})
	}
	return out
}

func identifierUsedOutsideLine(content, ident string, skipLine int) bool {
	if ident == "" {
		return false
	}
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(ident) + `\b`)
	for i, raw := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		if i+1 == skipLine {
			continue
		}
		if re.MatchString(raw) {
			return true
		}
	}
	return false
}

// DetectNewlyOrphaned 仅标记改动前有静态引用、本次改动后归零或断链的非入口符号。
// 改动前就已入度为 0 的历史遗留死函数绝不出现在结果中。
func DetectNewlyOrphaned(baseSymbols, currSymbols []SymbolSnapshot, baseEdges, currEdges []analyzer.SymbolEdge) []OrphanCandidate {
	baseIn := countInDegree(baseEdges)
	currIn := countInDegree(currEdges)
	baseByRef := make(map[string]SymbolSnapshot, len(baseSymbols))
	for _, s := range baseSymbols {
		baseByRef[s.SymbolRef] = s
	}

	currByRef := make(map[string]SymbolSnapshot, len(currSymbols))
	for _, s := range currSymbols {
		currByRef[s.SymbolRef] = s
	}
	var out []OrphanCandidate
	for _, curr := range currSymbols {
		if curr.IsEntry || curr.Reachability == "entry" || curr.Reachability == "unknown" {
			continue
		}
		base, existed := baseByRef[curr.SymbolRef]
		if !existed || base.IsEntry {
			continue
		}
		switch {
		case baseIn[curr.SymbolRef] > 0 && currIn[curr.SymbolRef] == 0:
			out = append(out, OrphanCandidate{
				Path: curr.Path, SymbolRef: curr.SymbolRef, Kind: curr.Kind,
				StartLine: curr.StartLine, EndLine: curr.EndLine, Reason: "newly_unreferenced",
			})
		case (base.Reachability == "reachable" || base.Reachability == "entry") && curr.Reachability == "unreachable":
			out = append(out, OrphanCandidate{
				Path: curr.Path, SymbolRef: curr.SymbolRef, Kind: curr.Kind,
				StartLine: curr.StartLine, EndLine: curr.EndLine, Reason: "newly_unreachable",
			})
		}
	}
	// 基线中有调用、本次修改后既无调用又被删除的非入口符号，其删除 Hunk 同样应归入 cleanup 分组。
	for _, base := range baseSymbols {
		if base.IsEntry || base.Reachability == "entry" || base.Reachability == "unknown" {
			continue
		}
		if _, stillExists := currByRef[base.SymbolRef]; stillExists {
			continue
		}
		if baseIn[base.SymbolRef] > 0 && currIn[base.SymbolRef] == 0 {
			out = append(out, OrphanCandidate{
				Path: base.Path, SymbolRef: base.SymbolRef, Kind: base.Kind,
				StartLine: base.StartLine, EndLine: base.EndLine, Reason: "removed_symbol",
			})
		}
	}
	slices.SortFunc(out, func(a, b OrphanCandidate) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.SymbolRef, b.SymbolRef)
	})
	if out == nil {
		return []OrphanCandidate{}
	}
	return out
}

// DetectNewlyOrphanedRevisions 从 SQLite 读取基线与新版本的符号和调用边并执行增量孤立检测。
func DetectNewlyOrphanedRevisions(ctx context.Context, db *store.DB, projectID, baseRevID, currRevID string) ([]OrphanCandidate, error) {
	if db == nil {
		return nil, errors.New("coding: db is required")
	}
	for _, revID := range []string{baseRevID, currRevID} {
		rev, err := db.GetRevision(ctx, revID)
		if err != nil {
			return nil, err
		}
		if rev.ProjectID != projectID {
			return nil, fmt.Errorf("coding: revision %s does not belong to project: %w", revID, workspace.ErrPathDenied)
		}
	}
	baseSyms, err := loadSnapshots(ctx, db, baseRevID)
	if err != nil {
		return nil, err
	}
	currSyms, err := loadSnapshots(ctx, db, currRevID)
	if err != nil {
		return nil, err
	}
	baseEdges, err := loadEdges(ctx, db, baseRevID)
	if err != nil {
		return nil, err
	}
	currEdges, err := loadEdges(ctx, db, currRevID)
	if err != nil {
		return nil, err
	}
	return DetectNewlyOrphaned(baseSyms, currSyms, baseEdges, currEdges), nil
}

// TagCleanupHunks 将删改范围命中本次致死孤立符号的 Diff Hunk 独立标记为 cleanup 分组，
// 其余功能 Hunk 保持 feature 分组，供 Monaco 审批面板分别勾选。
func TagCleanupHunks(files []gitws.FileDiff, candidates []OrphanCandidate) ([]gitws.FileDiff, []string) {
	byPath := map[string][][2]int{}
	for _, c := range candidates {
		if c.Reason == "removed_symbol" {
			byPath[c.Path] = append(byPath[c.Path], [2]int{c.StartLine, c.EndLine})
		}
	}
	updated := slices.Clone(files)
	var cleanupIDs []string
	for i := range updated {
		fileCands := byPath[updated[i].Path]
		if len(fileCands) == 0 {
			continue
		}
		updated[i].Hunks = nil
		for _, h := range files[i].Hunks {
			for _, part := range h.PartitionCleanup(fileCands) {
				part.Index = len(updated[i].Hunks) + 1
				updated[i].Hunks = append(updated[i].Hunks, part)
				if part.Group == gitws.GroupCleanup {
					cleanupIDs = append(cleanupIDs, part.ID)
				}
			}
		}
	}
	return updated, cleanupIDs
}

func countInDegree(edges []analyzer.SymbolEdge) map[string]int {
	in := make(map[string]int, len(edges))
	for _, e := range edges {
		if e.CallerRef == e.CalleeRef {
			continue
		}
		in[e.CalleeRef]++
	}
	return in
}

func loadSnapshots(ctx context.Context, db *store.DB, revisionID string) ([]SymbolSnapshot, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT path, symbol_ref, kind, start_line, end_line, reachability, is_entry
		FROM symbols WHERE revision_id = ? ORDER BY path, start_line, symbol_ref`, revisionID)
	if err != nil {
		return nil, fmt.Errorf("coding: query symbol snapshots: %w", err)
	}
	defer rows.Close()
	var out []SymbolSnapshot
	for rows.Next() {
		var s SymbolSnapshot
		if err := rows.Scan(&s.Path, &s.SymbolRef, &s.Kind, &s.StartLine, &s.EndLine, &s.Reachability, &s.IsEntry); err != nil {
			return nil, fmt.Errorf("coding: scan symbol snapshot: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func loadEdges(ctx context.Context, db *store.DB, revisionID string) ([]analyzer.SymbolEdge, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT caller_path, caller_ref, callee_path, callee_ref, confidence
		FROM symbol_edges WHERE revision_id = ?`, revisionID)
	if err != nil {
		return nil, fmt.Errorf("coding: query edges: %w", err)
	}
	defer rows.Close()
	var out []analyzer.SymbolEdge
	for rows.Next() {
		var e analyzer.SymbolEdge
		if err := rows.Scan(&e.CallerPath, &e.CallerRef, &e.CalleePath, &e.CalleeRef, &e.Confidence); err != nil {
			return nil, fmt.Errorf("coding: scan edge: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
