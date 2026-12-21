// 生成文件清单并落成版本快照：遍历根目录计算 SHA-256，清单存成 Artifact，再写一条 revisions 记录。

package workspace

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"yuanjian/internal/store"
)

const (
	// manifestKind 是文件清单 Artifact 的 kind（规格 04 的 artifacts.kind 取值）。
	manifestKind = "manifest"
	// digestPrefix 是规格 04 约定的文件摘要格式。
	digestPrefix = "sha256:"
)

// DetectGit 报告 root 是不是一个 Git 工作区。它只看不碰：普通目录不会被建出 .git。
func DetectGit(root string) (bool, error) {
	workspace, err := (Scope{real: root}).openRoot()
	if err != nil {
		return false, err
	}
	defer workspace.Close()
	info, err := workspace.Lstat(vcsDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("workspace: detect git: %w", err)
	}
	// 独立的 worktree 里 .git 是一个文件而不是目录。
	return info.IsDir() || info.Mode().IsRegular(), nil
}

// FileManifest 是文件清单里的一项。
type FileManifest struct {
	Path   string `json:"path"`   // 相对根目录，正斜杠
	SHA256 string `json:"sha256"` // sha256:<64 位小写十六进制>
	Bytes  int64  `json:"bytes"`
}

// ReadManifest 读取并校验版本清单原件。
func ReadManifest(ctx context.Context, db *store.DB, revision *store.Revision) ([]FileManifest, error) {
	raw, _, err := db.ReadArtifact(ctx, revision.ManifestArtID)
	if err != nil {
		return nil, err
	}
	var manifest []FileManifest
	if err := jsonv2.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("workspace: decode revision manifest: %w", err)
	}
	return manifest, nil
}

// CreateRevision 扫描 project 的根目录，为所有允许访问的文件计算 SHA-256，把完整清单存成 Artifact，
// 并写入一条 revisions 记录。清单里永远没有 VCS 元数据目录和符号链接。
// 扫描只读：普通目录不会被写入任何东西。没有读取权限的文件被跳过，其余错误会让整次扫描失败。
// Git 分支与提交号直接读 .git 元数据（见 GitState）；S2-03 接入 MinGit 后改由它提供。
func CreateRevision(ctx context.Context, db *store.DB, project *store.Project) (*store.Revision, error) {
	revision, err := PrepareRevision(ctx, db, project)
	if err != nil {
		return nil, err
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateRevision(ctx, tx, revision) }); err != nil {
		return nil, fmt.Errorf("workspace: record revision: %w", err)
	}
	return revision, nil
}

// PrepareRevision 生成清单原件，调用方可在业务事务中登记版本。
func PrepareRevision(ctx context.Context, db *store.DB, project *store.Project) (*store.Revision, error) {
	if db == nil {
		return nil, errors.New("workspace: db is required")
	}
	scope, err := ScopeOf(project)
	if err != nil {
		return nil, err
	}
	manifest, err := scan(ctx, scope)
	if err != nil {
		return nil, err
	}
	raw, err := jsonv2.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("workspace: encode manifest: %w", err)
	}
	// 先落原件再写索引行，顺序与 store.PutArtifact 自身一致：孤儿原件可以复用，悬空索引不行。
	artifact, err := db.PutArtifact(ctx, project.ProjectID, manifestKind, raw, false)
	if err != nil {
		return nil, err
	}
	revision := &store.Revision{
		ProjectID:     project.ProjectID,
		ManifestHash:  manifestHash(manifest),
		ManifestArtID: artifact.ArtifactID,
	}
	// 分支与提交号只是展示用的附加信息：.git 读不了就留空并记一条本地日志，不让整次扫描失败。
	isGit, err := DetectGit(scope.RootPath())
	if err != nil {
		if errors.Is(err, ErrRootChanged) {
			return nil, err
		}
		log.Printf("workspace: detect git in %s: %v", scope.RootPath(), err)
	} else if isGit {
		branch, commit, err := GitState(scope.RootPath())
		if err != nil {
			if errors.Is(err, ErrRootChanged) {
				return nil, err
			}
			log.Printf("workspace: read git state in %s: %v", scope.RootPath(), err)
		}
		if branch != "" {
			revision.GitBranch = &branch
		}
		if commit != "" {
			revision.CommitOID = &commit
		}
	}
	return revision, nil
}

// scan 遍历根目录并计算清单。从解析过链接的真实根目录开始走：根目录本身若是个目录联接，
// filepath.WalkDir 是不会跟随它的。
func scan(ctx context.Context, s Scope) ([]FileManifest, error) {
	root, err := s.openRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	manifest := []FileManifest{}
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return skipIfUnreadable(err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if s.check(rel, true) != nil {
				return fs.SkipDir // 禁读目录整个剪枝，一步都不进去
			}
			return nil
		}
		// 不跟随链接：它的目标可能在根目录之外，也可能根本不存在。
		if !d.Type().IsRegular() || s.check(rel, false) != nil {
			return nil
		}
		sum, size, err := hashFile(root, rel)
		if err != nil {
			return skipIfUnreadable(err)
		}
		manifest = append(manifest, FileManifest{Path: rel, SHA256: sum, Bytes: size})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("workspace: scan %s: %w", s.root, err)
	}
	// WalkDir 的顺序取决于文件系统；清单摘要必须与平台无关。
	slices.SortFunc(manifest, func(a, b FileManifest) int { return strings.Compare(a.Path, b.Path) })
	return manifest, nil
}

// skipIfUnreadable 把“没有读取权限”转成跳过，其余错误原样返回。
func skipIfUnreadable(err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return nil
	}
	return err
}

// hashFile 流式计算一个文件的 SHA-256 与字节数。
func hashFile(root *os.Root, p string) (sum string, size int64, err error) {
	f, err := root.Open(filepath.FromSlash(p))
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err = io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return digestPrefix + hex.EncodeToString(h.Sum(nil)), size, nil
}

// manifestHash 是规格 04 的 manifest_hash：清单按路径排序后，逐行 "path<TAB>sha256<TAB>bytes\n"
// 的 SHA-256。不对 JSON 字节求摘要：那样摘要会随编码细节变化，而与清单内容无关。
func manifestHash(manifest []FileManifest) string {
	h := sha256.New()
	for _, f := range manifest {
		fmt.Fprintf(h, "%s\t%s\t%d\n", f.Path, f.SHA256, f.Bytes)
	}
	return digestPrefix + hex.EncodeToString(h.Sum(nil))
}
