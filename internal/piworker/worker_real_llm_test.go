//go:build real_llm

package piworker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestRealModelEndToEnd 是 S1-05 的签收测试：真实模型端点 -> ModelProxy（DPAPI 密钥 + model_calls
// 账本）-> 真实 pi-runner -> read_file 工具回调，完整跑通一轮受控对话：
// prompt -> tool_call(read_file) -> Go 返回受控内容 -> text_delta -> turn_end -> model_calls(settled)。
//
// 本地配置分两处，密钥绝不落明文：
//
//   - 仓库根目录的 .env（已被 Git 忽略，模板见 .env.example）放 4 个非敏感项：
//     YUANJIAN_REAL_LLM_PROVIDER / _BASE_URL / _MODEL / _API；进程环境变量可以覆盖它们。
//   - API Key 存在 DPAPI 密钥库（%LOCALAPPDATA%\yuanjian\real-llm）。首次运行前在当前终端会话里
//     临时设置一次 YUANJIAN_REAL_LLM_API_KEY，测试会把它加密入库，之后不再需要。
//
// 没配置时测试跳过；跳过不算通过。
func TestRealModelEndToEnd(t *testing.T) {
	dotEnv := filepath.Join(repoRoot(t), ".env")
	cfg, missing, err := loadRealModelConfig(dotEnv)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) > 0 {
		t.Skipf("real-model acceptance test is not configured; set %s in %s (template: .env.example)",
			strings.Join(missing, ", "), dotEnv)
	}
	base, err := url.Parse(cfg.baseURL)
	if err != nil || base.Host == "" {
		t.Fatalf("invalid YUANJIAN_REAL_LLM_BASE_URL %q", cfg.baseURL)
	}
	if cfg.api != APIAnthropic && cfg.api != APIOpenAI {
		t.Fatalf("YUANJIAN_REAL_LLM_API must be %s or %s, got %q", APIAnthropic, APIOpenAI, cfg.api)
	}
	vaultDir, err := realModelVaultDir()
	if err != nil {
		t.Fatal(err)
	}
	key, imported, err := realModelKey(vaultDir, cfg.provider)
	if err != nil {
		t.Fatal(err)
	}
	if imported {
		t.Logf("API key stored (DPAPI-encrypted) in %s; later runs do not need %s", vaultDir, realModelKeyEnv)
	}
	if key == "" {
		t.Skipf("no API key for provider %q in the DPAPI vault %s; set $env:%s once in this terminal to store it",
			cfg.provider, vaultDir, realModelKeyEnv)
	}

	const maxCalls = 6
	env := newEnv(t, envOptions{provider: cfg.provider, apiKey: key, api: cfg.api, upstream: base.Scheme + "://" + base.Host, maxSteps: maxCalls})
	// 按 S1-04 的约定：供应商自带的 base path 由 Go 拼在 run token 之后，pi-runner 原样使用。
	env.cfg.ProxyURL = env.proxyBase + strings.TrimRight(base.Path, "/")
	env.cfg.Model = cfg.model
	env.cfg.SystemPrompt = "You are a careful assistant. When asked to read a file, always use the read_file tool instead of guessing."

	const filename = "hello.txt"
	marker := "YUANJIAN-REAL-TOOL-" + rand.Text()
	fixture := filepath.Join(t.TempDir(), filename)
	writeTestFile(t, fixture, marker)
	rec := &recorder{}
	w := env.spawn(t, func(_ context.Context, name string, args json.RawMessage) (string, error) {
		t.Logf("tool call from the model: %s %s", name, args)
		if name != "read_file" {
			return "", fmt.Errorf("unexpected tool %q", name)
		}
		var request struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(args, &request); err != nil {
			return "", fmt.Errorf("decode read_file arguments: %w", err)
		}
		if request.Path != filename {
			return "", fmt.Errorf("read_file accepts only %q", filename)
		}
		content, err := os.ReadFile(fixture)
		if err != nil {
			return "", fmt.Errorf("read fixture %q: %w", filename, err)
		}
		t.Logf("read_file result: read %d bytes from %s", len(content), filename)
		return string(content), nil
	}, rec.sink)

	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	t.Logf("upstream: %s, model: %s, max calls: %d", base.Host, cfg.model, maxCalls)
	res, err := w.Prompt(ctx, `Call read_file with {"path":"hello.txt"}, then reply with the marker string read from the file.`, maxCalls+1)
	text := rec.text()
	t.Logf("assistant text: %q", text)
	t.Logf("turn result: %+v (err=%v)", res, err)
	states := env.modelCallStates(t)
	for deadline := time.Now().Add(5 * time.Second); slices.Contains(states, "sending") && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		states = env.modelCallStates(t)
	}
	t.Logf("model_calls (%d/%d): %v", len(states), maxCalls, states)
	if closeErr := w.Close(); closeErr != nil {
		t.Errorf("Close: %v", closeErr)
	}
	pid, exitCode := w.PID(), w.cmd.ProcessState.ExitCode()
	alive := pidAlive(pid)
	t.Logf("runner pid=%d exit=%d alive=%t", pid, exitCode, alive)
	if exitErr := w.ExitError(); exitCode != 0 || alive || exitErr != nil {
		t.Errorf("runner must exit cleanly; exit error: %v", exitErr)
	}
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	call, called := rec.find(EventToolCall, 0)
	result, returned := rec.find(EventToolResult, 0)
	if !called || !returned || !result.OK || result.CallID != call.ToolCall.CallID {
		t.Fatalf("read_file roundtrip did not finish; events: %s", rec.sequence())
	}
	t.Logf("tool roundtrip: %s call_id=%s returned=%d bytes", call.ToolCall.Tool, result.CallID, result.Bytes)
	if res.StopReason != "end_turn" {
		t.Errorf("stop reason = %q, want end_turn", res.StopReason)
	}
	if !strings.Contains(text, marker) {
		t.Errorf("the answer does not contain the marker that was only available through the tool: %q", text)
	}
	if i := slices.IndexFunc(states, func(s string) bool { return s != "settled" }); i >= 0 {
		t.Errorf("model_calls[%d] state = %q, want settled", i, states[i])
	}
	if len(states) < 2 || len(states) > maxCalls {
		t.Errorf("expected between 2 and %d model calls (the tool roundtrip), got %d", maxCalls, len(states))
	}
}
