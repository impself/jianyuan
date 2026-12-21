// Package gitws 管理便携 MinGit、普通目录影子裸仓、任务隔离 Worktree 与项目级独占写锁。
package gitws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	defaultGitTimeout = 60 * time.Second
	maxGitStderrBytes = 8 << 10
)

// ErrGitNotFound：未找到内嵌 MinGit 或系统 git 可执行文件。
var ErrGitNotFound = errors.New("gitws: git executable not found")

// GitError 记录失败的 Git 命令与截断后的 stderr 摘要。
type GitError struct {
	Args     []string
	ExitCode int
	Stderr   string
	Err      error
}

func (e *GitError) Error() string {
	cmd := "git"
	if len(e.Args) > 0 {
		cmd = "git " + e.Args[0]
	}
	if e.Stderr != "" {
		return fmt.Errorf("gitws: %s failed (exit %d): %s: %w", cmd, e.ExitCode, e.Stderr, e.Err).Error()
	}
	return fmt.Errorf("gitws: %s failed (exit %d): %w", cmd, e.ExitCode, e.Err).Error()
}

func (e *GitError) Unwrap() error { return e.Err }

// ResolveGitBin 按优先级定位 Git 可执行文件：
// 环境变量 YUANJIAN_GIT_BIN -> 可执行文件旁内嵌 mingit -> 系统 PATH。
func ResolveGitBin() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("YUANJIAN_GIT_BIN")); explicit != "" {
		info, err := os.Stat(explicit)
		if err != nil {
			return "", fmt.Errorf("%w: YUANJIAN_GIT_BIN=%q: %w", ErrGitNotFound, explicit, err)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%w: YUANJIAN_GIT_BIN=%q is not a regular file", ErrGitNotFound, explicit)
		}
		return filepath.Clean(explicit), nil
	}
	if exe, err := os.Executable(); err == nil {
		base := filepath.Dir(exe)
		for _, rel := range []string{
			filepath.Join("mingit", "cmd", "git.exe"),
			filepath.Join("mingit", "mingw64", "bin", "git.exe"),
		} {
			candidate := filepath.Join(base, rel)
			if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
				return candidate, nil
			}
		}
	}
	path, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrGitNotFound, err)
	}
	return path, nil
}

// RunGit 在 dir 目录执行 Git 命令，强制启用 UTF-8 中文路径、关闭行尾改写并禁用 hooks 与 fsmonitor。
func RunGit(ctx context.Context, gitBin, dir string, args ...string) ([]byte, error) {
	return runGit(ctx, gitBin, dir, nil, nil, args...)
}

func runGit(ctx context.Context, gitBin, dir string, extraEnv []string, stdin io.Reader, args ...string) ([]byte, error) {
	if gitBin == "" {
		resolved, err := ResolveGitBin()
		if err != nil {
			return nil, err
		}
		gitBin = resolved
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultGitTimeout)
		defer cancel()
	}
	fullArgs := make([]string, 0, 10+len(args))
	fullArgs = append(fullArgs,
		"-c", "core.quotepath=false",
		"-c", "core.autocrlf=false",
		"-c", "core.longpaths=true",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=NUL",
	)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, gitBin, fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = minimalGitEnv(extraEnv)
	cmd.Stdin = stdin
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	var stdout bytes.Buffer
	stderr := &limitedBuffer{max: maxGitStderrBytes}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return stdout.Bytes(), &GitError{
			Args:     args,
			ExitCode: -1,
			Stderr:   strings.TrimSpace(stderr.String()),
			Err:      ctxErr,
		}
	}
	exitCode := -1
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		exitCode = exitErr.ExitCode()
	}
	return stdout.Bytes(), &GitError{
		Args:     args,
		ExitCode: exitCode,
		Stderr:   strings.TrimSpace(stderr.String()),
		Err:      err,
	}
}

func minimalGitEnv(extra []string) []string {
	keys := []string{"PATH", "SYSTEMROOT", "WINDIR", "TEMP", "TMP", "LOCALAPPDATA", "APPDATA", "HOME", "USERPROFILE"}
	env := make([]string, 0, len(keys)+len(extra)+3)
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	// 隔离用户/系统 gitconfig 与交互提示，避免 gpgsign、autocrlf 或 credential helper 干扰。
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=NUL",
		"GIT_TERMINAL_PROMPT=0",
	)
	env = append(env, extra...)
	return env
}

// limitedBuffer 只保留前 max 字节，防止异常子进程 stderr 撑爆内存。
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	total := len(p)
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = b.buf.Write(p)
	}
	return total, nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }
