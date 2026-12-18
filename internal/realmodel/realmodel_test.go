package realmodel

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadDotEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	t.Run("a missing file means nothing is configured", func(t *testing.T) {
		vars, err := ReadDotEnv(path)
		if err != nil || len(vars) != 0 {
			t.Fatalf("ReadDotEnv = (%v, %v), want no variables and no error", vars, err)
		}
	})
	// BOM、注释、CRLF、成对引号、等号两侧空格、值里的 # 都要原样处理。
	writeFile(t, path, "\uFEFF# 模板注释\r\n\r\nA=one\r\nQ=\"two words\"\r\nS='three'\r\n  SPACED = four \r\nURL=https://example.test/v4#fragment\r\n")
	vars, err := ReadDotEnv(path)
	if err != nil {
		t.Fatalf("ReadDotEnv: %v", err)
	}
	want := map[string]string{"A": "one", "Q": "two words", "S": "three", "SPACED": "four", "URL": "https://example.test/v4#fragment"}
	if !maps.Equal(vars, want) {
		t.Errorf("parsed = %v, want %v", vars, want)
	}
	t.Run("UTF-16 is rejected with a hint", func(t *testing.T) {
		writeFile(t, path, string([]byte{0xFF, 0xFE, 'A', 0, '=', 0, '1', 0}))
		if _, err := ReadDotEnv(path); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("ReadDotEnv error = %v, want a hint to save the file as UTF-8", err)
		}
	})
	t.Run("a line without = is an error", func(t *testing.T) {
		writeFile(t, path, "A=1\nBROKEN\n")
		if _, err := ReadDotEnv(path); err == nil || !strings.Contains(err.Error(), "KEY=VALUE") {
			t.Errorf("ReadDotEnv error = %v, want it to name the broken line format", err)
		}
	})
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	complete := "YUANJIAN_REAL_LLM_PROVIDER=zhipu\n" +
		"YUANJIAN_REAL_LLM_BASE_URL=https://example.test/v4\n" +
		"YUANJIAN_REAL_LLM_MODEL=file-model\n" +
		"YUANJIAN_REAL_LLM_API=openai-completions\n"
	clearEnv(t)

	if _, missing, err := Load(path); err != nil || len(missing) != 4 {
		t.Fatalf("without a file = (%v, %v), want all four variables reported missing", missing, err)
	}
	writeFile(t, path, complete)
	t.Run("file values, environment overrides", func(t *testing.T) {
		cfg, missing, err := Load(path)
		if err != nil || len(missing) != 0 {
			t.Fatalf("Load = (%v, %v)", missing, err)
		}
		want := Config{Provider: "zhipu", BaseURL: "https://example.test/v4", Model: "file-model", API: "openai-completions"}
		if cfg != want {
			t.Errorf("config = %+v, want %+v", cfg, want)
		}
		t.Setenv("YUANJIAN_REAL_LLM_MODEL", "env-model")
		if cfg, _, _ := Load(path); cfg.Model != "env-model" {
			t.Errorf("model = %q, want the environment variable to win over the file", cfg.Model)
		}
	})
	t.Run("a key in the file is refused", func(t *testing.T) {
		writeFile(t, path, complete+KeyEnv+"=sk-leaked\n")
		if _, _, err := Load(path); err == nil || !strings.Contains(err.Error(), "must not contain") {
			t.Errorf("Load error = %v, want it to refuse the plaintext key", err)
		}
	})
}

func TestKey(t *testing.T) {
	vaultDir := filepath.Join(t.TempDir(), "vault")
	const key = "sk-from-this-terminal-session"
	clearEnv(t)
	if got, imported, err := Key(vaultDir, "zhipu"); err != nil || got != "" || imported {
		t.Fatalf("empty vault = (%q, %v, %v), want no key and no error", got, imported, err)
	}
	t.Setenv(KeyEnv, key)
	if got, imported, err := Key(vaultDir, "zhipu"); err != nil || got != key || !imported {
		t.Fatalf("import = (%q, %v, %v), want the key from the environment to be stored", got, imported, err)
	}
	// 终端会话结束后环境变量消失，密钥库仍能解出同一把 Key；别的供应商看不到它。
	t.Setenv(KeyEnv, "")
	if got, imported, err := Key(vaultDir, "zhipu"); err != nil || got != key || imported {
		t.Fatalf("read back = (%q, %v, %v), want the stored key", got, imported, err)
	}
	if got, _, _ := Key(vaultDir, "other"); got != "" {
		t.Errorf("another provider must not see this key, got %q", got)
	}
}

// clearEnv 清掉宿主终端里可能存在的真实模型变量，让断言只取决于测试给出的输入。
func clearEnv(t *testing.T) {
	t.Helper()
	for _, suffix := range []string{"PROVIDER", "BASE_URL", "MODEL", "API"} {
		t.Setenv("YUANJIAN_REAL_LLM_"+suffix, "")
	}
	t.Setenv(KeyEnv, "")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
