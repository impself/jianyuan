// 按访问范围实际读取工作区：解析路径、列目录、读文件片段。
// 读取一律经由 os.Root 沿解析过链接的真实路径进行；带上版本清单时，内容还要与清单里的摘要一致。

package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	// maxReadBytes 是 ReadAllowedSlice 返回内容的上限；超过部分在行边界上截断。
	maxReadBytes = 256 << 10
	// maxFileBytes 是 ReadAllowedSlice 愿意读进内存的最大文件。
	maxFileBytes = 32 << 20
)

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
		kind := entry.Type()
		symlink := kind&fs.ModeSymlink != 0
		if !entry.IsDir() && !kind.IsRegular() && !symlink {
			continue
		}
		name := entry.Name()
		child := path.Join(prefix, name)
		if s.check(child, entry.IsDir()) != nil {
			continue
		}
		out = append(out, Entry{Name: name, IsDir: entry.IsDir(), Symlink: symlink})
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
	data, err := ReadAllowedFile(s, requested, maxFileBytes)
	if err != nil {
		return "", false, err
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

// ReadAllowedFile 保留原始字节和换行，并按调用方的上限完整读取一个允许访问的文本文件。
func ReadAllowedFile(s Scope, requested string, limit int64) ([]byte, error) {
	root, err := s.openRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	resolved, err := ResolveSafePath(s, requested)
	if err != nil {
		return nil, err
	}
	rel, err := relativePath(s.real, resolved)
	if err != nil {
		return nil, err
	}
	file, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	// 先说明“这不是文件”，再谈版本清单：目录本来就不在清单里，报成版本不一致会误导模型去刷新版本。
	if !info.Mode().IsRegular() {
		return nil, ErrNotRegularFile
	}
	expected, exists := s.files[rel]
	if s.files != nil && !exists {
		return nil, ErrRevisionMismatch
	}
	if info.Size() > limit {
		return nil, ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	if exists {
		sum := sha256.Sum256(data)
		if expected != digestPrefix+hex.EncodeToString(sum[:]) {
			return nil, ErrRevisionMismatch
		}
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("%w: %s", ErrBinaryFile, requested)
	}
	return data, nil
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
