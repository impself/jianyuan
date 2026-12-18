// Package workspace 是工作区的只读访问边界：判定目录类型、把模型或用户给出的路径收敛成根目录内的
// 真实路径，并生成文件清单版本快照。
//
// 本包绝不修改用户目录：不建 .git，也不写任何文件。任何读取都必须先过 ResolveSafePath。
package workspace

import (
	"bytes"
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
	"path"
	"path/filepath"
	"slices"
	"strings"

	"yuanjian/internal/store"
)

var (
	// ErrPathDenied：请求的路径越出了允许范围，或落在禁读名单里。
	ErrPathDenied = errors.New("workspace: path denied")
	// ErrRootChanged 表示当前目录与已登记的实际根路径不一致。
	ErrRootChanged = fmt.Errorf("%w: registered root has changed; select the workspace again", ErrPathDenied)
	// ErrRevisionMismatch 表示文件不在当前版本清单内，或内容已变更。
	ErrRevisionMismatch = fmt.Errorf("%w: file does not match the selected revision; refresh the revision", ErrPathDenied)
	// ErrNotRegularFile：路径指向目录或设备，没有可读的文本内容。
	ErrNotRegularFile = fmt.Errorf("%w: not a regular file", ErrPathDenied)
	// ErrBinaryFile：文件内容不是文本，不能读给模型。
	ErrBinaryFile = errors.New("workspace: binary file")
	// ErrTooLarge：文件超过单次可读取的上限。
	ErrTooLarge = errors.New("workspace: file too large")
)

const (
	// maxReadBytes 是 ReadAllowedSlice 返回内容的上限；超过部分在行边界上截断。
	maxReadBytes = 256 << 10
	// maxFileBytes 是 ReadAllowedSlice 愿意读进内存的最大文件。
	maxFileBytes = 32 << 20
	// vcsDir 是版本库元数据目录。它永远禁读（里面可能有带凭据的远程地址），也永远不进文件清单。
	vcsDir = ".git"
	// manifestKind 是文件清单 Artifact 的 kind（规格 04 的 artifacts.kind 取值）。
	manifestKind = "manifest"
	// digestPrefix 是规格 04 约定的文件摘要格式。
	digestPrefix = "sha256:"
)

// defaultDeniedPaths 与 projects.denied_paths 的表默认值一致。
var defaultDeniedPaths = []string{".env", vcsDir, "secrets"}

// Scope 是一个工作区的访问范围：根目录，加上允许与禁读的相对路径。零值不可用，请用 NewScope 构造。
type Scope struct {
	root string // 调用方给出的根目录：绝对、已 Clean
	real string // 解析掉符号链接与目录联接之后的根目录
	// allowed 与 denied 是按 "/" 切好的相对路径段。allowed 为空表示整个根目录。
	allowed [][]string
	denied  [][]string
	files   map[string]string // 非 nil 时，读取内容须与锁定版本的清单匹配。
}

// NewScope 构造访问范围。allowed 为空等价于 ["."]；denied 为 nil 时取表默认值。
// 无论 denied 怎么配，.git 始终禁读。
func NewScope(root string, allowed, denied []string) (Scope, error) {
	if !filepath.IsAbs(root) {
		return Scope{}, fmt.Errorf("workspace: root must be an absolute path, got %q", root)
	}
	root = filepath.Clean(root)
	info, err := os.Stat(root)
	if err != nil {
		return Scope{}, fmt.Errorf("workspace: open root: %w", err)
	}
	if !info.IsDir() {
		return Scope{}, fmt.Errorf("workspace: root %s is not a directory", root)
	}
	real, err := canonicalPath(root)
	if err != nil {
		return Scope{}, fmt.Errorf("workspace: resolve root: %w", err)
	}
	allowRules, err := parseRules("allowed_paths", allowed)
	if err != nil {
		return Scope{}, err
	}
	if denied == nil {
		denied = defaultDeniedPaths
	}
	// 先克隆再追加 .git：不改调用方的切片，也不怕它和表默认值共用底层数组。
	denyRules, err := parseRules("denied_paths", append(slices.Clone(denied), vcsDir))
	if err != nil {
		return Scope{}, err
	}
	return Scope{root: root, real: real, allowed: allowRules, denied: denyRules}, nil
}

// ScopeOf 从项目行构造访问范围。
func ScopeOf(project *store.Project) (Scope, error) {
	if project == nil {
		return Scope{}, errors.New("workspace: project is nil")
	}
	s, err := NewScope(project.RootPath, project.AllowedPaths, project.DeniedPaths)
	if err != nil {
		return Scope{}, err
	}
	// OpenProject 登记的是规范化后的实际路径，后续访问沿用这个授权边界。
	if s.real != s.root {
		return Scope{}, ErrRootChanged
	}
	return s, nil
}

func (s Scope) RootPath() string { return s.real }

func (s Scope) WithRevisionFiles(files map[string]string) Scope {
	s.files = files
	return s
}

// parseRules 把相对路径条目切成路径段并校验：必须留在根目录内，也不能用改写路径含义的写法。
func parseRules(column string, entries []string) ([][]string, error) {
	var rules [][]string
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, fmt.Errorf("workspace: %s entry must not be empty", column)
		}
		clean := path.Clean(filepath.ToSlash(entry))
		if clean == "." {
			rules = append(rules, nil)
			continue
		}
		if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || filepath.IsAbs(entry) {
			return nil, fmt.Errorf("workspace: %s entry %q must stay inside the root", column, entry)
		}
		rule := strings.Split(clean, "/")
		for _, part := range rule {
			if err := checkComponent(part); err != nil {
				return nil, fmt.Errorf("workspace: %s entry %q: %w", column, entry, err)
			}
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// DetectGit 报告 root 是不是一个 Git 工作区。它只看不碰：普通目录不会被建出 .git。
func DetectGit(root string) (bool, error) {
	info, err := os.Stat(filepath.Join(root, vcsDir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("workspace: detect git: %w", err)
	}
	// 独立的 worktree 里 .git 是一个文件而不是目录。
	return info.IsDir() || info.Mode().IsRegular(), nil
}

// ResolveSafePath 把 requested 收敛为根目录内的真实绝对路径。requested 可以是相对根目录的路径，
// 也可以是绝对路径。下面几类一律返回 ErrPathDenied：
//   - 字面上就越出根目录：../、指向别处的绝对路径；
//   - 符号链接或目录联接指向根目录之外，或者指向根目录内的禁读文件；
//   - 落在 denied_paths 里，或不在 allowed_paths 里；
//   - Windows 上会让按名字匹配失效的写法：8.3 短文件名、结尾的点或空格、NTFS 数据流。
//
// 返回的是解析过链接之后的路径，调用方应当沿它读取，而不是沿 requested。
func ResolveSafePath(s Scope, requested string) (string, error) {
	return resolvePath(s, requested, false)
}

func resolvePath(s Scope, requested string, listing bool) (string, error) {
	if strings.TrimSpace(requested) == "" {
		return "", fmt.Errorf("%w: empty path", ErrPathDenied)
	}
	abs := requested
	if !filepath.IsAbs(abs) {
		if !filepath.IsLocal(abs) {
			return "", fmt.Errorf("%w: invalid relative path", ErrPathDenied)
		}
		abs = filepath.Join(s.root, filepath.FromSlash(abs))
	}
	abs = filepath.Clean(abs)

	// 第一道按字面检查：此刻就拦住 ../、指向别处的绝对路径和各种改写路径含义的写法。
	lexical, err := relativePath(s.root, abs)
	if err != nil {
		return "", err
	}
	if err := s.check(lexical, listing); err != nil {
		return "", err
	}
	// 第二道在解析链接之后再来一次：链接既能指到根目录之外，也能指到根目录内的禁读文件。
	resolved, err := resolveExisting(abs)
	if err != nil {
		return "", fmt.Errorf("workspace: resolve %q: %w", requested, err)
	}
	real, err := relativePath(s.real, resolved)
	if err != nil {
		return "", err
	}
	if err := s.check(real, listing); err != nil {
		return "", err
	}
	return resolved, nil
}

// Entry 是目录列表里的一项。
type Entry struct {
	Name    string `json:"name"`
	IsDir   bool   `json:"is_dir"`
	Symlink bool   `json:"symlink"`
}

// ListAllowedDir 列出 requested 指向的目录里允许访问的一级条目，禁读的名字不会出现。
// 指向根目录之外的链接条目仍然列出（Symlink=true），只是之后对它调用 ResolveSafePath 会被拒绝。
func ListAllowedDir(s Scope, requested string) ([]Entry, error) {
	root, err := s.openRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := resolvePath(s, requested, true)
	if err != nil {
		return nil, err
	}
	prefix, err := relativePath(s.real, dir)
	if err != nil {
		return nil, err
	}
	entries, err := fs.ReadDir(root.FS(), prefix)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		child := path.Join(prefix, name)
		if s.check(child, entry.IsDir()) != nil {
			continue
		}
		out = append(out, Entry{Name: name, IsDir: entry.IsDir(), Symlink: entry.Type()&fs.ModeSymlink != 0})
	}
	return out, nil
}

// ReadAllowedSlice 读取 requested 指向的文本文件，返回第 [startLine, endLine] 行（从 1 数、含端点；
// 传 0 表示该端不设限，行号超出文件末尾时自动截到末尾）。内容超过 maxReadBytes 时在行边界上截断，
// 并返回 truncated=true。目录、二进制文件和超过 maxFileBytes 的文件都会被拒绝。
func ReadAllowedSlice(s Scope, requested string, startLine, endLine int) (content string, truncated bool, err error) {
	if startLine < 0 || endLine < 0 || (endLine > 0 && endLine < startLine) {
		return "", false, fmt.Errorf("workspace: invalid line range [%d, %d]", startLine, endLine)
	}
	root, err := s.openRoot()
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	resolved, err := ResolveSafePath(s, requested)
	if err != nil {
		return "", false, err
	}
	rel, err := relativePath(s.real, resolved)
	if err != nil {
		return "", false, err
	}
	file, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", false, err
	}
	// 先说明“这不是文件”，再谈版本清单：目录本来就不在清单里，报成版本不一致会误导模型去刷新版本。
	if !info.Mode().IsRegular() {
		return "", false, ErrNotRegularFile
	}
	expected, exists := s.files[rel]
	if s.files != nil && !exists {
		return "", false, ErrRevisionMismatch
	}
	if info.Size() > maxFileBytes {
		return "", false, ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(data) > maxFileBytes {
		return "", false, ErrTooLarge
	}
	if exists {
		sum := sha256.Sum256(data)
		if expected != digestPrefix+hex.EncodeToString(sum[:]) {
			return "", false, ErrRevisionMismatch
		}
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", false, fmt.Errorf("%w: %s", ErrBinaryFile, requested)
	}

	var b strings.Builder
	lineNo := 0
	for line := range strings.Lines(string(data)) {
		lineNo++
		if endLine > 0 && lineNo > endLine {
			break
		}
		if lineNo < startLine {
			continue
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if b.Len()+len(line)+1 > maxReadBytes {
			return b.String(), true, nil
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String(), false, nil
}

// FileManifest 是文件清单里的一项。
type FileManifest struct {
	Path   string `json:"path"`   // 相对根目录，正斜杠
	SHA256 string `json:"sha256"` // sha256:<64 位小写十六进制>
	Bytes  int64  `json:"bytes"`
}

// CreateRevision 扫描 project 的根目录，为所有允许访问的文件计算 SHA-256，把完整清单存成 Artifact，
// 并写入一条 revisions 记录。清单里永远没有 VCS 元数据目录和符号链接。
// 扫描只读：普通目录不会被写入任何东西。没有读取权限的文件被跳过，其余错误会让整次扫描失败。
// Git 分支与提交号直接读 .git 元数据（见 GitState）；S2-03 接入 MinGit 后改由它提供。
func CreateRevision(ctx context.Context, db *store.DB, project *store.Project) (*store.Revision, error) {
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
		log.Printf("workspace: detect git in %s: %v", scope.RootPath(), err)
	} else if isGit {
		branch, commit, err := GitState(scope.RootPath())
		if err != nil {
			log.Printf("workspace: read git state in %s: %v", scope.RootPath(), err)
		}
		if branch != "" {
			revision.GitBranch = &branch
		}
		if commit != "" {
			revision.CommitOID = &commit
		}
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateRevision(ctx, tx, revision) }); err != nil {
		return nil, fmt.Errorf("workspace: record revision: %w", err)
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

// check 报告根目录内的相对路径（slash 分隔）是否允许访问：根目录本身总是可以，其余先看禁读再看范围。
func (s Scope) check(rel string, listing bool) error {
	if rel == "." {
		return nil
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if err := checkComponent(part); err != nil {
			return err
		}
	}
	switch {
	case s.isDenied(parts):
		return fmt.Errorf("%w: %s is on denied_paths", ErrPathDenied, rel)
	case len(s.allowed) == 0 || slices.ContainsFunc(s.allowed, func(rule []string) bool {
		return hasPrefix(parts, rule) || (listing && hasPrefix(rule, parts))
	}):
		return nil
	default:
		return fmt.Errorf("%w: %s is outside allowed_paths", ErrPathDenied, rel)
	}
}

// isDenied 报告相对路径是否命中禁读名单：单段条目在任意一层同名即命中（frontend/.env 与根下的 .env
// 一样敏感），多段条目则要求连续几段逐一对上。
func (s Scope) isDenied(parts []string) bool {
	return slices.ContainsFunc(s.denied, func(rule []string) bool { return containsRun(parts, rule) })
}

// checkComponent 拒绝 Windows 上会让按名字匹配失效的写法。
func checkComponent(part string) error {
	switch {
	case part == "":
		return fmt.Errorf("%w: empty path component", ErrPathDenied)
	case strings.HasSuffix(part, ".") || strings.HasSuffix(part, " "):
		// Win32 会在打开文件前悄悄去掉结尾的点或空格：".env." 读到的就是 .env。
		return fmt.Errorf("%w: %q ends with a dot or a space", ErrPathDenied, part)
	case strings.Contains(part, ":"):
		return fmt.Errorf("%w: %q contains a colon (NTFS alternate data stream)", ErrPathDenied, part)
	case isShortName(part):
		// 8.3 短文件名是同一个文件的另一个名字，能让 ".env" 以 "ENV~1" 的面目绕过名单。
		return fmt.Errorf("%w: %q looks like an 8.3 short name", ErrPathDenied, part)
	}
	return nil
}

// isShortName 报告一段路径是不是 8.3 短文件名的样子（"LONGFI~1.TXT"、"ENV~1"）。
func isShortName(part string) bool {
	name := strings.TrimSuffix(part, filepath.Ext(part))
	return len(name) >= 2 && name[len(name)-2] == '~' && name[len(name)-1] >= '0' && name[len(name)-1] <= '9'
}

// hasPrefix 报告 parts 是否以 rule 开头（不区分大小写，Windows 路径如此）。
func hasPrefix(parts, rule []string) bool {
	return len(rule) <= len(parts) && slices.EqualFunc(parts[:len(rule)], rule, strings.EqualFold)
}

// containsRun 报告 parts 里是否有一段连续的区段与 rule 逐段相同（不区分大小写）。
func containsRun(parts, rule []string) bool {
	for i := 0; i+len(rule) <= len(parts); i++ {
		if slices.EqualFunc(parts[i:i+len(rule)], rule, strings.EqualFold) {
			return true
		}
	}
	return false
}

// relativePath 返回 p 相对于 base 的路径（slash 分隔）。p 不在 base 之下时返回 ErrPathDenied。
func relativePath(base, p string) (string, error) {
	rel, err := filepath.Rel(base, p)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s is outside %s", ErrPathDenied, p, base)
	}
	return filepath.ToSlash(rel), nil
}

// resolveExisting 解析 abs 上的符号链接与目录联接。abs 或它的上级不存在时也能工作：先解析最深一级
// 存在的祖先，再把不存在的尾巴接回去。于是“经由指向外部的链接去读一个还不存在的文件”同样会被拦下。
func resolveExisting(abs string) (string, error) {
	cur, tail := abs, ""
	for {
		resolved, err := canonicalPath(cur)
		if err == nil {
			return filepath.Join(resolved, tail), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
	}
}

// trimExtended 去掉 EvalSymlinks 可能返回的 \?\ 长路径前缀，让之后的比较按普通路径进行。
func trimExtended(p string) string {
	if rest, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	return strings.TrimPrefix(p, `\\?\`)
}
