package analyzer

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"yuanjian/internal/store"
)

type SymbolEdge struct {
	CallerPath string `json:"caller_path"`
	CallerRef  string `json:"caller_ref"`
	CalleePath string `json:"callee_path"`
	CalleeRef  string `json:"callee_ref"`
	Confidence string `json:"confidence"`
}

type SymbolInfo struct {
	Path              string `json:"path"`
	SymbolRef         string `json:"symbol_ref"`
	Kind              string `json:"kind"`
	Language          string `json:"language"`
	StartLine         int    `json:"start_line"`
	EndLine           int    `json:"end_line"`
	Reachability      string `json:"reachability"`
	EntryDistance     int    `json:"entry_distance"`
	AttackerReachable bool   `json:"attacker_reachable"`
}

func GetCallers(ctx context.Context, db *store.DB, revisionID, symbolRef string, maxDepth int) ([]SymbolEdge, error) {
	return walkEdges(ctx, db, revisionID, symbolRef, maxDepth, true)
}

func GetCallees(ctx context.Context, db *store.DB, revisionID, symbolRef string, maxDepth int) ([]SymbolEdge, error) {
	return walkEdges(ctx, db, revisionID, symbolRef, maxDepth, false)
}

func walkEdges(ctx context.Context, db *store.DB, revisionID, symbolRef string, maxDepth int, callers bool) ([]SymbolEdge, error) {
	result := []SymbolEdge{}
	path, ref, found := strings.Cut(symbolRef, "::")
	if !found || path == "" || ref == "" {
		return result, nil
	}
	tx, err := db.ReadDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	visited := map[string]bool{symbolRef: true}
	frontier := [][2]string{{path, symbolRef}}
	for range min(cmp.Or(maxDepth, GraphDepth), GraphDepth) {
		if len(frontier) == 0 {
			break
		}
		edges, err := graphLayer(ctx, tx, revisionID, frontier, callers)
		if err != nil {
			return nil, err
		}
		frontier = frontier[:0]
		for _, edge := range edges {
			nextPath, nextRef := edge.CalleePath, edge.CalleeRef
			if callers {
				nextPath, nextRef = edge.CallerPath, edge.CallerRef
			}
			if !visited[nextRef] {
				visited[nextRef] = true
				frontier = append(frontier, [2]string{nextPath, nextRef})
			}
		}
		result = append(result, edges...)
	}
	return result, nil
}

func graphLayer(ctx context.Context, tx *sql.Tx, revisionID string, roots [][2]string, callers bool) ([]SymbolEdge, error) {
	encoded, err := json.Marshal(roots)
	if err != nil {
		return nil, err
	}
	filter := "e.caller_path = f.value->>0 AND e.caller_ref = f.value->>1"
	if callers {
		filter = "e.callee_path = f.value->>0 AND e.callee_ref = f.value->>1"
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.caller_path, e.caller_ref, e.callee_path, e.callee_ref, e.confidence
		FROM json_each(?) f CROSS JOIN symbol_edges e WHERE e.revision_id = ? AND `+filter+
		` ORDER BY e.caller_ref, e.callee_ref`, string(encoded), revisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var edges []SymbolEdge
	for rows.Next() {
		var edge SymbolEdge
		if err := rows.Scan(&edge.CallerPath, &edge.CallerRef, &edge.CalleePath, &edge.CalleeRef, &edge.Confidence); err != nil {
			return nil, err
		}
		edges = append(edges, edge)
	}
	return edges, rows.Err()
}

func FindSymbols(ctx context.Context, db *store.DB, revisionID, query string, limit int) ([]SymbolInfo, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT path, symbol_ref, kind, language, start_line, end_line,
		reachability, entry_distance, attacker_reachable FROM symbols
		WHERE revision_id = ? AND instr(lower(symbol_ref), lower(?)) > 0
		ORDER BY path, start_line, symbol_ref LIMIT ?`, revisionID, query, min(max(cmp.Or(limit, 25), 1), 100))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []SymbolInfo{}
	for rows.Next() {
		var item SymbolInfo
		if err := rows.Scan(&item.Path, &item.SymbolRef, &item.Kind, &item.Language, &item.StartLine, &item.EndLine,
			&item.Reachability, &item.EntryDistance, &item.AttackerReachable); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
