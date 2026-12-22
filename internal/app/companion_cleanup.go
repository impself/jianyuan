package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/coding"
	"yuanjian/internal/gitws"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// attachCompanionCleanup 在 Worktree 修改完成后执行增量引用与无用导入比对，
// 将自动识别的 cleanup 分组与孤立候选写入 tasks.config_json，供 Monaco 审批面板独立勾选。
// 绝不修改用户原目录，也不污染正式 revisions 符号索引。
func attachCompanionCleanup(ctx context.Context, db *store.DB, gitMgr *gitws.Manager, projectID, taskID, baseRevID string) ([]coding.OrphanCandidate, []string, error) {
	if gitMgr == nil {
		return nil, nil, nil
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	task, err := db.GetTask(ctx, taskID)
	if err != nil {
		return nil, nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, nil, err
	}
	var wtPath string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT worktree_path FROM worktree_leases WHERE project_id = ? AND task_id = ?`, projectID, taskID).Scan(&wtPath); err != nil {
		return nil, nil, err
	}
	rawDiff, err := gitMgr.WorktreeDiff(ctx, projectID, taskID)
	if err != nil || len(rawDiff) == 0 {
		return nil, nil, err
	}
	if err := analyzer.EnsureCallGraph(ctx, db, projectID, baseRevID); err != nil {
		return nil, nil, err
	}
	wtGraph, err := analyzer.AnalyzeDirectoryGraph(ctx, wtPath, project.AllowedPaths, project.DeniedPaths)
	if err != nil {
		return nil, nil, err
	}

	baseSyms, baseEdges, err := loadRevisionGraphSnapshot(ctx, db, baseRevID)
	if err != nil {
		return nil, nil, err
	}
	currSyms := make([]coding.SymbolSnapshot, 0, len(wtGraph.Symbols))
	for _, s := range wtGraph.Symbols {
		currSyms = append(currSyms, coding.SymbolSnapshot{
			Path: s.Path, SymbolRef: s.SymbolRef, Kind: s.Kind,
			StartLine: s.StartLine, EndLine: s.EndLine,
			Reachability: wtGraph.States[s.SymbolRef], IsEntry: s.IsEntry,
		})
	}
	candidates := coding.DetectNewlyOrphaned(baseSyms, currSyms, baseEdges, wtGraph.Edges)

	files, err := gitws.ParseGroupedDiff(rawDiff, gitws.GroupFeature)
	if err != nil {
		return nil, nil, err
	}
	origRoot, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		return nil, nil, err
	}
	defer origRoot.Close()
	wtRoot, err := os.OpenRoot(wtPath)
	if err != nil {
		return nil, nil, err
	}
	defer wtRoot.Close()
	for _, f := range files {
		if f.Binary || f.NewFile || f.Deleted || scope.Allows(f.Path, false) != nil {
			continue
		}
		origText, _ := readPreviewText(origRoot, f.Path, true)
		modText, _ := readPreviewText(wtRoot, f.Path, true)
		candidates = append(candidates, coding.DetectUnusedImports(f.Path, origText, modText)...)
	}

	_, cleanupIDs := coding.TagCleanupHunks(files, candidates)
	var config map[string]json.RawMessage
	if err := json.Unmarshal(task.ConfigJSON, &config); err != nil {
		return nil, nil, err
	}
	if config == nil {
		config = map[string]json.RawMessage{}
	}
	groups := map[string]string{}
	delete(config, "hunk_groups")
	delete(config, "hunk_group_source")
	for _, id := range cleanupIDs {
		groups[id] = gitws.GroupCleanup
	}
	if len(cleanupIDs) > 0 {
		rawGroups, err := json.Marshal(groups)
		if err != nil {
			return nil, nil, err
		}
		config["hunk_groups"] = rawGroups
		config["hunk_group_source"] = json.RawMessage(fmt.Sprintf(`"%x"`, sha256.Sum256(rawDiff)))
	}
	rawCands, err := json.Marshal(candidates)
	if err != nil {
		return nil, nil, err
	}
	config["companion_cleanup"] = rawCands
	persisted, err := json.Marshal(config)
	if err != nil {
		return nil, nil, err
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `UPDATE tasks SET config_json = ?, updated_at = ? WHERE task_id = ? AND project_id = ?`,
			string(persisted), time.Now().UnixMilli(), taskID, projectID)
		return execErr
	}); err != nil {
		return nil, nil, err
	}
	return candidates, cleanupIDs, nil
}

func loadRevisionGraphSnapshot(ctx context.Context, db *store.DB, revisionID string) ([]coding.SymbolSnapshot, []analyzer.SymbolEdge, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT path, symbol_ref, kind, start_line, end_line, reachability, is_entry
		FROM symbols WHERE revision_id = ?`, revisionID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var syms []coding.SymbolSnapshot
	for rows.Next() {
		var s coding.SymbolSnapshot
		if err := rows.Scan(&s.Path, &s.SymbolRef, &s.Kind, &s.StartLine, &s.EndLine, &s.Reachability, &s.IsEntry); err != nil {
			return nil, nil, err
		}
		syms = append(syms, s)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	eRows, err := db.ReadDB().QueryContext(ctx, `SELECT caller_path, caller_ref, callee_path, callee_ref, confidence
		FROM symbol_edges WHERE revision_id = ?`, revisionID)
	if err != nil {
		return nil, nil, err
	}
	defer eRows.Close()
	var edges []analyzer.SymbolEdge
	for eRows.Next() {
		var e analyzer.SymbolEdge
		if err := eRows.Scan(&e.CallerPath, &e.CallerRef, &e.CalleePath, &e.CalleeRef, &e.Confidence); err != nil {
			return nil, nil, err
		}
		edges = append(edges, e)
	}
	return syms, edges, eRows.Err()
}
