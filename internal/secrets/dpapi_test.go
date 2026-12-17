//go:build windows

package secrets

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testOpenAIKey    = "sk-test-PLAINTEXT-SECRET-9f8e7d6c5b4a"
	testAnthropicKey = "sk-ant-PLAINTEXT-SECRET-2a3b4c5d6e7f"
)

func openTestVault(t *testing.T) (*Vault, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "张三 My Data", "元鉴")
	v, err := OpenVault(dir)
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	return v, dir
}

func readVaultBytes(t *testing.T, dir string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, vaultFileName))
	if err != nil {
		t.Fatalf("read secrets.bin: %v", err)
	}
	return raw
}

func TestVault_RoundTripAndNoPlaintextOnDisk(t *testing.T) {
	v, dir := openTestVault(t)
	if err := v.Set("openai", testOpenAIKey); err != nil {
		t.Fatalf("Set openai: %v", err)
	}
	raw := readVaultBytes(t, dir)
	if bytes.Contains(raw, []byte(testOpenAIKey)) ||
		bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString([]byte(testOpenAIKey)))) {
		t.Fatalf("secrets.bin 含明文或 base64 原始 Key")
	}

	// 跨实例解密、多供应商独立与密钥轮换
	v2, err := OpenVault(dir)
	if err != nil {
		t.Fatalf("OpenVault(second): %v", err)
	}
	if got, err := v2.Get("openai"); err != nil || got != testOpenAIKey {
		t.Fatalf("跨实例解密失败: got=%q err=%v", got, err)
	}
	if err := v2.Set("anthropic", testAnthropicKey); err != nil {
		t.Fatal(err)
	}
	const rotated = "sk-test-ROTATED-SECRET-00112233"
	if err := v2.Set("openai", rotated); err != nil {
		t.Fatal(err)
	}
	if got, err := v.Get("openai"); err != nil || got != rotated {
		t.Fatalf("轮换未生效: got=%q err=%v", got, err)
	}
	if got, err := v.Get("anthropic"); err != nil || got != testAnthropicKey {
		t.Fatalf("anthropic 被误覆盖: got=%q err=%v", got, err)
	}
	raw = readVaultBytes(t, dir)
	for _, s := range []string{testOpenAIKey, testAnthropicKey, rotated} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("磁盘仍出现明文 %q", s)
		}
	}
}

func TestVault_ValidationDeleteAndCorruptFailClosed(t *testing.T) {
	v, dir := openTestVault(t)

	// 空值、空白与不存在条目
	for _, tc := range [][2]string{{"", "sk-x"}, {"   ", "sk-x"}, {"openai", ""}, {"openai", "   "}} {
		if err := v.Set(tc[0], tc[1]); !errors.Is(err, ErrInvalidSecret) {
			t.Errorf("Set(%q,%q) = %v, want ErrInvalidSecret", tc[0], tc[1], err)
		}
	}
	if _, err := v.Get("missing"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("Get(missing) = %v", err)
	}
	if err := v.Delete("missing"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("Delete(missing) = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, vaultFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("空库不应写盘")
	}

	// 删除与重复删除
	if err := v.Set("openai", testOpenAIKey); err != nil {
		t.Fatal(err)
	}
	if err := v.Delete("openai"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Get("openai"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("删除后 Get = %v", err)
	}
	if err := v.Delete("openai"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("重复 Delete = %v", err)
	}
	if bytes.Contains(readVaultBytes(t, dir), []byte("openai")) {
		t.Errorf("删除后仍残留 provider 记录")
	}

	// 非法 dataDir
	for _, bad := range []string{"", "   "} {
		if _, err := OpenVault(bad); err == nil {
			t.Errorf("OpenVault(%q) 应当报错", bad)
		}
	}
	fileAsDir := filepath.Join(t.TempDir(), "not-a-dir")
	_ = os.WriteFile(fileAsDir, []byte("x"), 0o644)
	if _, err := OpenVault(fileAsDir); err == nil {
		t.Error("OpenVault(普通文件) 应当报错")
	}

	// 密文篡改与损坏 JSON 均须 fail-closed 且不静默覆盖原文件
	if err := v.Set("openai", testOpenAIKey); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, vaultFileName)
	tampered := strings.Replace(string(readVaultBytes(t, dir)), `"openai": "`, `"openai": "A`, 1)
	_ = os.WriteFile(path, []byte(tampered), 0o600)
	if _, err := v.Get("openai"); err == nil {
		t.Fatal("篡改密文后仍解出了内容")
	}
	_ = os.WriteFile(path, []byte("{not-json"), 0o600)
	if _, err := v.Get("openai"); err == nil {
		t.Error("损坏文件 Get 应当报错")
	}
	if err := v.Set("openai", "sk-new"); err == nil {
		t.Error("损坏文件 Set 应当报错")
	}
	if string(readVaultBytes(t, dir)) != "{not-json" {
		t.Error("损坏文件被静默覆盖")
	}
}
