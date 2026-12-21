// Package workspace 是工作区的只读访问边界：判定目录类型、把模型或用户给出的路径收敛成根目录内的
// 真实路径，并生成文件清单版本快照。
//
// 本包绝不修改用户目录：不建 .git，也不写任何文件。任何读取都必须先过 ResolveSafePath。
package workspace

import (
	"errors"
	"fmt"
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

// vcsDir 是版本库元数据目录。它永远禁读（里面可能有带凭据的远程地址），也永远不进文件清单。
const vcsDir = ".git"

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

// Allows 检查根目录内的相对路径（正斜杠分隔）是否符合允许与禁读规则。
func (s Scope) Allows(rel string, isDir bool) error {
	return s.check(rel, isDir)
}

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
