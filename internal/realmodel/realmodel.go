// Package realmodel 为真实模型验收提供共用的配置读取：仓库根目录 .env 里的非敏感项，加上 DPAPI 密钥库里的
// API Key。它只服务于带 real_llm 标签的验收测试，不参与产品运行。
package realmodel

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"yuanjian/internal/secrets"
)

// KeyEnv 是 API Key 唯一的录入入口：只在当前终端会话里临时设置，由验收测试加密入库。
const KeyEnv = "YUANJIAN_REAL_LLM_API_KEY"

// Config 是真实模型验收的非敏感配置。
type Config struct {
	Provider string
	BaseURL  string
	Model    string
	API      string
}

// DotEnvPath 返回仓库根目录的 .env 路径（本包在 internal/realmodel 下，向上两级）。
func DotEnvPath() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", ".env")
}

// ErrNotConfigured 表示没有配置真实模型验收：.env 里缺变量，或者密钥库里没有这把 Key。验收测试据此跳过。
var ErrNotConfigured = errors.New("realmodel: real-model acceptance is not configured")

// Resolve 读取 .env 的非敏感项并取到密钥，返回可直接使用的配置与明文 Key（只在内存里）。
// 没配置时返回 ErrNotConfigured，detail 说明缺什么、该怎么补；detail 里绝不会有密钥。
func Resolve() (cfg Config, key, detail string, err error) {
	dotEnv := DotEnvPath()
	var missing []string
	if cfg, missing, err = Load(dotEnv); err != nil {
		return Config{}, "", "", err
	}
	if len(missing) > 0 {
		return Config{}, "", fmt.Sprintf("set %s in %s (template: .env.example)", strings.Join(missing, ", "), dotEnv), ErrNotConfigured
	}
	vaultDir, err := VaultDir()
	if err != nil {
		return Config{}, "", "", err
	}
	if key, _, err = Key(vaultDir, cfg.Provider); err != nil {
		return Config{}, "", "", err
	}
	if key == "" {
		return Config{}, "", fmt.Sprintf("no API key for provider %q in the DPAPI vault %s; set $env:%s once in this terminal to store it",
			cfg.Provider, vaultDir, KeyEnv), ErrNotConfigured
	}
	return cfg, key, "", nil
}

// Load 读取 .env 里的非敏感项，进程环境变量可以覆盖文件里的值。配置不齐时 missing 列出缺的变量名。
// .env 里一旦出现 API Key 就返回错误：明文密钥落进仓库目录必须当场拦下，而不是悄悄用掉。
func Load(dotEnvPath string) (Config, []string, error) {
	vars, err := ReadDotEnv(dotEnvPath)
	if err != nil {
		return Config{}, nil, err
	}
	if _, leaked := vars[KeyEnv]; leaked {
		return Config{}, nil, fmt.Errorf(
			"%s must not contain %s: a key in that file is plaintext on disk; delete the line and set $env:%s in the terminal instead",
			dotEnvPath, KeyEnv, KeyEnv)
	}
	var cfg Config
	var missing []string
	for _, field := range [...]struct {
		name string
		dst  *string
	}{
		{"YUANJIAN_REAL_LLM_PROVIDER", &cfg.Provider},
		{"YUANJIAN_REAL_LLM_BASE_URL", &cfg.BaseURL},
		{"YUANJIAN_REAL_LLM_MODEL", &cfg.Model},
		{"YUANJIAN_REAL_LLM_API", &cfg.API},
	} {
		if *field.dst = cmp.Or(os.Getenv(field.name), vars[field.name]); *field.dst == "" {
			missing = append(missing, field.name)
		}
	}
	return cfg, missing, nil
}

// VaultDir 是真实模型验收存放密钥的位置：%LOCALAPPDATA%\yuanjian\real-llm。
// 放在用户目录而不是仓库里：磁盘上只有 DPAPI 密文，换机器、换 Windows 用户都解不开。
func VaultDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate the user cache dir: %w", err)
	}
	return filepath.Join(cache, "yuanjian", "real-llm"), nil
}

// Key 取供应商的 API Key。进程环境里有 KeyEnv 时把它覆盖写入密钥库并返回 imported=true；
// 否则从密钥库解密读取。密钥库里也没有时 key 为空。
func Key(vaultDir, provider string) (key string, imported bool, err error) {
	vault, err := secrets.OpenVault(vaultDir)
	if err != nil {
		return "", false, err
	}
	if fromEnv := os.Getenv(KeyEnv); fromEnv != "" {
		if err := vault.Set(provider, fromEnv); err != nil {
			return "", false, fmt.Errorf("store %s in the vault: %w", KeyEnv, err)
		}
		return fromEnv, true, nil
	}
	key, err = vault.Get(provider)
	if errors.Is(err, secrets.ErrSecretNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return key, false, nil
}

// ReadDotEnv 解析最简格式的 KEY=VALUE 文件：空行与整行 # 注释忽略，值两侧成对引号去掉。
// 文件不存在视为“没有配置”，不是错误。
func ReadDotEnv(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	// Windows 上用 PowerShell 重定向生成的文件常是 UTF-16，键名根本读不出来，直接说清楚。
	if bytes.HasPrefix(data, []byte{0xFF, 0xFE}) || bytes.HasPrefix(data, []byte{0xFE, 0xFF}) {
		return nil, fmt.Errorf("%s is UTF-16 encoded; save it as UTF-8", path)
	}
	vars := make(map[string]string)
	for line := range strings.Lines(strings.TrimPrefix(string(data), "\uFEFF")) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s: not a KEY=VALUE line: %.80s", path, line)
		}
		vars[strings.TrimSpace(name)] = unquote(strings.TrimSpace(value))
	}
	return vars, nil
}

// unquote 去掉值两侧成对的引号。
func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}
