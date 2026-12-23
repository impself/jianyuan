package analyzer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"yuanjian/internal/store"
)

func saveGraph(ctx context.Context, db *store.DB, revisionID, snapshot string, symbols []*callSymbol,
	edges []SymbolEdge, states map[string]reachability) error {
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		var version, current string
		if err := tx.QueryRowContext(ctx, `SELECT symbol_analyzer_version, symbol_files_json FROM revisions WHERE revision_id = ?`,
			revisionID).Scan(&version, &current); err != nil {
			return err
		}
		if version != analyzerVersion || current != snapshot {
			return errors.New("analyzer: symbol snapshot changed during graph analysis")
		}
		if err := replaceEdges(ctx, tx, revisionID, edges); err != nil {
			return fmt.Errorf("analyzer: store call edges: %w", err)
		}
		stmt, err := tx.PrepareContext(ctx, `UPDATE symbols SET reachability = ?, entry_distance = ?, attacker_reachable = ?
			WHERE revision_id = ? AND path = ? AND symbol_ref = ?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, symbol := range symbols {
			state := states[symbol.fullRef]
			if _, err := stmt.ExecContext(ctx, state.state, state.distance, state.state == "entry" || state.state == "reachable",
				revisionID, symbol.file.path, symbol.fullRef); err != nil {
				return fmt.Errorf("analyzer: store reachability for %s: %w", symbol.fullRef, err)
			}
		}
		return nil
	})
}

func replaceEdges(ctx context.Context, tx *sql.Tx, revisionID string, edges []SymbolEdge) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM symbol_edges WHERE revision_id = ?`, revisionID); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO symbol_edges
		(revision_id, caller_path, caller_ref, callee_path, callee_ref, confidence) VALUES (?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, edge := range edges {
		if _, err := stmt.ExecContext(ctx, revisionID, edge.CallerPath, edge.CallerRef, edge.CalleePath, edge.CalleeRef,
			edge.Confidence); err != nil {
			return err
		}
	}
	return nil
}
