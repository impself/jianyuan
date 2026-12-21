package gitws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const (
	worktreesDirName = "worktrees"
	shadowDirName    = "shadow-git"
	tmpDirName       = "tmp"
	tmpPrefix        = "gitws-"
	taskRefPrefix    = "refs/yuanjian/tasks/"
)

var baselineCommitConfig = []string{
	"-c", "user.name=Yuanjian",
	"-c", "user.email=yuanjian@local",
	"-c", "commit.gpgsign=false",
}

func (m *Manager) worktreesDir() string { return filepath.Join(m.dataDir, worktreesDirName) }
func (m *Manager) shadowDir() string    { return filepath.Join(m.dataDir, shadowDirName) }
func (m *Manager) tmpDir() string       { return filepath.Join(m.dataDir, tmpDirName) }

func (m *Manager) worktreePath(taskID string) string {
	return filepath.Join(m.worktreesDir(), taskID)
}

func (m *Manager) shadowRepoPath(projectID string) string {
	return filepath.Join(m.shadowDir(), projectID+".git")
}

func taskShadowRef(taskID string) string {
	return taskRefPrefix + taskID
}

// createWorktree 按项目类型切出任务独占的隔离 Worktree。
// Git 仓库有 HEAD 提交时基于原仓库切出并叠加允许范围内的未提交变更；
// 普通目录（或无提交的 Git 仓库）走隐藏影子裸仓，绝不向原目录写入 .git。
func (m *Manager) createWorktree(ctx context.Context, project *store.Project, scope workspace.Scope, taskID string) (string, error) {
	wtPath := m.worktreePath(taskID)
	if err := os.MkdirAll(m.worktreesDir(), 0o755); err != nil {
		return "", fmt.Errorf("gitws: create worktrees dir: %w", err)
	}
	if project.IsGitRepo {
		if _, err := RunGit(ctx, m.gitBin, scope.RootPath(), "rev-parse", "--verify", "HEAD"); err == nil {
			if err := m.createGitWorktree(ctx, scope, taskID, wtPath); err != nil {
				_ = m.removeWorktree(ctx, project, taskID, wtPath)
				return "", err
			}
			return wtPath, nil
		}
	}
	if err := m.createShadowWorktree(ctx, project.ProjectID, scope, taskID, wtPath); err != nil {
		_ = m.removeWorktree(ctx, project, taskID, wtPath)
		return "", err
	}
	return wtPath, nil
}

// createGitWorktree 在 wtPath 创建游离 HEAD Worktree，清理禁读文件并叠加用户允许范围内的未提交变更。
// 所有修改仅作用于 wtPath 的游离 HEAD，绝不触碰原仓库的分支、HEAD、暂存区或工作文件。
func (m *Manager) createGitWorktree(ctx context.Context, scope workspace.Scope, taskID, wtPath string) error {
	rootPath := scope.RootPath()
	if _, err := RunGit(ctx, m.gitBin, rootPath, "worktree", "prune"); err != nil {
		return fmt.Errorf("gitws: prune git worktrees: %w", err)
	}
	if _, err := RunGit(ctx, m.gitBin, rootPath, "worktree", "add", "--detach", wtPath, "HEAD"); err != nil {
		return fmt.Errorf("gitws: add git worktree: %w", err)
	}

	// 若 HEAD 已追踪禁读文件，仅在隔离 Worktree 内剔除，防止模型经 Worktree 读取敏感内容。
	if err := stripDeniedFromWorktree(wtPath, scope); err != nil {
		return fmt.Errorf("gitws: strip denied paths from worktree %s: %w", taskID, err)
	}

	// 同步允许范围内的已暂存/未暂存改动（--no-renames 拆成 D+A，--no-ext-diff/--no-textconv 禁触发仓库配置驱动）。
	diffOut, err := RunGit(ctx, m.gitBin, rootPath, "diff", "--name-status", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", "HEAD")
	if err != nil {
		return fmt.Errorf("gitws: inspect git diff: %w", err)
	}
	untrackedOut, err := RunGit(ctx, m.gitBin, rootPath, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return fmt.Errorf("gitws: list untracked files: %w", err)
	}

	srcRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Errorf("gitws: open source root: %w", err)
	}
	defer srcRoot.Close()
	dstRoot, err := os.OpenRoot(wtPath)
	if err != nil {
		return fmt.Errorf("gitws: open worktree root: %w", err)
	}
	defer dstRoot.Close()

	var forcedAdd []string
	if err := applyDiffEntries(srcRoot, dstRoot, scope, diffOut, &forcedAdd); err != nil {
		return err
	}
	for _, rel := range splitNul(untrackedOut) {
		rel = filepath.ToSlash(rel)
		if rel == "" || scope.Allows(rel, false) != nil {
			continue
		}
		if err := copyRegularFile(srcRoot, dstRoot, rel); err != nil {
			return fmt.Errorf("gitws: copy untracked %s: %w", rel, err)
		}
	}

	// 把基线快照提交到游离 HEAD，后续 git diff HEAD 即纯净反映 AI 修改。
	if _, err := RunGit(ctx, m.gitBin, wtPath, "add", "-A"); err != nil {
		return fmt.Errorf("gitws: stage worktree baseline: %w", err)
	}
	if len(forcedAdd) > 0 {
		var buf bytes.Buffer
		for _, rel := range forcedAdd {
			buf.WriteString(rel)
			buf.WriteByte(0)
		}
		if _, err := runGit(ctx, m.gitBin, wtPath, nil, &buf, "add", "-f", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return fmt.Errorf("gitws: force-stage tracked additions: %w", err)
		}
	}
	if _, err := RunGit(ctx, m.gitBin, wtPath, "diff", "--cached", "--quiet"); err != nil {
		var gitErr *GitError
		if !errors.As(err, &gitErr) || gitErr.ExitCode != 1 {
			return fmt.Errorf("gitws: check staged baseline: %w", err)
		}
		commitArgs := append(append([]string{}, baselineCommitConfig...), "commit", "--no-verify", "-m", "yuanjian baseline "+taskID)
		if _, err := RunGit(ctx, m.gitBin, wtPath, commitArgs...); err != nil {
			return fmt.Errorf("gitws: commit worktree baseline: %w", err)
		}
	}
	return nil
}

// ensureShadowRepo 确保 <DATA_DIR>/shadow-git/<project_id>.git 裸仓存在且可工作。
func (m *Manager) ensureShadowRepo(ctx context.Context, projectID string) (string, error) {
	bareDir := m.shadowRepoPath(projectID)
	if info, err := os.Stat(filepath.Join(bareDir, "HEAD")); err == nil && info.Mode().IsRegular() {
		return bareDir, nil
	}
	if err := os.MkdirAll(m.shadowDir(), 0o755); err != nil {
		return "", fmt.Errorf("gitws: create shadow-git dir: %w", err)
	}
	if _, err := RunGit(ctx, m.gitBin, "", "init", "--bare", "--initial-branch=main", bareDir); err != nil {
		return "", fmt.Errorf("gitws: init shadow bare repo: %w", err)
	}
	return bareDir, nil
}

// createShadowWorktree 在隐藏影子裸仓中记录允许范围快照并切出独立 Worktree。
// 原目录全程只读，绝不新建 .git 或任何文件。
func (m *Manager) createShadowWorktree(ctx context.Context, projectID string, scope workspace.Scope, taskID, wtPath string) error {
	bareDir, err := m.ensureShadowRepo(ctx, projectID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.tmpDir(), 0o755); err != nil {
		return fmt.Errorf("gitws: create tmp dir: %w", err)
	}
	stageDir, err := os.MkdirTemp(m.tmpDir(), tmpPrefix+"stage-")
	if err != nil {
		return fmt.Errorf("gitws: create stage dir: %w", err)
	}
	defer removeAllForce(stageDir)

	idxFile, err := os.CreateTemp(m.tmpDir(), tmpPrefix+"idx-")
	if err != nil {
		return fmt.Errorf("gitws: create temp index: %w", err)
	}
	idxPath := idxFile.Name()
	_ = idxFile.Close()
	defer os.Remove(idxPath)

	if err := copyAllowedTree(ctx, scope, stageDir); err != nil {
		return err
	}
	gitEnv := []string{"GIT_INDEX_FILE=" + idxPath}
	baseArgs := []string{"--git-dir=" + bareDir, "--work-tree=" + stageDir}
	gitInStage := func(args ...string) ([]byte, error) {
		return runGit(ctx, m.gitBin, stageDir, gitEnv, nil, append(append([]string{}, baseArgs...), args...)...)
	}

	if _, err := gitInStage("read-tree", "--empty"); err != nil {
		return fmt.Errorf("gitws: reset shadow index: %w", err)
	}
	if _, err := gitInStage("add", "-f", "-A", "--", "."); err != nil {
		return fmt.Errorf("gitws: stage shadow snapshot: %w", err)
	}
	treeOut, err := gitInStage("write-tree")
	if err != nil {
		return fmt.Errorf("gitws: write shadow tree: %w", err)
	}
	treeOID := strings.TrimSpace(string(treeOut))
	commitArgs := append(append([]string{}, baselineCommitConfig...), "--git-dir="+bareDir, "commit-tree", treeOID, "-m", "yuanjian baseline "+taskID)
	commitOut, err := runGit(ctx, m.gitBin, "", gitEnv, nil, commitArgs...)
	if err != nil {
		return fmt.Errorf("gitws: commit shadow snapshot: %w", err)
	}
	commitOID := strings.TrimSpace(string(commitOut))
	if _, err := RunGit(ctx, m.gitBin, "", "--git-dir="+bareDir, "update-ref", taskShadowRef(taskID), commitOID); err != nil {
		return fmt.Errorf("gitws: update shadow ref: %w", err)
	}
	if _, err := RunGit(ctx, m.gitBin, "", "--git-dir="+bareDir, "worktree", "add", "--detach", wtPath, commitOID); err != nil {
		return fmt.Errorf("gitws: add shadow worktree: %w", err)
	}
	return nil
}

// removeWorktree 安全销毁任务 Worktree 并清理关联的 Git 元数据与影子引用。
func (m *Manager) removeWorktree(ctx context.Context, project *store.Project, taskID, wtPath string) error {
	expected := m.worktreePath(taskID)
	if filepath.Clean(wtPath) != expected {
		return fmt.Errorf("gitws: refuse to remove unexpected worktree path %q", wtPath)
	}
	var errs []error
	info, statErr := os.Lstat(wtPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("gitws: stat worktree %s: %w", taskID, statErr))
	}
	if statErr == nil && isLinkOrReparse(info) {
		if err := os.Remove(wtPath); err != nil {
			errs = append(errs, fmt.Errorf("gitws: remove linked worktree %s: %w", taskID, err))
		}
		return errors.Join(errs...)
	}

	// 仅在登记根路径仍未变更时才对原仓库执行 git worktree 清理，防止根路径被换成外部仓库联接。
	validGitRoot := false
	if project != nil && project.IsGitRepo {
		_, scopeErr := workspace.ScopeOf(project)
		validGitRoot = scopeErr == nil
	}
	if project != nil {
		if validGitRoot && statErr == nil {
			_, _ = RunGit(ctx, m.gitBin, project.RootPath, "worktree", "remove", "--force", wtPath)
		}
		bareDir := m.shadowRepoPath(project.ProjectID)
		if _, err := os.Stat(filepath.Join(bareDir, "HEAD")); err == nil {
			if statErr == nil {
				_, _ = RunGit(ctx, m.gitBin, "", "--git-dir="+bareDir, "worktree", "remove", "--force", wtPath)
			}
			_, _ = RunGit(ctx, m.gitBin, "", "--git-dir="+bareDir, "update-ref", "-d", taskShadowRef(taskID))
			_, _ = RunGit(ctx, m.gitBin, "", "--git-dir="+bareDir, "worktree", "prune")
		}
	}
	if _, err := os.Lstat(wtPath); err == nil {
		if err := removeAllForce(wtPath); err != nil {
			errs = append(errs, fmt.Errorf("gitws: remove worktree dir %s: %w", taskID, err))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("gitws: re-stat worktree %s: %w", taskID, err))
	}
	if validGitRoot {
		_, _ = RunGit(ctx, m.gitBin, project.RootPath, "worktree", "prune")
	}
	return errors.Join(errs...)
}

func applyDiffEntries(srcRoot, dstRoot *os.Root, scope workspace.Scope, raw []byte, forcedAdd *[]string) error {
	parts := splitNul(raw)
	for i := 0; i+1 < len(parts); i += 2 {
		status, rel := parts[i], filepath.ToSlash(parts[i+1])
		if status == "" || rel == "" || scope.Allows(rel, false) != nil {
			continue
		}
		if status == "D" {
			if err := dstRoot.Remove(filepath.FromSlash(rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("gitws: delete %s in worktree: %w", rel, err)
			}
			continue
		}
		info, err := srcRoot.Lstat(filepath.FromSlash(rel))
		if errors.Is(err, os.ErrNotExist) {
			// 暂存区有新增或修改，但工作树文件已被删。
			if rmErr := dstRoot.Remove(filepath.FromSlash(rel)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("gitws: delete missing %s in worktree: %w", rel, rmErr)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("gitws: stat %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := copyRegularFile(srcRoot, dstRoot, rel); err != nil {
			return fmt.Errorf("gitws: copy modified %s: %w", rel, err)
		}
		if status == "A" {
			*forcedAdd = append(*forcedAdd, rel)
		}
	}
	return nil
}

func stripDeniedFromWorktree(wtPath string, scope workspace.Scope) error {
	root, err := os.OpenRoot(wtPath)
	if err != nil {
		return err
	}
	defer root.Close()
	var toRemove []string
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if rel == "." || rel == ".git" {
			if rel == ".git" && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if scope.Allows(rel, true) != nil {
				toRemove = append(toRemove, rel)
				return fs.SkipDir
			}
			return nil
		}
		if scope.Allows(rel, false) != nil {
			toRemove = append(toRemove, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, rel := range toRemove {
		if err := root.RemoveAll(filepath.FromSlash(rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func copyAllowedTree(ctx context.Context, scope workspace.Scope, dstDir string) error {
	srcRoot, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		return fmt.Errorf("gitws: open source root: %w", err)
	}
	defer srcRoot.Close()
	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		return fmt.Errorf("gitws: open stage dir: %w", err)
	}
	defer dstRoot.Close()

	return fs.WalkDir(srcRoot.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if scope.Allows(rel, true) != nil {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || scope.Allows(rel, false) != nil {
			return nil
		}
		if err := copyRegularFile(srcRoot, dstRoot, rel); err != nil {
			return fmt.Errorf("gitws: copy %s: %w", rel, err)
		}
		return nil
	})
}

func copyRegularFile(srcRoot, dstRoot *os.Root, rel string) error {
	native := filepath.FromSlash(rel)
	if dir := filepath.Dir(native); dir != "." {
		if err := dstRoot.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	src, err := srcRoot.Open(native)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	dst, err := dstRoot.OpenFile(native, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	return errors.Join(copyErr, closeErr)
}

func splitNul(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	trimmed := bytes.TrimSuffix(raw, []byte{0})
	if len(trimmed) == 0 {
		return nil
	}
	return strings.Split(string(trimmed), "\x00")
}

// isLinkOrReparse 识别符号链接与 Windows NTFS 目录联接（Go os.Lstat 对后者报 ModeIrregular）。
func isLinkOrReparse(info fs.FileInfo) bool {
	return info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
}

// removeAllForce 删除目标前检查链接/目录联接并仅清理普通文件只读位，绝不跟随链接修改或删除目标内容。
func removeAllForce(target string) error {
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil && isLinkOrReparse(info) {
		return os.Remove(target)
	}
	if err := os.RemoveAll(target); err == nil {
		return nil
	}
	_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return nil
		}
		if fi, statErr := d.Info(); statErr == nil && fi.Mode()&0o200 == 0 {
			_ = os.Chmod(p, fi.Mode()|0o200)
		}
		return nil
	})
	return os.RemoveAll(target)
}
