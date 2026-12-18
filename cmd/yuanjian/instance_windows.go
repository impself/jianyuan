package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var errAlreadyRunning = errors.New("yuanjian: another instance holds this data directory")

var procCreateMutexW = syscall.NewLazyDLL("kernel32.dll").NewProc("CreateMutexW")

// lockInstance 用按数据目录命名的内核互斥量，保证同一个数据目录同时只有一个源鉴进程：会话文件、密钥库
// 和草稿都只有一个写入者，双开会互相覆盖（两个窗口各存一把密钥，后保存的会把先保存的悄悄丢掉）。
// 互斥量由内核持有，进程崩溃或断电后自动释放，不会留下残锁。不同的数据目录互不影响。
func lockInstance(dataDir string) (release func(), err error) {
	// 目录名不分大小写，尾部分隔符也不影响身份：规范化后再取摘要，同一个目录总是同一个名字。
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(dataDir))))
	name, err := syscall.UTF16PtrFromString(`Local\Yuanjian.` + hex.EncodeToString(sum[:]))
	if err != nil {
		return nil, err
	}
	handle, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if handle == 0 {
		return nil, fmt.Errorf("yuanjian: CreateMutex: %w", callErr)
	}
	if errors.Is(callErr, syscall.ERROR_ALREADY_EXISTS) {
		_ = syscall.CloseHandle(syscall.Handle(handle))
		return nil, errAlreadyRunning
	}
	return func() { _ = syscall.CloseHandle(syscall.Handle(handle)) }, nil
}
