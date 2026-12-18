// Package secrets 负责供应商 API Key 的本地加密托管。
//
// 密钥使用 Windows DPAPI（CryptProtectData / CryptUnprotectData）加密后落盘到
// <DATA_DIR>/secrets.bin；明文只存在于内存中，绝不写入数据库、环境变量或日志。
package secrets

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	ErrSecretNotFound = errors.New("secrets: secret not found")
	ErrInvalidSecret  = errors.New("secrets: provider and api key must not be empty")
)

const (
	vaultFileName = "secrets.bin"
	vaultVersion  = 1
	// vaultEntropyText 是附加熵：没有它的直接 DPAPI 解密会失败。它只是提高门槛——同用户权限的程序
	// 可以从可执行文件里读出它，真正的边界仍是 Windows 用户账户。
	vaultEntropyText        = "yuanjian.secrets.v1"
	cryptProtectUIForbidden = 0x1 // 禁止 DPAPI 弹窗导致无桌面会话卡死
)

var (
	modCrypt32             = syscall.NewLazyDLL("crypt32.dll")
	modKernel32            = syscall.NewLazyDLL("kernel32.dll")
	procCryptProtectData   = modCrypt32.NewProc("CryptProtectData")
	procCryptUnprotectData = modCrypt32.NewProc("CryptUnprotectData")
	procLocalFree          = modKernel32.NewProc("LocalFree")
)

// Vault 管理一个数据目录下的加密密钥文件。
// 它假定同一个数据目录只有一个进程在用：这里的互斥只在进程内有效，而每次保存都是整文件改写，
// 两个进程各存一把密钥时会互相覆盖。桌面壳用命名互斥量保证这一点。
type Vault struct {
	mu       sync.Mutex
	filePath string
}

type vaultFile struct {
	Version int               `json:"version"`
	Entries map[string]string `json:"entries"`
}

// OpenVault 打开（必要时创建）dataDir 下的密钥库，不要求 secrets.bin 已存在。
func OpenVault(dataDir string) (*Vault, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("secrets: dataDir must not be empty")
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("secrets: resolve dataDir: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("secrets: create dataDir: %w", err)
	}
	return &Vault{filePath: filepath.Join(abs, vaultFileName)}, nil
}

// Set 加密并保存 provider 对应的 API Key（已存在则覆盖）。
func (v *Vault) Set(provider, apiKey string) error {
	provider = strings.TrimSpace(provider)
	if provider == "" || strings.TrimSpace(apiKey) == "" {
		return ErrInvalidSecret
	}
	plain := []byte(apiKey)
	defer clear(plain)

	encrypted, err := dpapiCall(procCryptProtectData, plain, "CryptProtectData")
	if err != nil {
		return fmt.Errorf("secrets: encrypt %s key: %w", provider, err)
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	f, err := v.loadLocked()
	if err != nil {
		return err
	}
	f.Entries[provider] = base64.StdEncoding.EncodeToString(encrypted)
	return v.saveLocked(f)
}

// Get 解密并返回 provider 对应的 API Key；不存在返回 ErrSecretNotFound。
// 返回的是字符串：Go 的字符串无法可靠擦除，调用方用完就丢，不要长期持有。
func (v *Vault) Get(provider string) (string, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return "", fmt.Errorf("%w: %s", ErrSecretNotFound, provider)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	f, err := v.loadLocked()
	if err != nil {
		return "", err
	}
	encoded, ok := f.Entries[provider]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrSecretNotFound, provider)
	}
	encrypted, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("secrets: decode %s key: %w", provider, err)
	}
	plain, err := dpapiCall(procCryptUnprotectData, encrypted, "CryptUnprotectData")
	if err != nil {
		return "", fmt.Errorf("secrets: decrypt %s key: %w", provider, err)
	}
	defer clear(plain)
	return string(plain), nil
}

// Providers 只返回已保存的供应商名称，不解密密钥。
func (v *Vault) Providers() ([]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f, err := v.loadLocked()
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(f.Entries)), nil
}

// Delete 删除 provider 的密钥；不存在返回 ErrSecretNotFound。
func (v *Vault) Delete(provider string) error {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return fmt.Errorf("%w: %s", ErrSecretNotFound, provider)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	f, err := v.loadLocked()
	if err != nil {
		return err
	}
	if _, ok := f.Entries[provider]; !ok {
		return fmt.Errorf("%w: %s", ErrSecretNotFound, provider)
	}
	delete(f.Entries, provider)
	return v.saveLocked(f)
}

func (v *Vault) loadLocked() (*vaultFile, error) {
	raw, err := os.ReadFile(v.filePath)
	if errors.Is(err, os.ErrNotExist) {
		return &vaultFile{Version: vaultVersion, Entries: map[string]string{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("secrets: read vault file: %w", err)
	}
	var f vaultFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("secrets: parse vault file: %w", err)
	}
	if f.Version != vaultVersion {
		return nil, fmt.Errorf("secrets: unsupported vault version %d", f.Version)
	}
	if f.Entries == nil {
		f.Entries = map[string]string{}
	}
	return &f, nil
}

// saveLocked 先写同目录临时文件、Sync 后再改名，避免半截损坏文件。
func (v *Vault) saveLocked(f *vaultFile) error {
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("secrets: encode vault file: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(v.filePath), ".secrets-*.tmp")
	if err != nil {
		return fmt.Errorf("secrets: create temp vault file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secrets: write vault file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secrets: flush vault file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("secrets: close vault file: %w", err)
	}
	if err := os.Rename(tmpName, v.filePath); err != nil {
		return fmt.Errorf("secrets: replace vault file: %w", err)
	}
	return nil
}

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func dpapiCall(proc *syscall.LazyProc, input []byte, name string) ([]byte, error) {
	if len(input) == 0 {
		return nil, fmt.Errorf("%s: empty input", name)
	}
	entropyBytes := []byte(vaultEntropyText)
	in := dataBlob{cbData: uint32(len(input)), pbData: &input[0]}
	entropy := dataBlob{cbData: uint32(len(entropyBytes)), pbData: &entropyBytes[0]}
	var out dataBlob

	r1, _, callErr := proc.Call(
		uintptr(unsafe.Pointer(&in)),
		0, // ppszDataDescr / szDataDescr
		uintptr(unsafe.Pointer(&entropy)),
		0, 0, cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	// uintptr 传参给 syscall，显式保活防 GC 回收底层数组。
	runtime.KeepAlive(input)
	runtime.KeepAlive(entropyBytes)

	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return nil, fmt.Errorf("%s: %w", name, callErr)
		}
		return nil, fmt.Errorf("%s failed", name)
	}
	if out.pbData == nil || out.cbData == 0 {
		return nil, fmt.Errorf("%s returned empty output", name)
	}
	// 输出缓冲在归还给系统之前先擦掉，别让明文（解密结果）在已释放的堆内存里多留一会儿。
	buffer := unsafe.Slice(out.pbData, int(out.cbData))
	result := append([]byte(nil), buffer...)
	clear(buffer)
	_, _, _ = procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return result, nil
}
