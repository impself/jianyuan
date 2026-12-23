package analyzer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	sitter "github.com/tree-sitter/go-tree-sitter"

	"yuanjian/internal/sandbox"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// Stage0AnalyzerVersion 标记阶段 0 AST/Sink/污点分析缓存键版本。
const Stage0AnalyzerVersion = "stage0-v1"

// AnalyzeOpts 配置阶段 0 静态分析流水线（严禁引入任何 LLM 调用）。
type AnalyzeOpts struct {
	EnableSemgrep  bool
	SandboxRunner  *sandbox.Runner
	SemgrepRuleset string
	SemgrepImage   string
	TaskID         string
}

// StaticAnalysisBundle 汇总一个锁定版本的全部确定性阶段 0 静态结果。
type StaticAnalysisBundle struct {
	ProjectID            string        `json:"project_id"`
	RevisionID           string        `json:"revision_id"`
	AnalyzerVersion      string        `json:"analyzer_version"`
	Files                []FileProfile `json:"files"`
	SkippedFiles         int           `json:"skipped_files"`
	CacheHits            int           `json:"cache_hits"`
	SemgrepSkippedReason string        `json:"semgrep_skipped_reason,omitempty"`
	SemgrepExecutionID   string        `json:"semgrep_execution_id,omitempty"`
	TotalEntrypoints     int           `json:"total_entrypoints"`
	TotalUnsanitized     int           `json:"total_unsanitized"`
	TotalSinks           int           `json:"total_sinks"`
	TotalSemgrepHits     int           `json:"total_semgrep_hits"`
}

type stage0CacheEntry struct {
	sinks   []SinkHit
	taints  []TaintPath
	regexes []sandbox.StaticSignal
	lines   int
}

var stage0Cache struct {
	mu      sync.RWMutex
	entries map[string]stage0CacheEntry
}

func stage0CacheKey(filePath, fileHash, lang string, reachable map[string]bool) string {
	var refs []string
	for k, ok := range reachable {
		if ok {
			refs = append(refs, k)
		}
	}
	slices.Sort(refs)
	h := sha256.Sum256([]byte(filePath + "\x00" + strings.Join(refs, "\x00")))
	return fmt.Sprintf("%s|%s|%s|%s", Stage0AnalyzerVersion, lang, fileHash, hex.EncodeToString(h[:8]))
}

// AnalyzeRevision 执行阶段 0 零 LLM 确定性静态分析：
// 调用图与可达性 -> AST 危险 Sink 与正则线索 -> C/C++/Python 过程内污点 -> 可选 Semgrep 旁路。
func AnalyzeRevision(ctx context.Context, db *store.DB, projectID, revisionID string, opts AnalyzeOpts) (*StaticAnalysisBundle, error) {
	if err := EnsureCallGraph(ctx, db, projectID, revisionID); err != nil {
		return nil, err
	}
	_, scope, manifest, err := revisionSource(ctx, db, projectID, revisionID)
	if err != nil {
		return nil, err
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	symByFile, reachableByFile, err := loadRevisionSymbolProfiles(ctx, db, revisionID)
	if err != nil {
		return nil, err
	}

	bundle := &StaticAnalysisBundle{
		ProjectID:       projectID,
		RevisionID:      revisionID,
		AnalyzerVersion: Stage0AnalyzerVersion,
		Files:           []FileProfile{},
	}

	// 可选 Semgrep 旁路扫描：禁用或无容器时记录跳过原因，绝不阻断阶段 0 主流程。
	semgrepByFile := map[string][]sandbox.StaticSignal{}
	if !opts.EnableSemgrep {
		bundle.SemgrepSkippedReason = "semgrep_disabled"
	} else {
		semRes, semErr := sandbox.RunSemgrep(ctx, opts.SandboxRunner, sandbox.SemgrepOptions{
			Enabled:      true,
			ProjectID:    projectID,
			TaskID:       opts.TaskID,
			RevisionID:   revisionID,
			WorkDir:      project.RootPath,
			AllowedPaths: project.AllowedPaths,
			DeniedPaths:  project.DeniedPaths,
			Image:        opts.SemgrepImage,
			Ruleset:      opts.SemgrepRuleset,
		})
		if semErr != nil {
			bundle.SemgrepSkippedReason = semErr.Error()
		} else {
			bundle.SemgrepExecutionID = semRes.ExecutionID
			bundle.SemgrepSkippedReason = semRes.SkippedReason
			for _, sig := range semRes.Signals {
				norm := strings.ReplaceAll(strings.TrimPrefix(sig.Path, "./"), "\\", "/")
				semgrepByFile[norm] = append(semgrepByFile[norm], sig)
			}
		}
	}

	for _, file := range manifest {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lang := sourceLanguage(file.Path)
		if lang == "" || file.Bytes > maxSourceBytes || excludedSource(file.Path) {
			bundle.SkippedFiles++
			continue
		}
		locked := scope.WithRevisionFiles(map[string]string{file.Path: file.SHA256})
		source, readErr := workspace.ReadAllowedFile(locked, file.Path, maxSourceBytes)
		switch {
		case errors.Is(readErr, workspace.ErrPathDenied), errors.Is(readErr, workspace.ErrBinaryFile):
			bundle.SkippedFiles++
			continue
		case readErr != nil:
			return nil, fmt.Errorf("analyzer: stage0 read %s: %w", file.Path, readErr)
		}

		syms := symByFile[file.Path]
		reachable := reachableByFile[file.Path]
		profile := buildFileProfile(file, lang, syms)
		profile.SemgrepHits = slices.Clone(semgrepByFile[file.Path])

		key := stage0CacheKey(file.Path, file.SHA256, lang, reachable)
		cached, hit := lookupStage0Cache(key)
		if hit {
			bundle.CacheHits++
		} else {
			var err error
			cached, err = analyzeFileStage0(ctx, file.Path, lang, source, reachable)
			if err != nil {
				return nil, fmt.Errorf("analyzer: stage0 parse %s: %w", file.Path, err)
			}
			storeStage0Cache(key, cached)
		}
		profile.Lines = cached.lines
		profile.DangerousSinks = slices.Clone(cached.sinks)
		profile.TaintPaths = slices.Clone(cached.taints)
		profile.RegexHits = slices.Clone(cached.regexes)

		bundle.TotalEntrypoints += len(profile.Entrypoints)
		bundle.TotalSinks += len(profile.DangerousSinks)
		bundle.TotalSemgrepHits += len(profile.SemgrepHits)
		for _, tp := range profile.TaintPaths {
			if !tp.Sanitized {
				bundle.TotalUnsanitized++
			}
		}
		bundle.Files = append(bundle.Files, profile)
	}
	slices.SortFunc(bundle.Files, func(a, b FileProfile) int {
		return strings.Compare(a.Path, b.Path)
	})
	return bundle, nil
}

func analyzeFileStage0(ctx context.Context, filePath, lang string, source []byte, reachable map[string]bool) (stage0CacheEntry, error) {
	entry := stage0CacheEntry{lines: countNonEmptyLines(source)}
	err := parseSyntax(ctx, lang, source, func(root *sitter.Node) {
		entry.sinks, entry.regexes = scanSinksAndSignals(filePath, lang, root, source)
		switch lang {
		case "c", "cpp":
			entry.taints = analyzeCTaint(root, source, filePath, reachable)
		case "python":
			entry.taints = analyzePythonTaint(root, source, filePath, reachable)
		}
	})
	return entry, err
}

func countNonEmptyLines(source []byte) int {
	count := 0
	for _, line := range strings.Split(string(source), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

type dbSymbolSummary struct {
	SymbolLoc
	IsEntry           bool
	AttackerReachable bool
	EntryDistance     int
}

func loadRevisionSymbolProfiles(ctx context.Context, db *store.DB, revisionID string) (map[string][]dbSymbolSummary, map[string]map[string]bool, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT path, symbol_ref, kind, start_line, end_line, is_entry, attacker_reachable, entry_distance
		FROM symbols WHERE revision_id = ? ORDER BY path, start_line`, revisionID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byFile := map[string][]dbSymbolSummary{}
	reachable := map[string]map[string]bool{}
	for rows.Next() {
		var path string
		var s dbSymbolSummary
		if err := rows.Scan(&path, &s.SymbolRef, &s.Kind, &s.StartLine, &s.EndLine, &s.IsEntry, &s.AttackerReachable, &s.EntryDistance); err != nil {
			return nil, nil, err
		}
		byFile[path] = append(byFile[path], s)
		if s.AttackerReachable || s.IsEntry {
			if reachable[path] == nil {
				reachable[path] = map[string]bool{}
			}
			reachable[path][s.SymbolRef] = true
		}
	}
	return byFile, reachable, rows.Err()
}

func buildFileProfile(file workspace.FileManifest, lang string, syms []dbSymbolSummary) FileProfile {
	p := FileProfile{
		Path:             file.Path,
		FileHash:         file.SHA256,
		Language:         lang,
		MinEntryDistance: -1,
		Entrypoints:      []SymbolLoc{},
		DangerousSinks:   []SinkHit{},
		TaintPaths:       []TaintPath{},
		SemgrepHits:      []sandbox.StaticSignal{},
		RegexHits:        []sandbox.StaticSignal{},
	}
	for _, s := range syms {
		if s.IsEntry {
			p.Entrypoints = append(p.Entrypoints, s.SymbolLoc)
		}
		if s.AttackerReachable || s.IsEntry {
			p.AttackerReachable = true
			dist := s.EntryDistance
			if s.IsEntry && dist < 0 {
				dist = 0
			}
			if dist >= 0 && (p.MinEntryDistance == -1 || dist < p.MinEntryDistance) {
				p.MinEntryDistance = dist
			}
		}
	}
	return p
}

func lookupStage0Cache(key string) (stage0CacheEntry, bool) {
	stage0Cache.mu.RLock()
	defer stage0Cache.mu.RUnlock()
	if stage0Cache.entries == nil {
		return stage0CacheEntry{}, false
	}
	v, ok := stage0Cache.entries[key]
	return v, ok
}

func storeStage0Cache(key string, v stage0CacheEntry) {
	stage0Cache.mu.Lock()
	defer stage0Cache.mu.Unlock()
	if stage0Cache.entries == nil {
		stage0Cache.entries = map[string]stage0CacheEntry{}
	}
	stage0Cache.entries[key] = v
}
