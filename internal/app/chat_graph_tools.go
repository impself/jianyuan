package app

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"sync"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/piworker"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

var graphToolNames = [...]string{"get_callers", "get_callees", "find_symbol"}

var errGraphArguments = &toolRefusal{code: "bad_arguments", cause: errors.New("app: expected query with optional limit, or symbol_ref with optional max_depth")}

func (s *ChatService) withGraphTools(runCtx context.Context, task *store.Task, next piworker.ToolHandler) piworker.ToolHandler {
	build := sync.OnceValues(func() (*store.Project, error) {
		project, err := s.db.GetProject(runCtx, task.ProjectID)
		if err != nil {
			return nil, err
		}
		_, err = analyzer.BuildCallGraphAndReachability(runCtx, s.db, task.ProjectID, task.RevisionID)
		return project, err
	})
	return func(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
		if !slices.Contains(graphToolNames[:], tool) {
			return next(ctx, tool, raw)
		}
		if err := ctx.Err(); err != nil {
			return "", refuseTool(err)
		}
		lookup, err := graphLookup(tool, raw)
		if err != nil {
			return "", err
		}
		initial, err := build()
		if err != nil {
			return "", refuseTool(err)
		}
		project, err := s.db.GetProject(ctx, task.ProjectID)
		if err != nil {
			return "", refuseTool(err)
		}
		if initial.RootPath != project.RootPath {
			return "", refuseTool(workspace.ErrRootChanged)
		}
		if !slices.Equal(initial.AllowedPaths, project.AllowedPaths) || !slices.Equal(initial.DeniedPaths, project.DeniedPaths) {
			return "", refuseTool(workspace.ErrPathDenied)
		}
		if _, err := workspace.ScopeOf(project); err != nil {
			return "", refuseTool(err)
		}
		result, err := lookup(ctx, s.db, task.RevisionID)
		if err != nil {
			return "", refuseTool(err)
		}
		data, err := jsonv2.Marshal(result)
		if err != nil {
			return "", refuseTool(err)
		}
		return string(data), nil
	}
}

func graphLookup(tool string, raw json.RawMessage) (func(context.Context, *store.DB, string) (any, error), error) {
	if tool == "find_symbol" {
		var args struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil ||
			strings.TrimSpace(args.Query) == "" || args.Limit < 0 || args.Limit > 100 {
			return nil, errGraphArguments
		}
		return func(ctx context.Context, db *store.DB, revision string) (any, error) {
			return analyzer.FindSymbols(ctx, db, revision, args.Query, args.Limit)
		}, nil
	}
	var args struct {
		SymbolRef string `json:"symbol_ref"`
		MaxDepth  int    `json:"max_depth"`
	}
	if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil ||
		args.MaxDepth < 0 || args.MaxDepth > analyzer.GraphDepth {
		return nil, errGraphArguments
	}
	file, ref, found := strings.Cut(args.SymbolRef, "::")
	if !found || strings.TrimSpace(file) == "" || strings.TrimSpace(ref) == "" {
		return nil, errGraphArguments
	}
	query := analyzer.GetCallees
	if tool == "get_callers" {
		query = analyzer.GetCallers
	}
	return func(ctx context.Context, db *store.DB, revision string) (any, error) {
		edges, err := query(ctx, db, revision, args.SymbolRef, max(args.MaxDepth, 1))
		const limit = 100
		return struct {
			Edges     []analyzer.SymbolEdge `json:"edges"`
			Truncated bool                  `json:"truncated"`
		}{edges[:min(len(edges), limit)], len(edges) > limit}, err
	}, nil
}
