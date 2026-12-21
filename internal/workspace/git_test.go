package workspace

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitState(t *testing.T) {
	const oid, packed = "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d", "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c"

	t.Run("loose ref", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, ".git/HEAD", "ref: refs/heads/main\n")
		writeFileAt(t, root, ".git/refs/heads/main", oid+"\n")
		branch, commit, err := GitState(root)
		if err != nil || branch != "main" || commit != oid {
			t.Fatalf("GitState = (%q, %q, %v), want (main, %s, nil)", branch, commit, err, oid)
		}
	})

	t.Run("packed ref", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, ".git/HEAD", "ref: refs/heads/feature/x\n")
		writeFileAt(t, root, ".git/packed-refs", "# pack-refs with: peeled\n"+packed+" refs/heads/feature/x\n")
		branch, commit, err := GitState(root)
		if err != nil || branch != "feature/x" || commit != packed {
			t.Fatalf("GitState = (%q, %q, %v), want (feature/x, %s, nil)", branch, commit, err, packed)
		}
	})

	t.Run("detached head", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, ".git/HEAD", oid+"\n")
		branch, commit, err := GitState(root)
		if err != nil || branch != "" || commit != oid {
			t.Fatalf("GitState = (%q, %q, %v), want (no branch, %s, nil)", branch, commit, err, oid)
		}
	})

	t.Run("branch without commits", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, ".git/HEAD", "ref: refs/heads/main\n")
		branch, commit, err := GitState(root)
		if err != nil || branch != "main" || commit != "" {
			t.Fatalf("GitState = (%q, %q, %v), want (main, no commit, nil)", branch, commit, err)
		}
	})

	t.Run("linked worktree with local metadata", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, ".git", "gitdir: main/.git/worktrees/wt\n")
		writeFileAt(t, root, "main/.git/worktrees/wt/HEAD", "ref: refs/heads/wt\n")
		writeFileAt(t, root, "main/.git/worktrees/wt/commondir", "../../\n")
		writeFileAt(t, root, "main/.git/refs/heads/wt", oid+"\n")
		branch, commit, err := GitState(root)
		if err != nil || branch != "wt" || commit != oid {
			t.Fatalf("GitState = (%q, %q, %v), want (wt, %s, nil)", branch, commit, err, oid)
		}
	})

	t.Run("rejects references outside refs", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, ".git/HEAD", "ref: ../../outside\n")
		if _, _, err := GitState(root); err == nil {
			t.Fatal("accepted a HEAD reference that leaves the git directory")
		}
	})

	t.Run("sha-256 repository", func(t *testing.T) {
		root := t.TempDir()
		oid := strings.Repeat("ab", 32)
		writeFileAt(t, root, ".git/HEAD", oid+"\n")
		if _, commit, err := GitState(root); err != nil || commit != oid {
			t.Fatalf("GitState = (_, %q, %v), want (%s, nil)", commit, err, oid)
		}
	})

	t.Run("rejects text that is not a commit id", func(t *testing.T) {
		root := t.TempDir()
		// 引用文件可以指向工作区之外的任意文本：不能原样当作提交号带出去。
		writeFileAt(t, root, ".git/HEAD", "ref: refs/heads/main\n")
		writeFileAt(t, root, ".git/refs/heads/main", "any text from outside the workspace\n")
		if _, commit, err := GitState(root); err == nil || commit != "" {
			t.Fatalf("GitState = (_, %q, %v), want an error and no commit", commit, err)
		}
		writeFileAt(t, root, ".git/HEAD", "not a commit\n")
		if _, _, err := GitState(root); err == nil {
			t.Fatal("accepted a detached HEAD that does not name a commit")
		}
	})

	t.Run("rejects control characters in the reference", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, ".git/HEAD", "ref: refs/heads/main\nforged\n")
		if _, _, err := GitState(root); err == nil {
			t.Fatal("accepted a HEAD reference that carries a line break")
		}
	})

	t.Run("refuses oversized metadata", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, ".git/HEAD", strings.Repeat("0", maxGitMetaBytes+1))
		if _, _, err := GitState(root); err == nil {
			t.Fatal("read a HEAD larger than the size limit without complaint")
		}
	})

	t.Run("ordinary directory", func(t *testing.T) {
		if _, _, err := GitState(t.TempDir()); err == nil {
			t.Fatal("accepted a directory without .git")
		}
	})
}

// runGit 在 dir 里执行 git 并返回去掉首尾空白的输出。
func runGit(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// initGitRepo 在 dir 建一个带一次提交的真实 Git 仓库，返回 HEAD 的提交号；本机没有 git 时让调用方跳过。
func initGitRepo(t *testing.T, dir string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available")
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := runGit(t, dir, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	oid, err := runGit(t, dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("git rev-parse: %v: %s", err, oid)
	}
	return oid
}

// 真实仓库对照：分支与提交必须与 git 自己报告的一致。
func TestGitStateMatchesGit(t *testing.T) {
	root := t.TempDir()
	want := initGitRepo(t, root)
	branch, commit, err := GitState(root)
	if err != nil || branch != "main" || commit != want {
		t.Fatalf("GitState = (%q, %q, %v), want (main, %s, nil)", branch, commit, err, want)
	}
}

func TestGitStateDoesNotUseUnselectedWorktreeMetadata(t *testing.T) {
	parent := t.TempDir()
	main := filepath.Join(parent, "main")
	writeFileAt(t, main, "README.txt", "test repository\n")
	initGitRepo(t, main)
	linked := filepath.Join(parent, "linked")
	if out, err := runGit(t, main, "worktree", "add", "-q", "-b", "linked", linked); err != nil {
		t.Fatalf("git worktree add: %v: %s", err, out)
	}
	if branch, commit, err := GitState(linked); branch != "" || commit != "" || !errors.Is(err, ErrPathDenied) {
		t.Fatalf("GitState = (%q, %q, %v), want no metadata from the sibling repository", branch, commit, err)
	}
}
