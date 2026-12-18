//go:build real_llm

package piworker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"yuanjian/internal/realmodel"
)

// TestRealModelEndToEnd 是 S1-05 的签收测试：真实模型端点 -> ModelProxy（DPAPI 密钥 + model_calls
// 账本）-> 真实 pi-runner -> read_file 工具回调，完整跑通一轮受控对话：
// prompt -> tool_call(read_file) -> Go 返回受控内容 -> text_delta -> turn_end -> model_calls(settled)。
//
// 本地配置的读取方式见 internal/realmodel：非敏感项在仓库根目录的 .env，密钥在 DPAPI 密钥库。
// 没配置时测试跳过；跳过不算通过。
func TestRealModelEndToEnd(t *testing.T) {
	cfg, key, detail, err := realmodel.Resolve()
	if errors.Is(err, realmodel.ErrNotConfigured) {
		t.Skipf("real-model acceptance test is not configured: %v", detail)
	}
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API != APIAnthropic && cfg.API != APIOpenAI {
		t.Fatalf("YUANJIAN_REAL_LLM_API must be %s or %s, got %q", APIAnthropic, APIOpenAI, cfg.API)
	}
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Host == "" {
		t.Fatalf("invalid YUANJIAN_REAL_LLM_BASE_URL %q", cfg.BaseURL)
	}

	const maxCalls = 6
	env := newEnv(t, envOptions{provider: cfg.Provider, apiKey: key, api: cfg.API, upstream: base.Scheme + "://" + base.Host, maxSteps: maxCalls})
	// 按 S1-04 的约定：供应商自带的 base path 由 Go 拼在 run token 之后，pi-runner 原样使用。
	env.cfg.ProxyURL = env.proxyBase + strings.TrimRight(base.Path, "/")
	env.cfg.Model = cfg.Model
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
	t.Logf("upstream: %s, model: %s, max calls: %d", base.Host, cfg.Model, maxCalls)
	// 轮数上限与代理的步数上限是同一个数：预算用完时 runner 自己停住（max_turns），而不是多要一轮被代理拒掉。
	res, err := w.Prompt(ctx, `Call read_file with {"path":"hello.txt"}, then reply with the marker string read from the file.`, maxCalls)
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
