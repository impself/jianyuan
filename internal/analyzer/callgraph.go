package analyzer

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const GraphDepth = 8

type GraphStats struct {
	Symbols, Edges                                       int
	Entry, Reachable, Unreferenced, Unreachable, Unknown int
}

type graphFile struct {
	path, language, pkg, goImport string
	imports                       map[string]string
	implicitGoImports             []string
	includes                      []string
}

type callSymbol struct {
	symbolFact
	file               *graphFile
	name, fullRef      string
	calls              []string
	unknown, fileLocal bool
	callable           bool
}

type reachability struct {
	state    string
	distance int
}

// BuildCallGraphAndReachability 只分析版本清单中当前仍获准读取且内容相符的源码。
func BuildCallGraphAndReachability(ctx context.Context, db *store.DB, projectID, revisionID string) (*GraphStats, error) {
	revision, scope, manifest, err := revisionSource(ctx, db, projectID, revisionID)
	if err != nil {
		return nil, err
	}
	if _, err := extractAndSave(ctx, db, revision, scope, manifest); err != nil {
		return nil, err
	}
	var snapshot string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT symbol_files_json FROM revisions WHERE revision_id = ?`, revisionID).
		Scan(&snapshot); err != nil {
		return nil, err
	}
	var files []analyzedFile
	if err := json.Unmarshal([]byte(snapshot), &files); err != nil {
		return nil, fmt.Errorf("analyzer: decode symbol files: %w", err)
	}
	modules, err := goModules(scope, manifest)
	if err != nil {
		return nil, err
	}
	var symbols []*callSymbol
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		locked := scope.WithRevisionFiles(map[string]string{file.Path: file.Hash})
		source, err := workspace.ReadAllowedFile(locked, file.Path, maxSourceBytes)
		if err != nil {
			return nil, fmt.Errorf("analyzer: read graph source %s: %w", file.Path, err)
		}
		found, err := parseCalls(ctx, file, source, modules)
		if err != nil {
			return nil, fmt.Errorf("analyzer: parse graph source %s: %w", file.Path, err)
		}
		symbols = append(symbols, found...)
	}
	edges, err := resolveCalls(ctx, symbols)
	if err != nil {
		return nil, err
	}
	states, stats := computeReachability(symbols, edges)
	if err := saveGraph(ctx, db, revisionID, snapshot, symbols, edges, states); err != nil {
		return nil, err
	}
	return stats, nil
}

func goModules(scope workspace.Scope, manifest []workspace.FileManifest) (map[string]string, error) {
	modules := make(map[string]string)
	for _, file := range manifest {
		if path.Base(file.Path) != "go.mod" || file.Bytes > maxSourceBytes || excludedSource(file.Path) {
			continue
		}
		locked := scope.WithRevisionFiles(map[string]string{file.Path: file.SHA256})
		source, err := workspace.ReadAllowedFile(locked, file.Path, maxSourceBytes)
		if err != nil {
			return nil, fmt.Errorf("analyzer: read module %s: %w", file.Path, err)
		}
		modules[path.Dir(file.Path)] = modfile.ModulePath(source)
	}
	return modules, nil
}

func packageImport(dir string, modules map[string]string) string {
	for parent := dir; ; parent = path.Dir(parent) {
		if module, found := modules[parent]; found {
			if module == "" || parent == dir {
				return module
			}
			relative := strings.TrimPrefix(dir, parent+"/")
			return module + "/" + relative
		}
		if parent == "." {
			return ""
		}
	}
}

func resolveCalls(ctx context.Context, symbols []*callSymbol) ([]SymbolEdge, error) {
	type key struct{ language, name string }
	index := make(map[key][]*callSymbol, len(symbols))
	for _, symbol := range symbols {
		if symbol.callable {
			k := key{languageFamily(symbol.file.language), lastPart(symbol.name)}
			index[k] = append(index[k], symbol)
		}
	}
	var edges []SymbolEdge
	for _, caller := range symbols {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(caller.calls) == 0 {
			continue
		}
		resolved := make(map[string]SymbolEdge)
		for _, call := range caller.calls {
			short := lastPart(call)
			if caller.file.language != "go" {
				short = lastPart(importedName(caller.file, call))
			}
			candidates := index[key{languageFamily(caller.file.language), short}]
			callee, confidence, unresolved := bindCall(caller, call, candidates)
			caller.unknown = caller.unknown || unresolved
			if callee == nil {
				continue
			}
			if previous, found := resolved[callee.fullRef]; found && previous.Confidence == "exact" {
				continue
			}
			resolved[callee.fullRef] = SymbolEdge{caller.file.path, caller.fullRef, callee.file.path, callee.fullRef, confidence}
		}
		for _, edge := range resolved {
			edges = append(edges, edge)
		}
	}
	slices.SortFunc(edges, func(a, b SymbolEdge) int {
		if n := strings.Compare(a.CallerRef, b.CallerRef); n != 0 {
			return n
		}
		return strings.Compare(a.CalleeRef, b.CalleeRef)
	})
	return edges, nil
}

func languageFamily(language string) string {
	if language == "cpp" {
		return "c"
	}
	return language
}

func computeReachability(symbols []*callSymbol, edges []SymbolEdge) (map[string]reachability, *GraphStats) {
	outgoing := make(map[string][]string)
	incoming := make(map[string]bool)
	for _, edge := range edges {
		outgoing[edge.CallerRef] = append(outgoing[edge.CallerRef], edge.CalleeRef)
		incoming[edge.CalleeRef] = true
	}
	distance := make(map[string]int)
	var queue []string
	for _, symbol := range symbols {
		if symbol.entry {
			distance[symbol.fullRef] = 0
			queue = append(queue, symbol.fullRef)
		}
	}
	for i := 0; i < len(queue); i++ {
		from := queue[i]
		for _, to := range outgoing[from] {
			if _, visited := distance[to]; !visited {
				// 只保留八跳以内的距离；后续遍历用于区分超限与断开。
				distance[to] = min(distance[from]+1, GraphDepth+1)
				queue = append(queue, to)
			}
		}
	}
	states := make(map[string]reachability, len(symbols))
	stats := &GraphStats{Symbols: len(symbols), Edges: len(edges)}
	for _, symbol := range symbols {
		ref := symbol.fullRef
		hops, found := distance[ref]
		switch {
		case symbol.unknown || hops > GraphDepth:
			states[ref] = reachability{"unknown", -1}
			stats.Unknown++
		case symbol.entry:
			states[ref] = reachability{"entry", 0}
			stats.Entry++
		case found:
			states[ref] = reachability{"reachable", hops}
			stats.Reachable++
		case incoming[ref]:
			states[ref] = reachability{"unreachable", -1}
			stats.Unreachable++
		default:
			states[ref] = reachability{"unreferenced", -1}
			stats.Unreferenced++
		}
	}
	return states, stats
}
