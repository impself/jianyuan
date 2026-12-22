package coding

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const defaultReuseLimit = 10

// ReusableSymbol 是写前复用召回返回的活跃公共封装摘要（已过滤 is_deprecated=1 与禁读路径）。
type ReusableSymbol struct {
	Path         string  `json:"path"`
	SymbolRef    string  `json:"symbol_ref"`
	Kind         string  `json:"kind"`
	Language     string  `json:"language"`
	StartLine    int     `json:"start_line"`
	EndLine      int     `json:"end_line"`
	Reachability string  `json:"reachability"`
	Score        float64 `json:"score"`
}

// FindReusableSymbols 基于 L1 符号表召回可复用符号，显式抑制 is_deprecated=1 的旧接口。
// 该抑制仅作用于写前复用推荐；read_file 对废弃代码仍保持完全可读。
func FindReusableSymbols(ctx context.Context, db *store.DB, projectID, revisionID, intent, targetDir string, limit int) ([]ReusableSymbol, error) {
	if db == nil {
		return nil, errors.New("coding: db is required")
	}
	if strings.TrimSpace(intent) == "" {
		return nil, errors.New("coding: intent is required")
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	revision, err := db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	if revision.ProjectID != project.ProjectID {
		return nil, fmt.Errorf("coding: revision does not belong to project: %w", workspace.ErrPathDenied)
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}

	symbols, err := loadRevisionSymbols(ctx, db, revisionID)
	if err != nil {
		return nil, err
	}
	terms := queryTerms(intent)
	normDir := normalizeRelPath(targetDir)
	capN := min(max(cmp.Or(limit, defaultReuseLimit), 1), 50)

	var candidates []ReusableSymbol
	for _, sym := range symbols {
		if sym.deprecated {
			continue
		}
		if scope.Allows(sym.path, false) != nil {
			continue
		}
		score := reuseScore(sym, terms, normDir)
		if len(terms) > 0 && score == 0 {
			continue
		}
		candidates = append(candidates, ReusableSymbol{
			Path:         sym.path,
			SymbolRef:    sym.ref,
			Kind:         sym.kind,
			Language:     sym.language,
			StartLine:    sym.startLine,
			EndLine:      sym.endLine,
			Reachability: sym.reachability,
			Score:        score,
		})
	}
	slices.SortFunc(candidates, func(a, b ReusableSymbol) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.StartLine, b.StartLine)
	})
	if len(candidates) > capN {
		candidates = candidates[:capN]
	}
	if candidates == nil {
		return []ReusableSymbol{}, nil
	}
	return candidates, nil
}

func reuseScore(sym rawSymbol, terms []string, targetDir string) float64 {
	lowerPath := strings.ToLower(sym.path)
	lowerRef := strings.ToLower(sym.ref)
	matched := 0
	for _, term := range terms {
		if strings.Contains(lowerRef, term) {
			matched += 3
		} else if strings.Contains(lowerPath, term) {
			matched += 1
		}
	}
	if len(terms) > 0 && matched == 0 {
		return 0
	}
	score := float64(matched*10) + reachabilityWeight(sym.reachability)*0.2
	if targetDir != "" {
		dir := path.Dir(sym.path)
		if dir == targetDir || strings.HasPrefix(sym.path, targetDir+"/") {
			score += 15
		}
	}
	if isCommonHelperPath(lowerPath) {
		score += 8
	}
	return score
}

func isCommonHelperPath(lowerPath string) bool {
	for seg := range strings.SplitSeq(lowerPath, "/") {
		switch seg {
		case "util", "utils", "common", "shared", "helpers", "helper", "lib", "pkg", "internal":
			return true
		}
	}
	return false
}
