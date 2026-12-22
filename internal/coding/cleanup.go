package coding

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// CleanupClue 描述代码库大扫除产出的一条只读核验线索（绝不自动删改代码）。
type CleanupClue struct {
	Category   string `json:"category"`   // orphan_file | unreferenced_symbol | unreachable_island | deprecated | duplicate_cluster
	Confidence string `json:"confidence"` // high | medium
	Path       string `json:"path"`
	SymbolRef  string `json:"symbol_ref,omitempty"`
	RelatedRef string `json:"related_ref,omitempty"`
	Reason     string `json:"reason"`
	Evidence   string `json:"evidence"`
}

// CleanupReport 是纯只读代码大扫除结果；必须由人工勾选后才进入 Worktree 清理审批。
type CleanupReport struct {
	ProjectID  string        `json:"project_id"`
	RevisionID string        `json:"revision_id"`
	ReadOnly   bool          `json:"read_only"`
	Clues      []CleanupClue `json:"clues"`
	Protected  []string      `json:"protected"`
}

// ScanTechnicalDebt 执行只读扫描：孤儿文件、未引用/不可达孤岛、废弃接口与高相似重复函数簇。
// 测试文件、构建脚本、含动态调用线索模块均受保护，且本函数绝不修改任何磁盘文件。
func ScanTechnicalDebt(ctx context.Context, db *store.DB, projectID, revisionID string) (*CleanupReport, error) {
	if db == nil {
		return nil, errors.New("coding: db is required")
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	rev, err := db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	if rev.ProjectID != project.ProjectID {
		return nil, fmt.Errorf("coding: revision does not belong to project: %w", workspace.ErrPathDenied)
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	manifest, err := workspace.ReadManifest(ctx, db, rev)
	if err != nil {
		return nil, err
	}
	fileDigests := make(map[string]string, len(manifest))
	for _, f := range manifest {
		fileDigests[f.Path] = f.SHA256
	}
	symbols, err := loadRevisionSymbols(ctx, db, revisionID)
	if err != nil {
		return nil, err
	}
	edges, err := loadEdges(ctx, db, revisionID)
	if err != nil {
		return nil, err
	}

	crossInByFile := map[string]int{}
	for _, e := range edges {
		if e.CallerPath != e.CalleePath {
			crossInByFile[e.CalleePath]++
		}
	}
	dynamicFile := map[string]bool{}
	byFile := map[string][]rawSymbol{}
	for _, sym := range symbols {
		if scope.Allows(sym.path, false) != nil {
			continue
		}
		byFile[sym.path] = append(byFile[sym.path], sym)
		if sym.reachability == "unknown" {
			dynamicFile[sym.path] = true
		}
	}

	report := &CleanupReport{
		ProjectID:  projectID,
		RevisionID: revisionID,
		ReadOnly:   true,
		Clues:      []CleanupClue{},
		Protected:  []string{},
	}
	protectedSeen := map[string]bool{}
	markProtected := func(rel string) {
		if !protectedSeen[rel] {
			protectedSeen[rel] = true
			report.Protected = append(report.Protected, rel)
		}
	}

	// 1) 孤儿文件与 2) 零入度/循环孤岛与 3) @deprecated
	fileOrder := make([]string, 0, len(byFile))
	for rel := range byFile {
		fileOrder = append(fileOrder, rel)
	}
	slices.Sort(fileOrder)
	for _, rel := range fileOrder {
		syms := byFile[rel]
		if isProtectedDebtPath(rel) {
			markProtected(rel)
			continue
		}
		hasEntry := slices.ContainsFunc(syms, func(s rawSymbol) bool { return s.reachability == "entry" })
		if !hasEntry && len(syms) > 0 && crossInByFile[rel] == 0 {
			conf := "high"
			if dynamicFile[rel] {
				conf = "medium"
			}
			report.Clues = append(report.Clues, CleanupClue{
				Category:   "orphan_file",
				Confidence: conf,
				Path:       rel,
				Reason:     "文件内符号均非入口且无跨文件静态引用",
				Evidence:   fmt.Sprintf("symbols=%d cross_file_in=0 dynamic=%v", len(syms), dynamicFile[rel]),
			})
		}
		for _, sym := range syms {
			if sym.deprecated {
				report.Clues = append(report.Clues, CleanupClue{
					Category:   "deprecated",
					Confidence: "medium",
					Path:       sym.path,
					SymbolRef:  sym.ref,
					Reason:     "标记了 @deprecated 声明，需核对线上调用后决定是否退场",
					Evidence:   fmt.Sprintf("reachability=%s lines=%d-%d", sym.reachability, sym.startLine, sym.endLine),
				})
			}
			switch sym.reachability {
			case "unreferenced":
				conf := "high"
				if dynamicFile[rel] {
					conf = "medium"
				}
				report.Clues = append(report.Clues, CleanupClue{
					Category:   "unreferenced_symbol",
					Confidence: conf,
					Path:       sym.path,
					SymbolRef:  sym.ref,
					Reason:     "静态调用图入度为 0",
					Evidence:   fmt.Sprintf("lines=%d-%d dynamic_file=%v", sym.startLine, sym.endLine, dynamicFile[rel]),
				})
			case "unreachable":
				report.Clues = append(report.Clues, CleanupClue{
					Category:   "unreachable_island",
					Confidence: "high",
					Path:       sym.path,
					SymbolRef:  sym.ref,
					Reason:     "存在内部引用但与全部已知入口不连通（循环孤岛）",
					Evidence:   fmt.Sprintf("lines=%d-%d", sym.startLine, sym.endLine),
				})
			}
		}
	}

	// 4) 明显重复函数簇（基于函数体去空白/去注释的规范化 SHA-256，≥ 5 行有效体）
	dupIndex := map[string]rawSymbol{}
	for _, rel := range fileOrder {
		if isProtectedDebtPath(rel) {
			continue
		}
		digest, ok := fileDigests[rel]
		if !ok {
			continue
		}
		raw, err := workspace.ReadAllowedFile(scope.WithRevisionFiles(map[string]string{rel: digest}), rel, 2<<20)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		for _, sym := range byFile[rel] {
			if sym.kind != "function" && sym.kind != "method" {
				continue
			}
			fp, ok := normalizedBodyFingerprint(lines, sym.startLine, sym.endLine)
			if !ok {
				continue
			}
			if prev, exists := dupIndex[fp]; exists && prev.ref != sym.ref {
				report.Clues = append(report.Clues, CleanupClue{
					Category:   "duplicate_cluster",
					Confidence: "medium",
					Path:       sym.path,
					SymbolRef:  sym.ref,
					RelatedRef: prev.ref,
					Reason:     "函数体规范化结构与已有函数高度一致，建议人工确认是否合并复用",
					Evidence:   fmt.Sprintf("fingerprint=%s lines=%d-%d", fp[:12], sym.startLine, sym.endLine),
				})
			} else {
				dupIndex[fp] = sym
			}
		}
	}

	slices.Sort(report.Protected)
	slices.SortFunc(report.Clues, func(a, b CleanupClue) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Category, b.Category); c != 0 {
			return c
		}
		return cmp.Compare(a.SymbolRef, b.SymbolRef)
	})
	return report, nil
}

func isProtectedDebtPath(rel string) bool {
	norm := strings.ToLower(strings.ReplaceAll(rel, "\\", "/"))
	base := path.Base(norm)
	if strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, "_test.py") || strings.Contains(base, ".test.") ||
		strings.Contains(norm, "/tests/") || strings.HasPrefix(norm, "tests/") {
		return true
	}
	switch base {
	case "makefile", "cmakelists.txt", "setup.py", "pyproject.toml", "conftest.py", "build.go":
		return true
	}
	return false
}

func normalizedBodyFingerprint(lines []string, startLine, endLine int) (string, bool) {
	if startLine <= 0 || endLine < startLine || startLine > len(lines) {
		return "", false
	}
	end := min(endLine, len(lines))
	var norm []string
	// 从定义行下一行开始比对函数体，忽略函数名差异。
	for i := startLine; i < end; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if isTrivialOrCommentLine(trimmed) {
			continue
		}
		norm = append(norm, strings.Join(strings.Fields(trimmed), " "))
	}
	if len(norm) < 5 {
		return "", false
	}
	sum := sha256.Sum256([]byte(strings.Join(norm, "\n")))
	return hex.EncodeToString(sum[:]), true
}
