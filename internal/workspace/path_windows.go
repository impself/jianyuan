package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var getFinalPathName = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFinalPathNameByHandleW")

func canonicalPath(name string) (string, error) {
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	// Go 的 EvalSymlinks 可保留目录联接名称；以系统句柄查询实际目标，无需读取文件内容。
	resolved = trimExtended(resolved)
	if network, ok := strings.CutPrefix(resolved, `\\`); ok {
		resolved = `\\?\UNC\` + network
	} else {
		resolved = `\\?\` + resolved
	}
	p, err := syscall.UTF16PtrFromString(resolved)
	if err != nil {
		return "", err
	}
	handle, err := syscall.CreateFile(p, 0, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer syscall.CloseHandle(handle)
	return pathByHandle(handle)
}

// openRoot 核对实际打开的目录句柄，防止根路径在构造 Scope 后改变指向。
func (s Scope) openRoot() (*os.Root, error) {
	root, err := os.OpenRoot(s.real)
	if err != nil {
		return nil, err
	}
	dir, err := root.Open(".")
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	actual, err := pathByHandle(syscall.Handle(dir.Fd()))
	if err := errors.Join(err, dir.Close()); err != nil {
		return nil, errors.Join(err, root.Close())
	}
	if actual != s.real {
		return nil, errors.Join(ErrRootChanged, root.Close())
	}
	return root, nil
}

func checkGitFile(root *os.Root, file *os.File, name string) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return ErrNotRegularFile
	}
	actual, err := pathByHandle(syscall.Handle(file.Fd()))
	if err != nil {
		return err
	}
	if !strings.EqualFold(actual, filepath.Join(root.Name(), name)) {
		return ErrPathDenied
	}
	return nil
}

func pathByHandle(handle syscall.Handle) (string, error) {
	buf := make([]uint16, syscall.MAX_PATH)
	for {
		n, _, callErr := getFinalPathName.Call(uintptr(handle), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
		if n == 0 {
			return "", fmt.Errorf("workspace: get final path: %w", callErr)
		}
		if n < uintptr(len(buf)) {
			return trimExtended(syscall.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n)
	}
}
