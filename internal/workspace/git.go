package workspace

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// maxGitMetaBytes 是单个 Git 元数据文件允许读进内存的上限。.git 属于不可信的项目内容，
// 不能让一个大文件把内存吃光；大仓库的 packed-refs 也只有几百 KB。
const maxGitMetaBytes = 1 << 20

// GitState 只读解析 root 这个 Git 工作区当前的分支名与提交号。
//
// 它只读 .git 下的 HEAD 与引用文件：不执行 git 命令，也不读配置（远程地址里可能带凭据）。
// 分支还没有任何提交时，分支名照常返回，提交号为空。游离 HEAD（停在某个提交上）没有分支名，
// 只返回提交号。
//
// 读到的内容一律按不可信输入对待：单个文件不得超过 maxGitMetaBytes，提交号必须是完整的对象号，
// 引用名不得带控制字符。不满足的按出错处理，返回的分支名与提交号因此不会夹带 .git 里的任意文本。
func GitState(root string) (branch, commit string, err error) {
	workspace, err := (Scope{real: root}).openRoot()
	if err != nil {
		return "", "", err
	}
	defer workspace.Close()
	dir, err := gitDir(workspace)
	if err != nil {
		return "", "", err
	}
	raw, err := readGitFile(workspace, filepath.Join(dir, "HEAD"))
	if err != nil {
		return "", "", fmt.Errorf("workspace: read git HEAD: %w", err)
	}
	value := strings.TrimSpace(string(raw))
	ref, isSymbolic := strings.CutPrefix(value, "ref: ")
	if !isSymbolic {
		if !isCommitOID(value) {
			return "", "", errors.New("workspace: git HEAD does not name a commit")
		}
		return "", value, nil
	}
	ref = strings.TrimSpace(ref)
	// HEAD 是仓库自己写的文件；只接受 refs/ 下的正常引用，免得它把读取引到 .git 之外，
	// 或把控制字符带进日志和界面。
	if !strings.HasPrefix(ref, "refs/") || strings.Contains(ref, "..") || strings.IndexFunc(ref, unicode.IsControl) >= 0 {
		return "", "", errors.New("workspace: git HEAD does not name a supported reference")
	}
	commit, err = resolveRef(workspace, dir, ref)
	if err != nil {
		return "", "", err
	}
	if commit != "" && !isCommitOID(commit) {
		return "", "", fmt.Errorf("workspace: git reference %s does not name a commit", ref)
	}
	return strings.TrimPrefix(ref, "refs/heads/"), commit, nil
}

// gitDir 返回 root 的 Git 元数据目录。普通仓库里它就是 .git；链接工作树里 .git 是一个文件，
// 内容是 "gitdir: <路径>"。
func gitDir(root *os.Root) (string, error) {
	info, err := root.Lstat(vcsDir)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return vcsDir, nil
	}
	raw, err := readGitFile(root, vcsDir)
	if err != nil {
		return "", err
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir: ")
	if !ok {
		return "", errors.New("workspace: .git does not name a Git metadata directory")
	}
	return gitLocation(root, ".", strings.TrimSpace(target))
}

// resolveRef 返回引用指向的提交号；引用既没有松散文件也不在 packed-refs 里时返回空字符串
// （刚 init 还没提交的分支就是这样）。
func resolveRef(root *os.Root, gitDir, ref string) (string, error) {
	dirs := []string{gitDir}
	// 链接工作树把自己的引用放在 gitdir 下，其余引用在 commondir 指向的主仓库里。
	if common, err := readGitFile(root, filepath.Join(gitDir, "commondir")); err == nil {
		target, err := gitLocation(root, gitDir, strings.TrimSpace(string(common)))
		if err != nil {
			return "", err
		}
		dirs = append(dirs, target)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	for _, dir := range dirs {
		if raw, err := readGitFile(root, filepath.Join(dir, filepath.FromSlash(ref))); err == nil {
			return strings.TrimSpace(string(raw)), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if oid, err := packedRef(root, dir, ref); oid != "" || err != nil {
			return oid, err
		}
	}
	return "", nil
}

// packedRef 在 dir/packed-refs 里查一条引用。
func packedRef(root *os.Root, dir, ref string) (string, error) {
	raw, err := readGitFile(root, filepath.Join(dir, "packed-refs"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(raw)) {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == ref {
			return fields[0], nil
		}
	}
	return "", nil
}

func gitLocation(root *os.Root, base, target string) (string, error) {
	if filepath.IsAbs(target) {
		rel, err := filepath.Rel(root.Name(), target)
		if err != nil {
			return "", ErrPathDenied
		}
		target = rel
	} else {
		if filepath.VolumeName(target) != "" || strings.HasPrefix(filepath.ToSlash(target), "/") {
			return "", ErrPathDenied
		}
		target = filepath.Join(base, target)
	}
	if target == "." || !filepath.IsLocal(target) {
		return "", ErrPathDenied
	}
	return target, nil
}

// readGitFile 读一个不超过 maxGitMetaBytes 的 Git 元数据文件；超过上限按出错处理。
// 边读边限量，而不是先看大小再读：两步之间的内容是不可信的。
func readGitFile(root *os.Root, name string) ([]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := checkGitFile(root, file, name); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxGitMetaBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxGitMetaBytes {
		return nil, fmt.Errorf("workspace: %s is larger than %d bytes", filepath.Base(name), maxGitMetaBytes)
	}
	return raw, nil
}

// isCommitOID 报告 s 是不是一个完整的提交号：SHA-1 仓库是 40 位，SHA-256 仓库是 64 位十六进制。
func isCommitOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
