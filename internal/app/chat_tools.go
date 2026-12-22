// read_file 与 list_dir 统一经 workspace 读取，并将拒绝原因转换为稳定代码。

package app

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io/fs"

	"yuanjian/internal/gitws"
	"yuanjian/internal/piworker"
	"yuanjian/internal/workspace"
)

// toolArgs 是 read_file 与 list_dir 共用的参数形状；行号只对 read_file 有意义。
type toolArgs struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

func (s *ChatService) workspaceTools(projectID string, files map[string]string, worktree string) piworker.ToolHandler {
	return func(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
		var args toolArgs
		if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil {
			return "", errBadToolArguments
		}
		if args.Path == "" || args.StartLine < 0 || args.EndLine < 0 || (args.EndLine > 0 && args.EndLine < args.StartLine) ||
			(tool == "list_dir" && (args.StartLine != 0 || args.EndLine != 0)) {
			return "", errBadToolArguments
		}
		project, err := s.db.GetProject(ctx, projectID)
		if err != nil {
			return "", refuseTool(err)
		}
		var scope workspace.Scope
		if worktree != "" {
			scope, err = workspace.NewScope(worktree, project.AllowedPaths, project.DeniedPaths)
		} else {
			scope, err = workspace.ScopeOf(project)
			scope = scope.WithRevisionFiles(files)
		}
		if err != nil {
			return "", refuseTool(err)
		}
		switch tool {
		case "read_file":
			content, truncated, err := workspace.ReadAllowedSlice(scope, args.Path, args.StartLine, args.EndLine)
			if err != nil {
				return "", refuseTool(err)
			}
			if truncated {
				content += "[truncated]"
			}
			return content, nil
		case "list_dir":
			entries, err := workspace.ListAllowedDir(scope, args.Path)
			if err != nil {
				return "", refuseTool(err)
			}
			data, err := jsonv2.Marshal(entries)
			if err != nil {
				return "", refuseTool(err)
			}
			return string(data), nil
		default:
			return "", errToolUnavailable
		}
	}
}

// toolRefusal 是一次工具拒绝：模型只读到 cause 的文字，界面只认 code。两者都不含本机路径。
type toolRefusal struct {
	code  string
	cause error
}

func (r *toolRefusal) Error() string { return r.cause.Error() }
func (r *toolRefusal) Unwrap() error { return r.cause }

var (
	errBadToolArguments = &toolRefusal{code: "bad_arguments", cause: errors.New("app: expected a path; read_file also accepts optional start_line and end_line")}
	errToolUnavailable  = &toolRefusal{code: "unavailable", cause: errors.New("app: workspace is unavailable")}
)

// toolRefusals 把工作区的拒绝原因列成“发给模型的稳定文字 → 给界面的稳定代码”。靠前的先匹配：
// 根目录变更等原因本身就包裹着 ErrPathDenied，必须排在它前面。
var toolRefusals = []struct {
	cause error
	code  string
}{
	{workspace.ErrRootChanged, "root_changed"},
	{workspace.ErrRevisionMismatch, "revision_mismatch"},
	{workspace.ErrNotRegularFile, "not_a_file"},
	{workspace.ErrPathDenied, "path_denied"},
	{workspace.ErrBinaryFile, "binary_file"},
	{workspace.ErrTooLarge, "too_large"},
	{fs.ErrNotExist, "not_found"},
	{fs.ErrPermission, "permission_denied"},
	{gitws.ErrLeaseHeld, "lease_held"},
	{context.Canceled, "cancelled"},
	{context.DeadlineExceeded, "cancelled"},
}

// refuseTool 把一次工具失败收敛成稳定的 toolRefusal：原因文字与代码都来自同一张表，
// 没有登记的原因一律按“工作区不可用”处理。
func refuseTool(err error) *toolRefusal {
	for _, r := range toolRefusals {
		if errors.Is(err, r.cause) {
			return &toolRefusal{code: r.code, cause: r.cause}
		}
	}
	return errToolUnavailable
}
