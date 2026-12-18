package workspace

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"yuanjian/internal/store"
)

// writeFile 在 p 处写一个文件，必要时建出上级目录。
func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

// writeFileAt 在 root 下写一个相对路径（slash 分隔）的文件。
func writeFileAt(t *testing.T, root, rel, content string) {
	t.Helper()
	writeFile(t, filepath.Join(root, filepath.FromSlash(rel)), content)
}

// snapshotTree 记录目录下每个条目的相对路径与类型，用来证明一次操作前后原目录没有任何变化。
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		kind := "file"
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			kind = "symlink" // 目录联接也在这里：WalkDir 不会跟随它
		case d.IsDir():
			kind = "dir"
		}
		snap[filepath.ToSlash(rel)] = kind
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return snap
}

// makeJunction 在 link 处建一个指向 target 的目录联接。它在 Windows 上不需要任何特权，
// 是符号链接在测试里的等价物（两者都是重解析点，EvalSymlinks 一视同仁）。
func makeJunction(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("directory junctions are a Windows concept")
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		`$ErrorActionPreference='Stop'; New-Item -ItemType Junction -Path $env:YUANJIAN_TEST_LINK -Target $env:YUANJIAN_TEST_TARGET | Out-Null`)
	cmd.Env = append(os.Environ(), "YUANJIAN_TEST_LINK="+link, "YUANJIAN_TEST_TARGET="+target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create junction %s -> %s: %v\n%s", link, target, err, out)
	}
	// 先于 t.TempDir 的清理执行：只摘掉联接本身，绝不碰它指向的目录。
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil {
			t.Errorf("remove junction: %v", err)
		}
	})
	got, err := os.Readlink(link)
	if err != nil || !strings.EqualFold(got, target) {
		t.Fatalf("junction target = %q (%v), want %q", got, err, target)
	}
}

// makeSymlink 在 link 处建一个文件符号链接；没有特权时让调用方跳过这一项。
func makeSymlink(t *testing.T, target, link string) bool {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("this suite exercises links through Windows junctions")
	}
	err := os.Symlink(target, link)
	if errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD) {
		return false
	}
	if err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
	return true
}

// openTestDB 在临时目录里开一个真实的 SQLite 库。
func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	return db
}

// newScope 用给定的范围配置构造 Scope。
func newScope(t *testing.T, root string, allowed, denied []string) Scope {
	t.Helper()
	scope, err := NewScope(root, allowed, denied)
	if err != nil {
		t.Fatalf("NewScope(%s): %v", root, err)
	}
	return scope
}

// resolvedRel 解析 requested 并返回它相对真实根目录的路径，失败时让测试结束。
func resolvedRel(t *testing.T, s Scope, requested string) string {
	t.Helper()
	resolved, err := ResolveSafePath(s, requested)
	if err != nil {
		t.Fatalf("ResolveSafePath(%q): %v", requested, err)
	}
	rel, err := filepath.Rel(s.real, resolved)
	if err != nil {
		t.Fatalf("%s is not under the real root %s: %v", resolved, s.real, err)
	}
	return filepath.ToSlash(rel)
}

func assertDenied(t *testing.T, requested string, err error) {
	t.Helper()
	if !errors.Is(err, ErrPathDenied) {
		t.Errorf("ResolveSafePath(%q) error = %v, want ErrPathDenied", requested, err)
	}
}

// seedProject 建一个带各种文件的普通目录，并返回项目行（尚未入库）。
func seedProject(t *testing.T) (root string, project *store.Project) {
	t.Helper()
	// 根目录本身带中文和空格：路径处理必须与此无关。
	root = filepath.Join(t.TempDir(), "张三 My Data", "元鉴")
	writeFileAt(t, root, "src/main.go", "package main\n")
	writeFileAt(t, root, "src/util/helpers.go", "package util\n")
	writeFileAt(t, root, "docs/readme.md", "# readme\n")
	writeFileAt(t, root, "中文/说明.md", "说明\n")
	writeFileAt(t, root, ".env", "TOKEN=should-never-be-read\n")
	writeFileAt(t, root, "sub/.env", "TOKEN=nested-secret\n")
	writeFileAt(t, root, "secrets/key.txt", "top secret\n")
	writeFileAt(t, root, ".git/HEAD", "ref: refs/heads/main\n")
	return root, &store.Project{ProjectID: "proj-1", RootPath: root, Name: "元鉴"}
}

func TestDetectGit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, root string)
		want    bool
	}{
		{"plain directory stays plain", func(*testing.T, string) {}, false},
		{"git work tree", func(t *testing.T, root string) {
			writeFileAt(t, root, ".git/HEAD", "ref: refs/heads/main\n")
		}, true},
		{"linked worktree keeps .git as a file", func(t *testing.T, root string) {
			writeFileAt(t, root, ".git", "gitdir: ../.git/worktrees/x\n")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.arrange(t, root)
			before := snapshotTree(t, root)

			got, err := DetectGit(root)
			if err != nil {
				t.Fatalf("DetectGit: %v", err)
			}
			if got != tc.want {
				t.Errorf("DetectGit = %v, want %v", got, tc.want)
			}
			if after := snapshotTree(t, root); !maps.Equal(after, before) {
				t.Errorf("DetectGit must not touch the directory:\n before %v\n after  %v", before, after)
			}
			if _, err := os.Stat(filepath.Join(root, ".git")); tc.want == false && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("DetectGit created a .git entry: %v", err)
			}
		})
	}
}

func TestResolveSafePath(t *testing.T) {
	root, _ := seedProject(t)
	scope := newScope(t, root, nil, nil)

	for _, tc := range []struct {
		name      string
		requested string
		wantRel   string // 空串表示必须被拒绝
	}{
		{"root itself", ".", "."},
		{"file inside", "src/main.go", "src/main.go"},
		{"backslashes are accepted", `src\util\helpers.go`, "src/util/helpers.go"},
		{"dots collapse before the check", "src/./util/../main.go", "src/main.go"},
		{"absolute path inside the root", filepath.Join(root, "src", "main.go"), "src/main.go"},
		{"chinese path", "中文/说明.md", "中文/说明.md"},
		{"case insensitive", "SRC/MAIN.GO", "src/main.go"},
		{"missing file inside is resolvable", "src/missing.go", "src/missing.go"},

		{"../../ escapes", `..\..\Windows\win.ini`, ""},
		{"sibling directory", "../other/other.txt", ""},
		{"absolute path outside", `C:\other.txt`, ""},
		{"path rooted without a drive", `\other.txt`, ""},
		{"path relative to a drive", `C:other.txt`, ""},
		{"denied .env", ".env", ""},
		{"denied nested .env", "sub/.env", ""},
		{"denied secrets", "secrets/key.txt", ""},
		{"denied nested secrets", "sub/secrets/key.txt", ""},
		{"denied .git", ".git/HEAD", ""},
		{"trailing dot aliases .env", ".env.", ""},
		{"trailing space inside the path", "src /main.go", ""},
		{"NTFS data stream", ".env::$DATA", ""},
		{"8.3 short name", "ENV~1", ""},
		{"8.3 short name with extension", "src/LONGFI~1.GO", ""},
		{"empty path", "  ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := ResolveSafePath(scope, tc.requested)
			if tc.wantRel == "" {
				assertDenied(t, tc.requested, err)
				return
			}
			if err != nil {
				t.Fatalf("ResolveSafePath(%q): %v", tc.requested, err)
			}
			if rel, err := filepath.Rel(scope.real, resolved); err != nil || filepath.ToSlash(rel) != tc.wantRel {
				t.Errorf("resolved to %q (%v), want %q under %s", resolved, err, tc.wantRel, scope.real)
			}
		})
	}
}

func TestResolveSafePath_GitIsAlwaysDenied(t *testing.T) {
	root, _ := seedProject(t)
	// 就算用户把禁读名单清空，.git 仍然读不了：里面可能有带凭据的远程地址。
	scope := newScope(t, root, nil, []string{})
	_, err := ResolveSafePath(scope, ".git/config")
	assertDenied(t, ".git/config", err)
	if _, err := ResolveSafePath(scope, "src/main.go"); err != nil {
		t.Errorf("an empty denied list must not block ordinary files: %v", err)
	}
}

func TestResolveSafePath_NarrowedAllowedPaths(t *testing.T) {
	root, _ := seedProject(t)
	scope := newScope(t, root, []string{"src", "docs/"}, nil)
	if got := resolvedRel(t, scope, "src/util/helpers.go"); got != "src/util/helpers.go" {
		t.Errorf("allowed file resolved to %q", got)
	}
	_, err := ResolveSafePath(scope, "docs/readme.md")
	if err != nil {
		t.Errorf("a trailing slash in allowed_paths must not break matching: %v", err)
	}
	_, err = ResolveSafePath(scope, "中文/说明.md")
	if !errors.Is(err, ErrPathDenied) || !strings.Contains(err.Error(), "outside allowed_paths") {
		t.Errorf("file outside allowed_paths: error = %v, want ErrPathDenied mentioning allowed_paths", err)
	}
	full := newScope(t, root, []string{"src", "."}, nil)
	if _, err := ResolveSafePath(full, "中文/说明.md"); err != nil {
		t.Errorf("the root scope includes paths outside src: %v", err)
	}
}

func TestNewScope_RejectsBadConfiguration(t *testing.T) {
	root, _ := seedProject(t)
	for name, build := range map[string]func() (Scope, error){
		"relative root":        func() (Scope, error) { return NewScope("projects/x", nil, nil) },
		"missing root":         func() (Scope, error) { return NewScope(filepath.Join(root, "nope"), nil, nil) },
		"root is a file":       func() (Scope, error) { return NewScope(filepath.Join(root, ".env"), nil, nil) },
		"allowed leaves root":  func() (Scope, error) { return NewScope(root, []string{"../x"}, nil) },
		"empty allowed rule":   func() (Scope, error) { return NewScope(root, []string{" "}, nil) },
		"denied is absolute":   func() (Scope, error) { return NewScope(root, nil, []string{`C:\Windows`}) },
		"denied uses a stream": func() (Scope, error) { return NewScope(root, nil, []string{"a:b"}) },
	} {
		if scope, err := build(); err == nil {
			t.Errorf("%s: NewScope = %+v, want an error", name, scope)
		}
	}
}

func TestResolveSafePath_LinksCannotEscape(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("links are exercised through Windows junctions")
	}
	root, _ := seedProject(t)
	scope := newScope(t, root, nil, nil)
	outside := t.TempDir()
	writeFileAt(t, outside, "secret.txt", "outside\n")

	t.Run("junction to a directory outside the root", func(t *testing.T) {
		makeJunction(t, filepath.Join(root, "escape"), outside)
		for _, requested := range []string{"escape", "escape/secret.txt", "escape/missing.txt"} {
			_, err := ResolveSafePath(scope, requested)
			assertDenied(t, requested, err)
		}
	})
	t.Run("junction to a denied directory inside the root", func(t *testing.T) {
		// 字面上看 alias/key.txt 完全无害，解析之后才知道它就是 secrets/key.txt。
		makeJunction(t, filepath.Join(root, "alias"), filepath.Join(root, "secrets"))
		_, err := ResolveSafePath(scope, "alias/key.txt")
		assertDenied(t, "alias/key.txt", err)
	})
	t.Run("link that stays inside the root is usable", func(t *testing.T) {
		makeJunction(t, filepath.Join(root, "docs-link"), filepath.Join(root, "docs"))
		if got := resolvedRel(t, scope, "docs-link/readme.md"); got != "docs/readme.md" {
			t.Errorf("in-root junction resolved to %q, want the real docs/readme.md", got)
		}
	})
	t.Run("file symlink to the outside", func(t *testing.T) {
		if !makeSymlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(root, "leak.txt")) {
			t.Skip("creating file symlinks needs Developer Mode or administrator rights; junctions above cover the same escape")
		}
		_, err := ResolveSafePath(scope, "leak.txt")
		assertDenied(t, "leak.txt", err)
	})
}

func TestRegisteredRootChangeDeniesScanAndRead(t *testing.T) {
	ctx := t.Context()
	db := openTestDB(t)
	root := filepath.Join(t.TempDir(), "registered")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	scope := newScope(t, root, nil, nil)
	project := &store.Project{RootPath: scope.RootPath(), Name: "registered"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateRevision(ctx, db, project); err != nil {
		t.Fatalf("scan registered directory: %v", err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	makeJunction(t, root, t.TempDir())

	if _, err := ScopeOf(project); !errors.Is(err, ErrRootChanged) {
		t.Errorf("reopening registered scope = %v, want ErrRootChanged", err)
	}
	if rev, err := CreateRevision(ctx, db, project); rev != nil || !errors.Is(err, ErrRootChanged) {
		t.Errorf("refresh with changed root = (%v, %v), want no revision and ErrRootChanged", rev, err)
	}
	if manifest, err := scan(ctx, scope); manifest != nil || !errors.Is(err, ErrRootChanged) {
		t.Errorf("scan from existing scope = (%v, %v), want no manifest and ErrRootChanged", manifest, err)
	}
	if entries, err := ListAllowedDir(scope, "."); entries != nil || !errors.Is(err, ErrRootChanged) {
		t.Errorf("list from existing scope = (%v, %v), want no entries and ErrRootChanged", entries, err)
	}
	if content, _, err := ReadAllowedSlice(scope, "notes.txt", 0, 0); content != "" || !errors.Is(err, ErrRootChanged) {
		t.Errorf("read from existing scope = (%q, %v), want no content and ErrRootChanged", content, err)
	}
	var revisions, artifacts int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM revisions), (SELECT COUNT(*) FROM artifacts)`).Scan(&revisions, &artifacts); err != nil {
		t.Fatal(err)
	}
	if revisions != 1 || artifacts != 1 {
		t.Fatalf("denied scan changed the database: revisions=%d artifacts=%d, want one each", revisions, artifacts)
	}
	t.Log("registered root change denied new and existing scopes; revisions=1 artifacts=1")
}

func TestListAllowedDir(t *testing.T) {
	root, _ := seedProject(t)
	scope := newScope(t, root, nil, nil)

	got, err := ListAllowedDir(scope, ".")
	if err != nil {
		t.Fatalf("ListAllowedDir: %v", err)
	}
	var names []string
	for _, entry := range got {
		names = append(names, fmt.Sprintf("%s dir=%v", entry.Name, entry.IsDir))
		if !entry.IsDir && entry.Symlink {
			t.Errorf("%s is reported as a non-directory symlink", entry.Name)
		}
	}
	// 禁读的名字不出现在列表里；目录与文件的类型如实标注。
	want := []string{"docs dir=true", "src dir=true", "sub dir=true", "中文 dir=true"}
	if !slices.Equal(names, want) {
		t.Errorf("root listing = %v, want %v", names, want)
	}
	if got, err := ListAllowedDir(scope, "src"); err != nil || len(got) != 2 || got[0].Name != "main.go" || got[0].IsDir {
		t.Errorf("src listing = %+v (%v), want main.go and util/", got, err)
	}
	if _, err := ListAllowedDir(scope, "src/main.go"); err == nil {
		t.Error("listing a file must fail")
	}
	_, err = ListAllowedDir(scope, ".env")
	assertDenied(t, ".env", err)

	narrow := newScope(t, root, []string{"src/main.go"}, nil)
	for p, name := range map[string]string{".": "src", "src": "main.go"} {
		entries, err := ListAllowedDir(narrow, p)
		if err != nil || len(entries) != 1 || entries[0].Name != name {
			t.Errorf("ListAllowedDir(%q) = %v (%v), want only %s", p, entries, err, name)
		}
	}
}

func TestReadAllowedSlice(t *testing.T) {
	root := t.TempDir()
	scope := newScope(t, root, nil, nil)
	// 混合 CRLF 与 LF，并以换行结尾：三种情况都要按“3 行”处理。
	writeFileAt(t, root, "mixed.txt", "l1\r\nl2\nl3\r\n")

	for _, tc := range []struct {
		name  string
		start int
		end   int // 0 表示不设限
		want  string
	}{
		{"whole file", 0, 0, "l1\nl2\nl3\n"},
		{"single line", 2, 2, "l2\n"},
		{"open ended", 2, 0, "l2\nl3\n"},
		{"end beyond EOF clamps", 1, 10, "l1\nl2\nl3\n"},
		{"start beyond EOF", 5, 9, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content, truncated, err := ReadAllowedSlice(scope, "mixed.txt", tc.start, tc.end)
			if err != nil || truncated || content != tc.want {
				t.Errorf("ReadAllowedSlice(%d, %d) = (%q, %v, %v), want (%q, false, nil)",
					tc.start, tc.end, content, truncated, err, tc.want)
			}
		})
	}
	for _, rng := range [][2]int{{3, 2}, {-1, 0}, {0, -1}} {
		if _, _, err := ReadAllowedSlice(scope, "mixed.txt", rng[0], rng[1]); err == nil {
			t.Errorf("ReadAllowedSlice(%d, %d) must reject the range", rng[0], rng[1])
		}
	}

	t.Run("large files are cut on a line boundary", func(t *testing.T) {
		writeFileAt(t, root, "big.txt", strings.Repeat(strings.Repeat("x", 79)+"\n", 10_000)) // 约 800 KiB
		content, truncated, err := ReadAllowedSlice(scope, "big.txt", 0, 0)
		if err != nil || !truncated {
			t.Fatalf("big file = (truncated=%v, %v), want truncated", truncated, err)
		}
		if len(content) > maxReadBytes || !strings.HasSuffix(content, "\n") {
			t.Errorf("truncated content is %d bytes and must end on a line boundary", len(content))
		}
	})
	t.Run("binary content is refused", func(t *testing.T) {
		writeFileAt(t, root, "blob.bin", "PK\x03\x04\x00\x00")
		if _, _, err := ReadAllowedSlice(scope, "blob.bin", 0, 0); !errors.Is(err, ErrBinaryFile) {
			t.Errorf("binary file error = %v, want ErrBinaryFile", err)
		}
	})
	t.Run("oversized files are refused before being read", func(t *testing.T) {
		p := filepath.Join(root, "huge.txt")
		writeFile(t, p, "")
		if err := os.Truncate(p, maxFileBytes+1); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		if _, _, err := ReadAllowedSlice(scope, "huge.txt", 0, 0); !errors.Is(err, ErrTooLarge) {
			t.Errorf("oversized file error = %v, want ErrTooLarge", err)
		}
	})
	t.Run("directories, denied names and missing files", func(t *testing.T) {
		if _, _, err := ReadAllowedSlice(scope, ".", 0, 0); err == nil {
			t.Error("reading a directory must fail")
		}
		writeFileAt(t, root, ".env", "TOKEN=x\n")
		_, _, err := ReadAllowedSlice(scope, ".env", 0, 0)
		assertDenied(t, ".env", err)
		if _, _, err := ReadAllowedSlice(scope, "missing.txt", 0, 0); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing file error = %v, want os.ErrNotExist", err)
		}
	})
}

func TestCreateRevision(t *testing.T) {
	root, project := seedProject(t)
	db := openTestDB(t)
	ctx := t.Context()
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	before := snapshotTree(t, root)

	revision, err := CreateRevision(ctx, db, project)
	if err != nil {
		t.Fatalf("CreateRevision: %v", err)
	}
	manifest := readManifest(t, db, revision)

	// 清单只含允许访问的普通文件：.env、secrets、.git 一个都不在，路径一律用正斜杠。
	var paths []string
	for _, f := range manifest {
		paths = append(paths, f.Path)
	}
	want := []string{"docs/readme.md", "src/main.go", "src/util/helpers.go", "中文/说明.md"}
	if !slices.Equal(paths, want) {
		t.Errorf("manifest paths = %v, want %v", paths, want)
	}
	if f := manifest[2]; f.SHA256 != digest("package util\n") || f.Bytes != int64(len("package util\n")) {
		t.Errorf("manifest entry for src/util/helpers.go = %+v", f)
	}
	if revision.ManifestHash != manifestHash(manifest) || len(revision.ManifestHash) != len("sha256:")+64 {
		t.Errorf("manifest hash = %q, want the digest of the sorted manifest", revision.ManifestHash)
	}
	meta, err := db.GetArtifact(ctx, revision.ManifestArtID)
	if err != nil {
		t.Fatalf("GetArtifact: %v", err)
	}
	if meta.Kind != manifestKind || meta.ProjectID != project.ProjectID {
		t.Errorf("manifest artifact = kind %q project %q", meta.Kind, meta.ProjectID)
	}
	if got, err := db.GetRevision(ctx, revision.RevisionID); err != nil || got.ManifestArtID != revision.ManifestArtID {
		t.Errorf("stored revision = (%+v, %v)", got, err)
	}
	if after := snapshotTree(t, root); !maps.Equal(after, before) {
		t.Errorf("scanning must not write anything into the workspace:\n before %v\n after  %v", before, after)
	}
	if _, err := os.Stat(filepath.Join(root, ".git", "config")); !errors.Is(err, os.ErrNotExist) {
		t.Error("scanning touched .git")
	}

	t.Run("hash is deterministic and tracks content changes", func(t *testing.T) {
		again, err := CreateRevision(ctx, db, project)
		if err != nil {
			t.Fatalf("CreateRevision: %v", err)
		}
		if again.ManifestHash != revision.ManifestHash || again.RevisionID == revision.RevisionID {
			t.Errorf("unchanged workspace: hash %q (was %q), revision %q", again.ManifestHash, revision.ManifestHash, again.RevisionID)
		}
		writeFileAt(t, root, "src/main.go", "package main\n\nfunc main() {}\n")
		changed, err := CreateRevision(ctx, db, project)
		if err != nil {
			t.Fatalf("CreateRevision: %v", err)
		}
		if changed.ManifestHash == revision.ManifestHash {
			t.Error("editing a file must change the manifest hash")
		}
	})

	t.Run("links are never followed or listed", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("links are exercised through Windows junctions")
		}
		outside := t.TempDir()
		writeFileAt(t, outside, "outside.go", "package outside\n")
		makeJunction(t, filepath.Join(root, "vendor-link"), outside)
		rev, err := CreateRevision(ctx, db, project)
		if err != nil {
			t.Fatalf("CreateRevision: %v", err)
		}
		for _, f := range readManifest(t, db, rev) {
			if strings.HasPrefix(f.Path, "vendor-link") {
				t.Errorf("manifest followed a junction: %+v", f)
			}
		}
	})
}

// 分支与提交号是展示用的附加信息：读得到就记进版本，读不到也不能拖垮扫描。
func TestCreateRevisionGitState(t *testing.T) {
	// createRevision 登记一个以 root 为根目录的项目并生成版本快照。
	createRevision := func(t *testing.T, root string) *store.Revision {
		t.Helper()
		db := openTestDB(t)
		ctx := t.Context()
		project := &store.Project{RootPath: root, Name: "git"}
		if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		revision, err := CreateRevision(ctx, db, project)
		if err != nil {
			t.Fatalf("CreateRevision: %v", err)
		}
		if files := readManifest(t, db, revision); len(files) != 1 || files[0].Path != "hello.txt" {
			t.Fatalf("manifest = %+v, want only hello.txt", files)
		}
		return revision
	}

	t.Run("records the branch and commit of a real repository", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, "hello.txt", "hello\n")
		want := initGitRepo(t, root)
		revision := createRevision(t, root)
		if revision.GitBranch == nil || *revision.GitBranch != "main" || revision.CommitOID == nil || *revision.CommitOID != want {
			t.Fatalf("git state = (%v, %v), want (main, %s)", revision.GitBranch, revision.CommitOID, want)
		}
	})

	for name, arrange := range map[string]func(t *testing.T, root string){
		"pointer without a target": func(t *testing.T, root string) {
			writeFileAt(t, root, ".git", "not a gitdir pointer\n")
		},
		"HEAD that is not a commit": func(t *testing.T, root string) {
			writeFileAt(t, root, ".git/HEAD", "garbage\n")
		},
	} {
		t.Run("keeps scanning when .git cannot be read: "+name, func(t *testing.T) {
			root := t.TempDir()
			writeFileAt(t, root, "hello.txt", "hello\n")
			arrange(t, root)
			if revision := createRevision(t, root); revision.GitBranch != nil || revision.CommitOID != nil {
				t.Errorf("unreadable .git still produced git state: %v %v", revision.GitBranch, revision.CommitOID)
			}
		})
	}
}

func readManifest(t *testing.T, db *store.DB, revision *store.Revision) []FileManifest {
	t.Helper()
	raw, _, err := db.ReadArtifact(t.Context(), revision.ManifestArtID)
	if err != nil {
		t.Fatalf("ReadArtifact(%s): %v", revision.ManifestArtID, err)
	}
	var manifest []FileManifest
	if err := jsonv2.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	return manifest
}

// digest 是测试里独立算出的 sha256:<hex>，用来对照清单里的摘要。
func digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}
