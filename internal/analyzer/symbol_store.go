package analyzer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"yuanjian/internal/store"
)

// 语法包或提取规则发生变化时更新版本，使缓存重新计算。
const analyzerVersion = "s2-01.2"

type fileKey struct {
	Hash     string `json:"hash"`
	Language string `json:"language"`
}

type analyzedFile struct {
	fileKey
	Path       string `json:"path"`
	ParseError bool   `json:"parse_error"`
}

func loadCache(ctx context.Context, db *store.DB, projectID string, keys []fileKey) (map[fileKey]parsedFile, error) {
	cache := make(map[fileKey]parsedFile)
	if len(keys) == 0 {
		return cache, nil
	}
	wanted, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	// 没有符号的文件也要命中缓存；相同字节在不同语法下分别缓存。
	rows, err := db.ReadDB().QueryContext(ctx, `WITH wanted AS (
		SELECT DISTINCT value->>'hash' AS hash, value->>'language' AS language FROM json_each(?)
	), candidates AS (
		SELECT r.revision_id, f.value->>'path' AS path, w.hash, w.language,
			f.value->>'parse_error' AS partial, ROW_NUMBER() OVER (
				PARTITION BY w.hash, w.language ORDER BY r.created_at DESC, r.revision_id DESC, f.key) AS rank
		FROM revisions r JOIN json_each(r.symbol_files_json) f
		JOIN wanted w ON w.hash = f.value->>'hash' AND w.language = f.value->>'language'
		WHERE r.project_id = ? AND r.symbol_analyzer_version = ?
	)
	SELECT c.hash, c.language, c.path, c.partial, coalesce(s.symbol_ref, ''), coalesce(s.kind, ''),
		coalesce(s.start_line, 0), coalesce(s.end_line, 0), coalesce(s.is_entry, 0),
		coalesce(s.is_deprecated, 0), coalesce(s.parse_error, 0)
	FROM candidates c LEFT JOIN symbols s ON s.revision_id = c.revision_id AND s.path = c.path
	WHERE c.rank = 1 ORDER BY c.hash, c.language, s.start_line, s.symbol_ref`, string(wanted), projectID, analyzerVersion)
	if err != nil {
		return nil, fmt.Errorf("analyzer: load symbol cache: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key fileKey
		var path string
		var partial bool
		var fact symbolFact
		if err := rows.Scan(&key.Hash, &key.Language, &path, &partial, &fact.ref, &fact.kind,
			&fact.startLine, &fact.endLine, &fact.entry, &fact.deprecated, &fact.parseError); err != nil {
			return nil, fmt.Errorf("analyzer: read cached symbol: %w", err)
		}
		result := cache[key]
		result.parseError = partial
		if fact.ref != "" {
			fact.ref = strings.TrimPrefix(fact.ref, path+"::")
			result.symbols = append(result.symbols, fact)
		}
		cache[key] = result
	}
	return cache, rows.Err()
}

func saveSymbols(ctx context.Context, db *store.DB, revisionID string, files []analyzedFile, symbols []ExtractedSymbol) error {
	metadata, err := json.Marshal(files)
	if err != nil {
		return err
	}
	encoded := string(metadata)
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		var version, previous string
		err := tx.QueryRowContext(ctx, `SELECT symbol_analyzer_version, symbol_files_json FROM revisions WHERE revision_id = ?`, revisionID).
			Scan(&version, &previous)
		if err != nil {
			return fmt.Errorf("analyzer: read symbol snapshot: %w", err)
		}
		// 重跑同一份清单时保留由后续分析写入的可达性字段。
		if version == analyzerVersion && previous == encoded {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM symbol_edges WHERE revision_id = ?`, revisionID); err != nil {
			return fmt.Errorf("analyzer: invalidate call graph: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM symbols WHERE revision_id = ?`, revisionID); err != nil {
			return fmt.Errorf("analyzer: replace symbols: %w", err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO symbols (revision_id, path, symbol_ref, kind, language,
			start_line, end_line, file_hash, is_entry, is_deprecated, parse_error) VALUES (?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, symbol := range symbols {
			if _, err := stmt.ExecContext(ctx, revisionID, symbol.Path, symbol.SymbolRef, symbol.Kind, symbol.Language,
				symbol.StartLine, symbol.EndLine, symbol.FileHash, symbol.IsEntry, symbol.IsDeprecated, symbol.ParseError); err != nil {
				return fmt.Errorf("analyzer: store %s: %w", symbol.SymbolRef, err)
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE revisions SET symbol_analyzer_version = ?, symbol_files_json = ? WHERE revision_id = ?`,
			analyzerVersion, encoded, revisionID)
		return err
	})
}
