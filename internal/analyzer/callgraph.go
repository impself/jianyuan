package analyzer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

var (
	graphLockMu    sync.Mutex
	graphRevLocks  = map[string]*sync.Mutex{}
	graphBuiltMemo = map[string]string{}
)

// DirectoryGraph 保存纯内存分析出的目录符号、调用边与五档可达性（零落库）。
type DirectoryGraph struct {
	Symbols []ExtractedSymbol
	Edges   []SymbolEdge
	States  map[string]string // symbol_ref -> reachability
}

// EnsureCallGraph 按当前版本建立并复用符号与调用图索引：同版本已完成分析则直接返回，避免重复解析。
func EnsureCallGraph(ctx context.Context, db *store.DB, projectID, revisionID string) error {
	if db == nil {
		return errors.New("analyzer: db is required")
	}
	if strings.TrimSpace(projectID) == "" || strings.TrimSpace(revisionID) == "" {
		return errors.New("analyzer: project_id and revision_id are required")
	}
	lock := revisionGraphLock(revisionID)
	lock.Lock()
	defer lock.Unlock()

	graphLockMu.Lock()
	builtVer := graphBuiltMemo[revisionID]
	graphLockMu.Unlock()
	if builtVer == analyzerVersion {
		return nil
	}

	var version string
	var hasFiles bool
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT symbol_analyzer_version, symbol_files_json != '[]' AND symbol_files_json != '' FROM revisions WHERE revision_id = ? AND project_id = ?`,
		revisionID, projectID).Scan(&version, &hasFiles); err != nil {
		return err
	}
	if version == analyzerVersion {
		var ready bool
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM symbol_edges WHERE revision_id = ?)
			OR EXISTS (SELECT 1 FROM symbols WHERE revision_id = ? AND reachability != 'unknown')
			OR NOT EXISTS (SELECT 1 FROM symbols WHERE revision_id = ?)`,
			revisionID, revisionID, revisionID).Scan(&ready); err != nil {
			return err
		}
		if ready || !hasFiles {
			graphLockMu.Lock()
			graphBuiltMemo[revisionID] = analyzerVersion
			graphLockMu.Unlock()
			return nil
		}
	}

	if _, err := BuildCallGraphAndReachability(ctx, db, projectID, revisionID); err != nil {
		return err
	}
	graphLockMu.Lock()
	graphBuiltMemo[revisionID] = analyzerVersion
	graphLockMu.Unlock()
	return nil
}

// AnalyzeDirectoryGraph 对隔离目录（如 Worktree）做纯内存符号与调用图分析，不修改任何数据库记录。
func AnalyzeDirectoryGraph(ctx context.Context, dir string, allowedPaths, deniedPaths []string) (*DirectoryGraph, error) {
	wtScope, err := workspace.NewScope(dir, allowedPaths, deniedPaths)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(wtScope.RootPath())
	if err != nil {
		return nil, err
	}
	defer root.Close()

	var manifest []workspace.FileManifest
	var files []analyzedFile
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || wtScope.Allows(rel, true) != nil {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || wtScope.Allows(rel, false) != nil {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil || info.Size() > maxSourceBytes {
			return nil
		}
		norm := filepath.ToSlash(rel)
		if excludedSource(norm) {
			return nil
		}
		if path.Base(norm) == "go.mod" {
			manifest = append(manifest, workspace.FileManifest{Path: norm, Bytes: info.Size()})
			return nil
		}
		lang := sourceLanguage(norm)
		if lang == "" {
			return nil
		}
		src, readErr := workspace.ReadAllowedFile(wtScope, norm, maxSourceBytes)
		if readErr != nil {
			return nil
		}
		sum := sha256.Sum256(src)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		manifest = append(manifest, workspace.FileManifest{Path: norm, SHA256: digest, Bytes: info.Size()})
		files = append(files, analyzedFile{fileKey: fileKey{digest, lang}, Path: norm})
		return nil
	})
	if err != nil {
		return nil, err
	}
	modules, err := goModulesForDir(wtScope, manifest)
	if err != nil {
		return nil, err
	}
	fileHashes := make(map[string]string, len(files))
	for _, f := range files {
		fileHashes[f.Path] = f.Hash
	}
	var parsed []*callSymbol
	for _, file := range files {
		source, err := workspace.ReadAllowedFile(wtScope, file.Path, maxSourceBytes)
		if err != nil {
			continue
		}
		found, err := parseCalls(ctx, file, source, modules)
		if err != nil {
			return nil, fmt.Errorf("analyzer: parse worktree graph %s: %w", file.Path, err)
		}
		parsed = append(parsed, found...)
	}
	edges, err := resolveCalls(ctx, parsed)
	if err != nil {
		return nil, err
	}
	states, _ := computeReachability(parsed, edges)
	out := &DirectoryGraph{
		Symbols: make([]ExtractedSymbol, 0, len(parsed)),
		Edges:   edges,
		States:  make(map[string]string, len(parsed)),
	}
	for _, sym := range parsed {
		st := states[sym.fullRef]
		out.Symbols = append(out.Symbols, ExtractedSymbol{
			Path: sym.file.path, SymbolRef: sym.fullRef, Kind: sym.kind, Language: sym.file.language,
			StartLine: sym.startLine, EndLine: sym.endLine, FileHash: fileHashes[sym.file.path],
			IsEntry: sym.entry, IsDeprecated: sym.deprecated, ParseError: sym.parseError,
		})
		out.States[sym.fullRef] = st.state
	}
	return out, nil
}

func revisionGraphLock(revisionID string) *sync.Mutex {
	graphLockMu.Lock()
	defer graphLockMu.Unlock()
	m := graphRevLocks[revisionID]
	if m == nil {
		m = &sync.Mutex{}
		graphRevLocks[revisionID] = m
	}
	return m
}

func goModulesForDir(scope workspace.Scope, manifest []workspace.FileManifest) (map[string]string, error) {
	modules := make(map[string]string)
	for _, file := range manifest {
		if path.Base(file.Path) != "go.mod" || file.Bytes > maxSourceBytes || excludedSource(file.Path) {
			continue
		}
		source, err := workspace.ReadAllowedFile(scope, file.Path, maxSourceBytes)
		if err != nil {
			return nil, fmt.Errorf("analyzer: read module %s: %w", file.Path, err)
		}
		modules[path.Dir(file.Path)] = modfile.ModulePath(source)
	}
	return modules, nil
}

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
	graphLockMu.Lock()
	graphBuiltMemo[revisionID] = analyzerVersion
	graphLockMu.Unlock()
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
