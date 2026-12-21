package analyzer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const maxSourceBytes = 2 << 20

type ExtractedSymbol struct {
	Path, SymbolRef, Kind, Language string
	StartLine, EndLine              int
	FileHash                        string
	IsEntry, IsDeprecated           bool
	ParseError                      bool
}

type ExtractStats struct {
	ParsedFiles, CacheHits, SkippedFiles, PartialFiles, Symbols int
}

// ExtractFileSymbols 提取单个文件的符号，只接受支持的文本源码。
func ExtractFileSymbols(ctx context.Context, path string, source []byte) ([]ExtractedSymbol, error) {
	if len(source) > maxSourceBytes {
		return nil, workspace.ErrTooLarge
	}
	if bytes.IndexByte(source, 0) >= 0 {
		return nil, workspace.ErrBinaryFile
	}
	language := sourceLanguage(path)
	result, err := parseSymbols(ctx, language, source)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(source)
	file := analyzedFile{fileKey: fileKey{"sha256:" + hex.EncodeToString(sum[:]), language}, Path: path}
	return appendFileSymbols(nil, file, result.symbols), nil
}

// ExtractRevisionSymbols 读取已登记的工作区和版本清单，并在一个事务中保存符号与缓存索引。
func ExtractRevisionSymbols(ctx context.Context, db *store.DB, projectID, revisionID string) (*ExtractStats, error) {
	revision, scope, manifest, err := revisionSource(ctx, db, projectID, revisionID)
	if err != nil {
		return nil, err
	}
	return extractAndSave(ctx, db, revision, scope, manifest)
}

func revisionSource(ctx context.Context, db *store.DB, projectID, revisionID string) (*store.Revision, workspace.Scope, []workspace.FileManifest, error) {
	revision, err := db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, workspace.Scope{}, nil, err
	}
	if revision.ProjectID != projectID {
		return nil, workspace.Scope{}, nil, fmt.Errorf("analyzer: revision does not belong to the selected project: %w", workspace.ErrPathDenied)
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, workspace.Scope{}, nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, workspace.Scope{}, nil, err
	}
	manifest, err := workspace.ReadManifest(ctx, db, revision)
	return revision, scope, manifest, err
}

func extractAndSave(ctx context.Context, db *store.DB, revision *store.Revision, scope workspace.Scope, manifest []workspace.FileManifest) (*ExtractStats, error) {
	files := make([]analyzedFile, 0, len(manifest))
	var keys []fileKey
	stats := &ExtractStats{}
	for _, file := range manifest {
		language := sourceLanguage(file.Path)
		if language == "" || file.Bytes > maxSourceBytes || excludedSource(file.Path) {
			stats.SkippedFiles++
			continue
		}
		key := fileKey{file.SHA256, language}
		files = append(files, analyzedFile{fileKey: key, Path: file.Path})
		keys = append(keys, key)
	}
	cache, err := loadCache(ctx, db, revision.ProjectID, keys)
	if err != nil {
		return nil, err
	}
	var symbols []ExtractedSymbol
	completed := files[:0]
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		locked := scope.WithRevisionFiles(map[string]string{file.Path: file.Hash})
		source, err := workspace.ReadAllowedFile(locked, file.Path, maxSourceBytes)
		switch {
		case errors.Is(err, workspace.ErrRootChanged), errors.Is(err, workspace.ErrRevisionMismatch):
			return nil, fmt.Errorf("analyzer: read %s: %w", file.Path, err)
		case errors.Is(err, workspace.ErrPathDenied), errors.Is(err, workspace.ErrBinaryFile):
			stats.SkippedFiles++
			continue
		case err != nil:
			return nil, fmt.Errorf("analyzer: read %s: %w", file.Path, err)
		}
		result, found := cache[file.fileKey]
		if found {
			stats.CacheHits++
		} else {
			result, err = parseSymbols(ctx, file.Language, source)
			if err != nil {
				return nil, fmt.Errorf("analyzer: parse %s: %w", file.Path, err)
			}
			stats.ParsedFiles++
			cache[file.fileKey] = result
		}
		file.ParseError = result.parseError
		if file.ParseError {
			stats.PartialFiles++
		}
		completed = append(completed, file)
		symbols = appendFileSymbols(symbols, file, result.symbols)
	}
	if err := saveSymbols(ctx, db, revision.RevisionID, completed, symbols); err != nil {
		return nil, err
	}
	stats.Symbols = len(symbols)
	return stats, nil
}

func appendFileSymbols(symbols []ExtractedSymbol, file analyzedFile, facts []symbolFact) []ExtractedSymbol {
	for _, fact := range facts {
		symbols = append(symbols, ExtractedSymbol{
			Path: file.Path, SymbolRef: file.Path + "::" + fact.ref, Kind: fact.kind, Language: file.Language,
			StartLine: fact.startLine, EndLine: fact.endLine, FileHash: file.Hash,
			IsEntry: fact.entry, IsDeprecated: fact.deprecated, ParseError: fact.parseError,
		})
	}
	return symbols
}

func excludedSource(name string) bool {
	for component := range strings.SplitSeq(name, "/") {
		switch strings.ToLower(component) {
		case "node_modules", "vendor", ".git", "build":
			return true
		}
	}
	return false
}
