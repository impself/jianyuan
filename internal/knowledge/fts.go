package knowledge

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode"

	"yuanjian/internal/store"
)

// Snippet 是召回供上下文注入或界面检索展示的知识片段。
type Snippet struct {
	EntryID   string  `json:"entry_id"`
	ProjectID *string `json:"project_id,omitempty"`
	Layer     string  `json:"layer"`
	Title     string  `json:"title"`
	Body      string  `json:"body"`
}

// RebuildFTSIndex 从磁盘 Markdown 原件离线重建 active 知识的 FTS5 索引。
// projectID 为空时重建全部 active 条目；否则仅重建指定项目条目（不干扰其他项目与全局条目）。
func RebuildFTSIndex(ctx context.Context, db *store.DB, projectID string) error {
	if db == nil {
		return errors.New("knowledge: db is required")
	}
	type indexRow struct {
		entryID, layer, mdPath string
		projectID              sql.NullString
	}
	query := `SELECT entry_id, project_id, layer, markdown_path FROM knowledge_entries WHERE status = 'active'`
	var args []any
	if projectID != "" {
		query += ` AND project_id = ?`
		args = append(args, projectID)
	}
	rows, err := db.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("knowledge: list active entries for rebuild: %w", err)
	}
	var active []indexRow
	for rows.Next() {
		var r indexRow
		if err := rows.Scan(&r.entryID, &r.projectID, &r.layer, &r.mdPath); err != nil {
			_ = rows.Close()
			return fmt.Errorf("knowledge: scan active entry: %w", err)
		}
		active = append(active, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	type parsedItem struct {
		row   indexRow
		title string
		body  string
	}
	parsed := make([]parsedItem, 0, len(active))
	for _, r := range active {
		raw, err := os.ReadFile(r.mdPath)
		if err != nil {
			return fmt.Errorf("knowledge: read markdown %s: %w", r.mdPath, err)
		}
		doc, err := ParseMarkdown(raw)
		if err != nil {
			return fmt.Errorf("knowledge: parse markdown %s: %w", r.mdPath, err)
		}
		parsed = append(parsed, parsedItem{row: r, title: doc.Title, body: doc.Body})
	}

	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		if projectID == "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts`); err != nil {
				return fmt.Errorf("knowledge: clear fts index: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts WHERE project_id = ?`, projectID); err != nil {
				return fmt.Errorf("knowledge: clear project fts index: %w", err)
			}
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO knowledge_fts (entry_id, project_id, layer, title, body) VALUES (?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, item := range parsed {
			var pid any
			if item.row.projectID.Valid {
				pid = item.row.projectID.String
			}
			if _, err := stmt.ExecContext(ctx, item.row.entryID, pid, item.row.layer, item.title, item.body); err != nil {
				return fmt.Errorf("knowledge: index entry %s: %w", item.row.entryID, err)
			}
		}
		return nil
	})
}

// SearchActive 检索当前项目及全局范围内 status='active' 的知识。
// 采用既有 unicode61 knowledge_fts 的 MATCH + 参数化子串混合检索，兼顾英文分词与连续中文子串命中，无需额外虚表。
func SearchActive(ctx context.Context, db *store.DB, projectID string, layers []string, query string, limit int) ([]Snippet, error) {
	if db == nil {
		return nil, errors.New("knowledge: db is required")
	}
	capN := min(max(cmp.Or(limit, 10), 1), 100)
	trimmed := strings.TrimSpace(query)
	layerFilter, layerArgs := buildLayerFilter(layers)
	seen := map[string]bool{}
	out := []Snippet{}
	appendUnique := func(rows *sql.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var item Snippet
			var pid sql.NullString
			if err := rows.Scan(&item.EntryID, &pid, &item.Layer, &item.Title, &item.Body); err != nil {
				return err
			}
			if pid.Valid {
				s := pid.String
				item.ProjectID = &s
			}
			if !seen[item.EntryID] && len(out) < capN {
				seen[item.EntryID] = true
				out = append(out, item)
			}
		}
		return rows.Err()
	}

	if trimmed == "" {
		args := append([]any{projectID}, layerArgs...)
		args = append(args, capN)
		rows, err := db.ReadDB().QueryContext(ctx, `SELECT f.entry_id, f.project_id, f.layer, f.title, f.body
			FROM knowledge_fts f JOIN knowledge_entries e ON e.entry_id = f.entry_id
			WHERE e.status = 'active' AND (e.project_id = ? OR e.project_id IS NULL)`+layerFilter+
			` ORDER BY e.updated_at DESC, f.entry_id LIMIT ?`, args...)
		if err != nil {
			return nil, fmt.Errorf("knowledge: list active snippets: %w", err)
		}
		if err := appendUnique(rows); err != nil {
			return nil, err
		}
		return out, nil
	}

	// 1) FTS5 MATCH（安全转义为短语，防止用户输入触发语法错误）。
	if matchExpr := buildFTSPhraseQuery(trimmed); matchExpr != "" {
		args := append([]any{matchExpr, projectID}, layerArgs...)
		args = append(args, capN)
		rows, err := db.ReadDB().QueryContext(ctx, `SELECT f.entry_id, f.project_id, f.layer, f.title, f.body
			FROM knowledge_fts f JOIN knowledge_entries e ON e.entry_id = f.entry_id
			WHERE knowledge_fts MATCH ? AND e.status = 'active' AND (e.project_id = ? OR e.project_id IS NULL)`+layerFilter+
			` ORDER BY bm25(knowledge_fts), f.entry_id LIMIT ?`, args...)
		if err == nil {
			if err := appendUnique(rows); err != nil {
				return nil, err
			}
		}
	}

	// 2) 子串兜底：解决 unicode61 无法切分连续中文（如“拼接SQL”“订单层”）的限制。
	if len(out) < capN && (containsCJK(trimmed) || len(out) == 0) {
		args := append([]any{projectID, trimmed}, layerArgs...)
		args = append(args, capN)
		rows, err := db.ReadDB().QueryContext(ctx, `SELECT f.entry_id, f.project_id, f.layer, f.title, f.body
			FROM knowledge_fts f JOIN knowledge_entries e ON e.entry_id = f.entry_id
			WHERE e.status = 'active' AND (e.project_id = ? OR e.project_id IS NULL)
			AND instr(lower(f.title || ' ' || f.body), lower(?)) > 0`+layerFilter+
			` ORDER BY e.updated_at DESC, f.entry_id LIMIT ?`, args...)
		if err != nil {
			return nil, fmt.Errorf("knowledge: substring search: %w", err)
		}
		if err := appendUnique(rows); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func buildLayerFilter(layers []string) (string, []any) {
	if len(layers) == 0 {
		return "", nil
	}
	placeholders := make([]string, 0, len(layers))
	args := make([]any, 0, len(layers))
	for _, layer := range layers {
		l := strings.ToUpper(strings.TrimSpace(layer))
		if l == "L2" || l == "L3" || l == "L4" {
			placeholders = append(placeholders, "?")
			args = append(args, l)
		}
	}
	if len(placeholders) == 0 {
		return "", nil
	}
	return " AND e.layer IN (" + strings.Join(placeholders, ",") + ")", args
}

func buildFTSPhraseQuery(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		cleaned := strings.ReplaceAll(f, `"`, `""`)
		if cleaned != "" {
			quoted = append(quoted, `"`+cleaned+`"`)
		}
	}
	return strings.Join(quoted, " AND ")
}

func containsCJK(s string) bool {
	return slices.ContainsFunc([]rune(s), func(r rune) bool { return unicode.Is(unicode.Han, r) })
}
