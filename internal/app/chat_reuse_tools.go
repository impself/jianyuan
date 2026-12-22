package app

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"strings"
	"sync"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/coding"
	"yuanjian/internal/piworker"
	"yuanjian/internal/store"
)

const reuseToolName = "find_reusable_symbols"

var errReuseArguments = &toolRefusal{
	code:  "bad_arguments",
	cause: errors.New("app: find_reusable_symbols requires intent and optional target_dir and limit (1..50)"),
}

func (s *ChatService) withReuseTool(runCtx context.Context, task *store.Task, next piworker.ToolHandler) piworker.ToolHandler {
	build := sync.OnceValues(func() (bool, error) {
		_, err := analyzer.BuildCallGraphAndReachability(runCtx, s.db, task.ProjectID, task.RevisionID)
		return err == nil, err
	})
	return func(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
		if tool != reuseToolName {
			return next(ctx, tool, raw)
		}
		if err := ctx.Err(); err != nil {
			return "", refuseTool(err)
		}
		var args struct {
			Intent    string `json:"intent"`
			TargetDir string `json:"target_dir"`
			Limit     int    `json:"limit"`
		}
		if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil ||
			strings.TrimSpace(args.Intent) == "" || args.Limit < 0 || args.Limit > 50 {
			return "", errReuseArguments
		}
		if _, err := build(); err != nil {
			return "", refuseTool(err)
		}
		items, err := coding.FindReusableSymbols(ctx, s.db, task.ProjectID, task.RevisionID, args.Intent, args.TargetDir, args.Limit)
		if err != nil {
			return "", refuseTool(err)
		}
		data, err := jsonv2.Marshal(items)
		if err != nil {
			return "", refuseTool(err)
		}
		return string(data), nil
	}
}
