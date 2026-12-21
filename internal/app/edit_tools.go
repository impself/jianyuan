package app

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/gitws"
	"yuanjian/internal/piworker"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

var worktreeWriteToolNames = [...]string{"write_worktree_file", "edit_worktree_file"}

const maxWorktreeEditBytes = 4 << 20

var (
	errWriteArguments   = &toolRefusal{code: "bad_arguments", cause: errors.New("app: write_worktree_file requires path and content; edit_worktree_file requires path, old_text and new_text")}
	errEditNotUnique    = &toolRefusal{code: "edit_target_not_unique", cause: errors.New("app: old_text must match exactly once in the target file")}
	errEditTargetBinary = &toolRefusal{code: "binary_file", cause: workspace.ErrBinaryFile}
)

type writeToolArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type editToolArgs struct {
	Path    string `json:"path"`
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

// withWorktreeWriteTools 为编码模式按需开放受控 Worktree 写工具。
// 仅在模型首次调用写工具时才懒创建独占写锁与隔离 Worktree，普通只读问答零开销。
func (s *ChatService) withWorktreeWriteTools(runCtx context.Context, task *store.Task, next piworker.ToolHandler, modified *atomic.Bool) piworker.ToolHandler {
	acquire := sync.OnceValues(func() (*gitws.Lease, error) {
		return s.runtime.EditManager.AcquireLease(runCtx, task.ProjectID, task.TaskID, task.RevisionID)
	})
	return func(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
		if !slices.Contains(worktreeWriteToolNames[:], tool) {
			return next(ctx, tool, raw)
		}
		if err := ctx.Err(); err != nil {
			return "", refuseTool(err)
		}
		project, err := s.db.GetProject(ctx, task.ProjectID)
		if err != nil {
			return "", refuseTool(err)
		}
		scope, err := workspace.ScopeOf(project)
		if err != nil {
			return "", refuseTool(err)
		}
		switch tool {
		case "write_worktree_file":
			var args writeToolArgs
			if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil {
				return "", errWriteArguments
			}
			rel, err := normalizeWritablePath(scope, args.Path)
			if err != nil {
				return "", refuseTool(err)
			}
			if len(args.Content) > maxWorktreeEditBytes {
				return "", refuseTool(workspace.ErrTooLarge)
			}
			lease, err := acquire()
			if err != nil {
				return "", refuseTool(err)
			}
			if err := writeWorktreeContent(lease.WorktreePath, rel, []byte(args.Content)); err != nil {
				return "", refuseTool(err)
			}
			modified.Store(true)
			return fmt.Sprintf("wrote %s in isolated worktree (%d bytes); pending user approval", rel, len(args.Content)), nil
		case "edit_worktree_file":
			var args editToolArgs
			if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil || args.OldText == "" {
				return "", errWriteArguments
			}
			rel, err := normalizeWritablePath(scope, args.Path)
			if err != nil {
				return "", refuseTool(err)
			}
			lease, err := acquire()
			if err != nil {
				return "", refuseTool(err)
			}
			if err := editWorktreeContent(lease.WorktreePath, rel, args.OldText, args.NewText); err != nil {
				if errors.Is(err, errEditNotUnique) || errors.Is(err, errEditTargetBinary) {
					return "", err
				}
				return "", refuseTool(err)
			}
			modified.Store(true)
			return fmt.Sprintf("edited %s in isolated worktree; pending user approval", rel), nil
		default:
			return "", errToolUnavailable
		}
	}
}

func normalizeWritablePath(scope workspace.Scope, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", workspace.ErrPathDenied
	}
	slashed := filepath.ToSlash(raw)
	if filepath.IsAbs(raw) || strings.HasPrefix(slashed, "/") || strings.Contains(raw, ":") {
		return "", workspace.ErrPathDenied
	}
	clean := path.Clean(slashed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", workspace.ErrPathDenied
	}
	if err := scope.Allows(clean, false); err != nil {
		return "", err
	}
	return clean, nil
}

func writeWorktreeContent(wtPath, rel string, data []byte) error {
	root, err := os.OpenRoot(wtPath)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeRootFileAtomic(root, filepath.FromSlash(rel), data, 0o644)
}

func editWorktreeContent(wtPath, rel, oldText, newText string) error {
	root, err := os.OpenRoot(wtPath)
	if err != nil {
		return err
	}
	defer root.Close()
	native := filepath.FromSlash(rel)
	f, err := root.Open(native)
	if err != nil {
		return err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return statErr
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return workspace.ErrNotRegularFile
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxWorktreeEditBytes+1))
	closeErr := f.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return err
	}
	if len(raw) > maxWorktreeEditBytes {
		return workspace.ErrTooLarge
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return errEditTargetBinary
	}
	src := string(raw)
	if strings.Count(src, oldText) != 1 {
		return errEditNotUnique
	}
	updated := strings.Replace(src, oldText, newText, 1)
	if len(updated) > maxWorktreeEditBytes {
		return workspace.ErrTooLarge
	}
	return writeRootFileAtomic(root, native, []byte(updated), info.Mode().Perm())
}

func writeRootFileAtomic(root *os.Root, native string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(native)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmpName := ".yuanjian-tmp-" + ulid.Make().String()
	if dir != "." {
		tmpName = filepath.Join(dir, tmpName)
	}
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmpName) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return root.Rename(tmpName, native)
}
