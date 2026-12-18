package piworker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"yuanjian/internal/modelproxy"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

// 这些测试拉起真实的 `node pi-runner/dist/index.js`，经 S1-03 的 ModelProxy 打到本地脚本化上游。
// 不联网，也不使用任何真实密钥：上游断言的鉴权头来自 DPAPI 密钥库里的测试 Key。

const (
	testAPIKey  = "sk-ant-VAULT-KEY-0123456789abcdef"
	testModel   = "claude-sonnet-4"
	testPrompt  = "You are a test auditor."
	toolUseID   = "toolu_1"
	toolOutput  = "FILE-CONTENT-7f3a"
	stillActive = 259 // STILL_ACTIVE：进程尚未退出时的退出码

	processQueryLimitedInformation = 0x1000
)

var (
	procIsProcessInJob = syscall.NewLazyDLL("kernel32.dll").NewProc("IsProcessInJob")

	// unusedTools 用在不应发生工具调用的测试里：一旦被调到就让测试失败。
	unusedTools = func(_ context.Context, name string, _ json.RawMessage) (string, error) {
		return "", fmt.Errorf("unexpected tool call %q", name)
	}
)

// findNode 找到 pi-runner 需要的 Node（>= 22.19.0）；返回的 error 说明这台机器为什么跑不了。
var findNode = sync.OnceValues(func() (string, error) {
	path, err := exec.LookPath("node")
	if err != nil {
		return "", fmt.Errorf("node not found in PATH: %w", err)
	}
	out, err := exec.Command(path, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("%s --version: %w", path, err)
	}
	var major, minor int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "v%d.%d.", &major, &minor); err != nil {
		return "", fmt.Errorf("parse %q: %w", out, err)
	}
	if major != 22 || minor < 19 {
		return "", fmt.Errorf("Node %s is older than the required v22.19.0", strings.TrimSpace(string(out)))
	}
	return path, nil
})

func requireNode(t *testing.T) string {
	t.Helper()
	path, err := findNode()
	if err != nil {
		t.Skipf("pi-runner integration test needs Node >= 22.19.0: %v", err)
	}
	return path
}

// repoRoot 返回仓库根目录（本文件在 internal/piworker 下，向上两级）。
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// runnerPath 返回仓库里构建好的 pi-runner 入口。
func runnerPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(repoRoot(t), "pi-runner", "dist", "index.js")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("pi-runner is not built (%s); run `npm run build` in pi-runner first: %v", path, err)
	}
	return path
}

// fakeStep 是脚本化上游对一次请求的应答：先流出 text，再按需发起一次 read_file 调用。
type fakeStep struct {
	text     string
	toolCall bool
	hang     bool // 发完上述内容后挂起，直到客户端断开
}

// fakeUpstream 是本地的 Anthropic Messages 上游：按请求顺序回放脚本，并记录每个请求的
// 路径、鉴权头与正文，供测试断言 ModelProxy 注入的密钥和模型实际看到的内容。
type fakeUpstream struct {
	steps   []fakeStep
	srv     *httptest.Server
	release chan struct{} // 测试收尾时放开盘中的 hang，免得 Close 一直等
	aborted atomic.Int32

	mu      sync.Mutex
	paths   []string
	auths   []string
	apiKeys []string
	bodies  []string
}

func newFakeUpstream(t *testing.T, steps ...fakeStep) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{steps: steps, release: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		close(f.release)
		f.srv.Close()
	})
	return f
}

// snapshot 返回到目前为止每个请求的路径、Authorization、X-Api-Key 与正文。
func (f *fakeUpstream) snapshot() (paths, auths, apiKeys, bodies []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.paths), slices.Clone(f.auths), slices.Clone(f.apiKeys), slices.Clone(f.bodies)
}

func (f *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	index := len(f.bodies)
	f.paths = append(f.paths, r.URL.Path)
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.apiKeys = append(f.apiKeys, r.Header.Get("X-Api-Key"))
	f.bodies = append(f.bodies, string(body))
	step := fakeStep{text: "FINAL"}
	if index < len(f.steps) {
		step = f.steps[index]
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	event := func(name, data string) {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	event("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant",`+
		`"model":"fake","content":[],"stop_reason":null,"stop_sequence":null,`+
		`"usage":{"input_tokens":3200,"output_tokens":0,"cache_read_input_tokens":1800,"cache_creation_input_tokens":0}}}`)
	block := 0
	if step.text != "" {
		event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, block))
		event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%s}}`, block, quote(step.text)))
		event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, block))
		block++
	}
	if step.toolCall {
		event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"%s","name":"read_file","input":{}}}`, block, toolUseID))
		event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"hello.txt\"}"}}`, block))
		event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, block))
	}
	if step.hang {
		select {
		case <-r.Context().Done(): // 客户端断开：取消确实中止了在途的模型请求
		case <-f.release:
		}
		f.aborted.Add(1)
		return
	}
	stop := "end_turn"
	if step.toolCall {
		stop = "tool_use"
	}
	event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%s,"stop_sequence":null},"usage":{"output_tokens":640}}`, quote(stop)))
	event("message_stop", `{"type":"message_stop"}`)
}

func quote(s string) string {
	b, err := jsonv2.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// envOptions 描述一条测试流水线的上游：要么是本地脚本化上游，要么是真实端点（real_llm 验收）。
type envOptions struct {
	steps    []fakeStep // 非空时创建本地脚本化上游，并忽略 upstream
	upstream string     // UpstreamBase，例如 https://api.anthropic.com
	provider string     // 密钥库里的供应商名
	apiKey   string
	api      string
	maxSteps int // 0 表示 64
}

// testEnv 把 store、密钥库、ModelProxy 和一个已登记的 run 串起来，并提供一份可用的 SpawnConfig。
type testEnv struct {
	db        *store.DB
	upstream  *fakeUpstream // 使用真实端点时为 nil
	proxyBase string        // RegisterRun 返回的基础 URL，已含 run token
	cfg       SpawnConfig
}

func newTestEnv(t *testing.T, steps ...fakeStep) *testEnv {
	t.Helper()
	return newEnv(t, envOptions{steps: steps, provider: "anthropic", apiKey: testAPIKey, api: APIAnthropic})
}

func newEnv(t *testing.T, o envOptions) *testEnv {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	if err := vault.Set(o.provider, o.apiKey); err != nil {
		t.Fatalf("vault.Set(%s): %v", o.provider, err)
	}
	upstreamBase := o.upstream
	var upstream *fakeUpstream
	if o.upstream == "" {
		upstream = newFakeUpstream(t, o.steps...)
		upstreamBase = upstream.srv.URL
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		t.Fatalf("modelproxy.New: %v", err)
	}
	t.Cleanup(func() {
		if err := proxy.Close(context.Background()); err != nil {
			t.Errorf("proxy.Close: %v", err)
		}
	})

	// model_calls.session_id 有外键：按规格先播种 project -> revision -> session。
	ctx := t.Context()
	project := &store.Project{RootPath: `C:\piworker-test`, Name: "piworker-test"}
	session := &store.Session{Mode: "coding", Role: "main", PISessionPath: filepath.Join(dataDir, "sessions", "main.jsonl")}
	err = db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateProject(ctx, tx, project); err != nil {
			return err
		}
		rev := &store.Revision{ProjectID: project.ProjectID, ManifestHash: "sha256:" + strings.Repeat("a", 64), ManifestArtID: "art-manifest"}
		if err := db.CreateRevision(ctx, tx, rev); err != nil {
			return err
		}
		session.ProjectID, session.RevisionID = project.ProjectID, rev.RevisionID
		return db.CreateSession(ctx, tx, session)
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}
	token := "tok-" + rand.Text()
	proxyBase, err := proxy.RegisterRun(modelproxy.RunGuard{
		RunToken: token, SessionID: session.SessionID, Provider: o.provider, UpstreamBase: upstreamBase, MaxSteps: cmp.Or(o.maxSteps, 64),
	})
	if err != nil {
		t.Fatalf("RegisterRun: %v", err)
	}
	return &testEnv{
		db:        db,
		upstream:  upstream,
		proxyBase: proxyBase,
		cfg: SpawnConfig{
			NodePath: requireNode(t), RunnerPath: runnerPath(t),
			SessionDir: filepath.Join(dataDir, "sessions", "runner"),
			ProjectID:  project.ProjectID, SessionID: session.SessionID, Role: "main",
			Model: testModel, API: o.api, ProxyURL: proxyBase, RunToken: token,
			SystemPrompt: testPrompt, AllowedTools: []string{"read_file"},
		},
	}
}

// spawn 拉起 runner，并保证测试结束时一定会 Close。
func (e *testEnv) spawn(t *testing.T, tools ToolHandler, sink EventSink) *Worker {
	t.Helper()
	w, err := Spawn(t.Context(), e.cfg, e.db, tools, sink)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return w
}

// modelCallStates 按写入顺序返回 model_calls 的状态列。
func (e *testEnv) modelCallStates(t *testing.T) []string {
	t.Helper()
	rows, err := e.db.ReadDB().QueryContext(t.Context(), `SELECT state FROM model_calls ORDER BY rowid`)
	if err != nil {
		t.Fatalf("query model_calls: %v", err)
	}
	defer rows.Close()
	var states []string
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			t.Fatalf("scan model_calls: %v", err)
		}
		states = append(states, state)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate model_calls: %v", err)
	}
	return states
}

// callsSettleTo 等到 model_calls 的状态列恰好变成 want：代理在流结束后才异步落账。
func (e *testEnv) callsSettleTo(t *testing.T, want ...string) {
	t.Helper()
	eventually(t, "model_calls to become "+strings.Join(want, ","), func() bool {
		return slices.Equal(e.modelCallStates(t), want)
	})
}

// recorder 线程安全地收集事件。
type recorder struct {
	mu     sync.Mutex
	events []RunnerEvent
}

func (r *recorder) sink(ev RunnerEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recorder) snapshot() []RunnerEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *recorder) find(typ EventType, n int) (RunnerEvent, bool) {
	seen := 0
	for _, ev := range r.snapshot() {
		if ev.Type != typ {
			continue
		}
		if seen == n {
			return ev, true
		}
		seen++
	}
	return RunnerEvent{}, false
}

// waitFor 等到指定类型的第 n 条事件（从 0 数）出现，20 秒内没等到就让测试失败。
func (r *recorder) waitFor(t *testing.T, typ EventType, n int) RunnerEvent {
	t.Helper()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if ev, ok := r.find(typ, n); ok {
			return ev
		}
		if time.Since(start) > 20*time.Second {
			t.Fatalf("no %s #%d within 20s; events so far: %s", typ, n, r.sequence())
		}
	}
}

// sequence 按到达顺序列出这些事件类型的名字，用来断言帧的先后关系。
func (r *recorder) sequence(types ...EventType) string {
	var seq []string
	for _, ev := range r.snapshot() {
		if len(types) == 0 || slices.Contains(types, ev.Type) {
			seq = append(seq, string(ev.Type))
		}
	}
	return strings.Join(seq, " ")
}

// text 把所有 text_delta 拼成完整的回复文本。
func (r *recorder) text() string {
	var b strings.Builder
	for _, ev := range r.snapshot() {
		if ev.Type == EventTextDelta {
			b.WriteString(ev.Delta)
		}
	}
	return b.String()
}

type outcome struct {
	res *TurnResult
	err error
}

// startPrompt 在另一个协程里跑一轮 prompt，结果经 channel 交回（同时提供 happens-before）。
func startPrompt(w *Worker, ctx context.Context, text string) <-chan outcome {
	done := make(chan outcome, 1)
	go func() {
		res, err := w.Prompt(ctx, text, 8)
		done <- outcome{res, err}
	}()
	return done
}

// eventually 等待 condition 成立；代理落账是异步的，这类断言都必须轮询。
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for start := time.Now(); !condition(); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// pidAlive 报告 pid 是否仍是一个未退出的进程。
func pidAlive(pid int) bool {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// inJob 用 IsProcessInJob 报告 pid 是否在作业 j 里。
func inJob(t *testing.T, pid int, j *jobObject) bool {
	t.Helper()
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d): %v", pid, err)
	}
	defer syscall.CloseHandle(h)
	var member int32
	ok, _, callErr := procIsProcessInJob.Call(uintptr(h), uintptr(j.handle), uintptr(unsafe.Pointer(&member)))
	if ok == 0 {
		t.Fatalf("IsProcessInJob(%d): %v", pid, callErr)
	}
	return member != 0
}

// parsePID 取出哑进程写到 stderr 的 "PID=<n>"；Spawn 的错误信息里带着 stderr 末尾。
func parsePID(t *testing.T, message string) int {
	t.Helper()
	_, tail, ok := strings.Cut(message, "PID=")
	if !ok {
		t.Fatalf("no PID in Spawn error: %v", message)
	}
	var pid int
	if _, err := fmt.Sscanf(tail, "%d", &pid); err != nil {
		t.Fatalf("parse PID in %q: %v", tail, err)
	}
	return pid
}

// ---- 真实模型验收的本地配置（供 worker_real_llm_test.go 使用）----
//
// 非敏感项放仓库根目录的 .env（已被 Git 忽略，模板见 .env.example）；API Key 不落明文，
// 经 DPAPI 密钥库保管，位置在用户目录而不是仓库里。

// realModelKeyEnv 是 API Key 唯一的录入入口：只在当前终端会话里临时设置，由测试加密入库。
const realModelKeyEnv = "YUANJIAN_REAL_LLM_API_KEY"

// realModelConfig 是真实模型验收的非敏感配置。
type realModelConfig struct {
	provider string
	baseURL  string
	model    string
	api      string
}

// loadRealModelConfig 读取 .env 里的非敏感项，进程环境变量可以覆盖文件里的值。
// 配置不齐时 missing 列出缺的变量名。.env 里一旦出现 API Key 就返回错误：明文密钥落进仓库目录
// 必须当场拦下，而不是悄悄用掉。
func loadRealModelConfig(dotEnvPath string) (realModelConfig, []string, error) {
	vars, err := readDotEnv(dotEnvPath)
	if err != nil {
		return realModelConfig{}, nil, err
	}
	if _, leaked := vars[realModelKeyEnv]; leaked {
		return realModelConfig{}, nil, fmt.Errorf(
			"%s must not contain %s: a key in that file is plaintext on disk; delete the line and set $env:%s in the terminal instead",
			dotEnvPath, realModelKeyEnv, realModelKeyEnv)
	}
	var cfg realModelConfig
	var missing []string
	for _, field := range [...]struct {
		name string
		dst  *string
	}{
		{"YUANJIAN_REAL_LLM_PROVIDER", &cfg.provider},
		{"YUANJIAN_REAL_LLM_BASE_URL", &cfg.baseURL},
		{"YUANJIAN_REAL_LLM_MODEL", &cfg.model},
		{"YUANJIAN_REAL_LLM_API", &cfg.api},
	} {
		if *field.dst = cmp.Or(os.Getenv(field.name), vars[field.name]); *field.dst == "" {
			missing = append(missing, field.name)
		}
	}
	return cfg, missing, nil
}

// realModelVaultDir 是真实模型验收存放密钥的位置：%LOCALAPPDATA%\yuanjian\real-llm。
// 放在用户目录而不是仓库里：磁盘上只有 DPAPI 密文，换机器、换 Windows 用户都解不开。
func realModelVaultDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate the user cache dir: %w", err)
	}
	return filepath.Join(cache, "yuanjian", "real-llm"), nil
}

// realModelKey 取供应商的 API Key。进程环境里有 YUANJIAN_REAL_LLM_API_KEY 时把它覆盖写入密钥库并
// 返回 imported=true；否则从密钥库解密读取。密钥库里也没有时 key 为空。
func realModelKey(vaultDir, provider string) (key string, imported bool, err error) {
	vault, err := secrets.OpenVault(vaultDir)
	if err != nil {
		return "", false, err
	}
	if fromEnv := os.Getenv(realModelKeyEnv); fromEnv != "" {
		if err := vault.Set(provider, fromEnv); err != nil {
			return "", false, fmt.Errorf("store %s in the vault: %w", realModelKeyEnv, err)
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

// readDotEnv 解析最简格式的 KEY=VALUE 文件：空行与整行 # 注释忽略，值两侧成对引号去掉。
// 文件不存在视为“没有配置”，不是错误。
func readDotEnv(path string) (map[string]string, error) {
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

func TestWorker_ToolRoundTrip(t *testing.T) {
	env := newTestEnv(t, fakeStep{text: "Reading the file.", toolCall: true}, fakeStep{text: "FINAL: the file is safe."})
	// 宿主机里塞满绝不能进子进程的变量，尤其是供应商 Key。
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-HOST-KEY-must-not-leak")
	t.Setenv("OPENAI_API_KEY", "sk-host-must-not-leak")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("PI_CODING_AGENT_DIR", `C:\host\.pi`)

	calls := make(chan ToolCall, 4)
	rec := &recorder{}
	w := env.spawn(t, func(_ context.Context, name string, args json.RawMessage) (string, error) {
		calls <- ToolCall{Tool: name, Args: args}
		return toolOutput, nil
	}, rec.sink)
	pid := w.PID()

	// 子进程环境必须恰好是白名单五项，PATH 里只有 node 所在目录。
	wantEnv := []string{
		"PATH=" + filepath.Dir(env.cfg.NodePath),
		"SYSTEMROOT=" + os.Getenv("SYSTEMROOT"),
		"YUANJIAN_PROXY_URL=" + env.proxyBase,
		"YUANJIAN_RUN_TOKEN=" + env.cfg.RunToken,
		"YUANJIAN_SESSION_DIR=" + env.cfg.SessionDir,
	}
	if got := slices.Clone(w.cmd.Env); !slices.Equal(got, wantEnv) {
		t.Errorf("child env is not exactly the whitelist:\n got  %q\n want %q", got, wantEnv)
	}
	if !inJob(t, pid, w.job) {
		t.Error("the runner must be in the kill-on-close job right after Spawn")
	}

	res, err := w.Prompt(t.Context(), "Read hello.txt and tell me whether it is safe.", 8)
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if res.StopReason != "end_turn" {
		t.Errorf("stop reason = %q, want end_turn", res.StopReason)
	}
	if res.Usage != (Usage{InputTokens: 6400, CachedTokens: 3600, OutputTokens: 1280}) {
		t.Errorf("usage = %+v, want the two model responses accumulated", res.Usage)
	}
	if got, want := rec.sequence(EventReady, EventTextDelta, EventToolCall, EventTurnEnd),
		"ready text_delta tool_call text_delta turn_end"; got != want {
		t.Errorf("frame order = %q, want %q", got, want)
	}
	call := rec.waitFor(t, EventToolCall, 0).ToolCall
	if call.Tool != "read_file" || call.CallID != toolUseID || string(call.Args) != `{"path":"hello.txt"}` {
		t.Errorf("tool_call event = %+v", call)
	}
	if got := <-calls; got.Tool != call.Tool || string(got.Args) != string(call.Args) {
		t.Errorf("tool handler got %+v, want %+v", got, call)
	}
	if result := rec.waitFor(t, EventToolResult, 0); !result.OK || result.Truncated || result.ArtifactID != "" || result.Bytes != len(toolOutput) {
		t.Errorf("tool result event = %+v", result)
	}

	// 上游只见过 ModelProxy 注入的密钥库 Key，第二个请求带着工具结果回到模型。
	paths, auths, apiKeys, bodies := env.upstream.snapshot()
	if len(paths) != 2 {
		t.Fatalf("upstream saw %d requests, want 2", len(paths))
	}
	for i := range paths {
		if paths[i] != "/v1/messages" || auths[i] != "Bearer "+testAPIKey || apiKeys[i] != testAPIKey {
			t.Errorf("request %d: path=%q auth=%q x-api-key=%q", i, paths[i], auths[i], apiKeys[i])
		}
	}
	if !strings.Contains(bodies[0], testPrompt) || !strings.Contains(bodies[0], "Read hello.txt") {
		t.Error("the first model request must carry init.system_prompt and the prompt text")
	}
	if !strings.Contains(bodies[1], toolOutput) || !strings.Contains(bodies[1], toolUseID) {
		t.Error("the second model request must carry the tool result for the model's tool_use id")
	}
	env.callsSettleTo(t, "settled", "settled")
	if _, err := os.Stat(w.Config().PISessionFile); err != nil {
		t.Errorf("the Pi session file must be persisted: %v", err)
	}

	// 优雅关闭：Close 返回时进程必须已经不在，可重复调用，之后不再接受 prompt。
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if pidAlive(pid) {
		t.Errorf("runner pid %d is still alive right after Close returned", pid)
	}
	if err := w.ExitError(); err != nil {
		t.Errorf("a graceful shutdown must leave ExitError nil, got %v", err)
	}
	if ev := rec.waitFor(t, EventExit, 0); ev.Err != nil {
		t.Errorf("Exit event = %v, want nil", ev.Err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := w.Prompt(t.Context(), "after close", 1); !errors.Is(err, ErrClosed) {
		t.Errorf("Prompt after Close = %v, want ErrClosed", err)
	}
}

func TestWorker_OversizedToolResultBecomesArtifact(t *testing.T) {
	env := newTestEnv(t, fakeStep{text: "Dumping.", toolCall: true}, fakeStep{text: "FINAL"})
	big := "BEGIN-MARKER\n" + strings.Repeat("0123456789abcdef", (512<<10)/16) + "\nEND-MARKER"
	rec := &recorder{}
	w := env.spawn(t, func(context.Context, string, json.RawMessage) (string, error) { return big, nil }, rec.sink)

	if _, err := w.Prompt(t.Context(), "Dump the file.", 8); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	result := rec.waitFor(t, EventToolResult, 0)
	if !result.OK || !result.Truncated || result.ArtifactID == "" || result.Bytes != len(big) {
		t.Fatalf("tool result event = %+v", result)
	}
	data, meta, err := env.db.ReadArtifact(t.Context(), result.ArtifactID)
	if err != nil {
		t.Fatalf("ReadArtifact: %v", err)
	}
	if string(data) != big || meta.Kind != artifactKindLog || meta.ProjectID != env.cfg.ProjectID {
		t.Errorf("artifact kind=%q project=%q bytes=%d, want the full %d-byte tool output", meta.Kind, meta.ProjectID, len(data), len(big))
	}
	_, _, _, bodies := env.upstream.snapshot()
	second := bodies[len(bodies)-1]
	if !strings.Contains(second, "BEGIN-MARKER") || strings.Contains(second, "END-MARKER") || len(second) > 64<<10 {
		t.Errorf("the model must only receive the preview; second request is %d bytes", len(second))
	}
}

func TestWorker_CancelStopsInFlightTurn(t *testing.T) {
	env := newTestEnv(t, fakeStep{text: "PARTIAL", hang: true}, fakeStep{text: "AFTER-CANCEL"})
	rec := &recorder{}
	w := env.spawn(t, unusedTools, rec.sink)

	running := startPrompt(w, t.Context(), "Start a long turn.")
	rec.waitFor(t, EventTextDelta, 0)

	// 排队中的 prompt：ctx 一取消就该立即返回，而且不能打断正在跑的那一轮。
	queuedCtx, cancelQueued := context.WithCancel(t.Context())
	queued := startPrompt(w, queuedCtx, "Queued behind the long turn.")
	cancelQueued()
	select {
	case got := <-queued:
		if !errors.Is(got.err, context.Canceled) {
			t.Errorf("queued prompt error = %v, want context.Canceled", got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a queued prompt must return as soon as its ctx is cancelled")
	}
	if env.upstream.aborted.Load() != 0 {
		t.Error("cancelling a queued prompt must not abort the running turn")
	}

	if err := w.Cancel(); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	select {
	case got := <-running:
		if got.err != nil || got.res == nil || got.res.StopReason != "cancelled" {
			t.Errorf("cancelled turn = (%+v, %v), want stop reason cancelled", got.res, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled turn did not settle")
	}
	if ev := rec.waitFor(t, EventTurnEnd, 0); ev.StopReason != "cancelled" {
		t.Errorf("turn_end stop reason = %q, want cancelled", ev.StopReason)
	}
	eventually(t, "the upstream to see the aborted request", func() bool { return env.upstream.aborted.Load() == 1 })
	// 被中断的那次调用记为 unknown（严禁自动重发），上游自始至终只收到这一个请求。
	env.callsSettleTo(t, "unknown")

	// runner 仍然可用。
	res, err := w.Prompt(t.Context(), "Continue after the cancel.", 8)
	if err != nil || res.StopReason != "end_turn" {
		t.Fatalf("prompt after cancel = (%+v, %v)", res, err)
	}
	env.callsSettleTo(t, "unknown", "settled")
}

func TestWorker_RunnerCrashFailsPendingPrompt(t *testing.T) {
	env := newTestEnv(t, fakeStep{text: "PARTIAL", hang: true})
	rec := &recorder{}
	w := env.spawn(t, unusedTools, rec.sink)

	pending := startPrompt(w, t.Context(), "Hang with me.")
	rec.waitFor(t, EventTextDelta, 0)
	pid := w.PID()
	if err := w.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill runner: %v", err)
	}

	select {
	case got := <-pending:
		if !errors.Is(got.err, ErrRunnerExited) {
			t.Errorf("pending prompt error = %v, want ErrRunnerExited", got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the pending prompt must fail once the runner is gone")
	}
	exit := rec.waitFor(t, EventExit, 0)
	if exitErr, ok := errors.AsType[*exec.ExitError](exit.Err); !ok || exitErr.ExitCode() == 0 {
		t.Errorf("Exit event must carry a non-zero process exit status, got %v", exit.Err)
	}
	if pidAlive(pid) {
		t.Errorf("runner pid %d is still alive", pid)
	}
	env.callsSettleTo(t, "unknown")
	if err := w.Close(); err != nil {
		t.Errorf("Close after a crash = %v", err)
	}
}

func TestWorker_PromptsRunOneAtATime(t *testing.T) {
	env := newTestEnv(t, fakeStep{text: "FIRST"}, fakeStep{text: "SECOND"})
	rec := &recorder{}
	w := env.spawn(t, unusedTools, rec.sink)

	first, second := startPrompt(w, t.Context(), "first"), startPrompt(w, t.Context(), "second")
	a, b := <-first, <-second
	if a.err != nil || b.err != nil {
		t.Fatalf("prompts failed: %v, %v", a.err, b.err)
	}
	// 哪个协程先抢到执行权是随机的；要证明的是两轮严格先后执行、编号连续、输入输出对得上。
	ids := []string{a.res.ReqID, b.res.ReqID}
	if !slices.Equal(slices.Sorted(slices.Values(ids)), []string{"p1", "p2"}) {
		t.Errorf("req ids = %v, want p1 and p2", ids)
	}
	if got := rec.text(); got != "FIRSTSECOND" {
		t.Errorf("streamed text = %q, want the two turns strictly one after another", got)
	}
	_, _, _, bodies := env.upstream.snapshot()
	firstText := "second"
	if a.res.ReqID == "p1" {
		firstText = "first"
	}
	if len(bodies) != 2 || !strings.Contains(bodies[0], firstText) {
		t.Errorf("the first model request must belong to the turn that got p1 (%q)", firstText)
	}
	if _, err := w.Prompt(t.Context(), "zero turns", 0); err == nil {
		t.Error("max_turns < 1 must be rejected")
	}
}

func TestJobObject_KillsProcessesWhenHandleCloses(t *testing.T) {
	node := requireNode(t)
	// 一个不会自己退出的哑进程：没有 stdin 管道可供读到 EOF，只靠 interval 活着。
	cmd := exec.Command(node, "-e", "setInterval(() => {}, 1000)")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dummy process: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	pid := cmd.Process.Pid

	job, err := newKillOnCloseJob()
	if err != nil {
		t.Fatalf("newKillOnCloseJob: %v", err)
	}
	if err := job.assign(pid); err != nil {
		t.Fatalf("assign: %v", err)
	}
	if !pidAlive(pid) || !inJob(t, pid, job) {
		t.Fatal("the dummy process must be alive and inside the job before the handle is closed")
	}

	// 关闭最后一个句柄，正是主进程崩溃时内核替我们做的事。
	if err := job.close(); err != nil {
		t.Fatalf("close job: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the job handle must terminate every process in the job")
	}
	if pidAlive(pid) {
		t.Errorf("dummy pid %d survived the job handle close", pid)
	}
}

func TestJobObject_ReapsStartedRunnerWhenAssignFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := SpawnConfig{NodePath: requireNode(t), RunnerPath: runnerPath(t), SessionDir: t.TempDir()}
	cmd := exec.CommandContext(ctx, cfg.NodePath, cfg.RunnerPath)
	cmd.Dir, cmd.Env = cfg.SessionDir, childEnv(&cfg)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	// 空句柄让 Windows 拒绝已启动的进程加入作业。
	const errorInvalidHandle syscall.Errno = 6
	if err := (&jobObject{}).start(cmd); !errors.Is(err, errorInvalidHandle) {
		t.Fatalf("start with an invalid job handle = %v, want ERROR_INVALID_HANDLE", err)
	}
	if ctx.Err() != nil || cmd.ProcessState == nil || pidAlive(cmd.Process.Pid) {
		t.Fatal("start must reap the already-started runner before its context expires")
	}
}

func TestSpawnConfig_Normalize(t *testing.T) {
	dir := t.TempDir()
	node, runner := filepath.Join(dir, "node.exe"), filepath.Join(dir, "index.js")
	for _, f := range []string{node, runner} {
		writeTestFile(t, f, "")
	}
	valid := func() SpawnConfig {
		return SpawnConfig{NodePath: node, RunnerPath: runner, SessionDir: filepath.Join(dir, "s"), Model: testModel}
	}
	cases := []struct {
		name   string
		mutate func(*SpawnConfig)
		want   string
	}{
		{"relative node", func(c *SpawnConfig) { c.NodePath = "node.exe" }, "absolute"},
		{"missing runner", func(c *SpawnConfig) { c.RunnerPath = filepath.Join(dir, "missing.js") }, "runner script"},
		{"no session dir", func(c *SpawnConfig) { c.SessionDir = " " }, "SessionDir"},
		{"no model", func(c *SpawnConfig) { c.Model = " " }, "Model"},
		{"unknown api", func(c *SpawnConfig) { c.API = "grpc" }, "unsupported API"},
		{"non-http proxy", func(c *SpawnConfig) { c.ProxyURL = "ftp://x" }, "ProxyURL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid()
			tc.mutate(&cfg)
			err := cfg.normalize()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("normalize() = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
	t.Run("defaults", func(t *testing.T) {
		cfg := valid()
		if err := cfg.normalize(); err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if cfg.API != APIAnthropic || cfg.StartupTimeout != defaultStartupTimeout || cfg.AllowedTools == nil ||
			cfg.PISessionFile != filepath.Join(cfg.SessionDir, "pi-session.jsonl") {
			t.Errorf("defaults not applied: %+v", cfg)
		}
	})
}

func TestSpawn_FailsCleanlyWhenRunnerNeverBecomesReady(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(t.TempDir(), "not_runner.js")
	// 把自己的 PID 写到 stderr，方便确认失败之后进程真的被回收了。
	const pidLine = "process.stderr.write('PID=' + process.pid + '\\n');"
	cases := []struct {
		name, script, want string
		timeout            time.Duration
	}{
		{"non-frame first line", pidLine + "process.stdout.write('{\"hello\":1}\\n');setInterval(() => {}, 1000);", "not a v=1 frame", 0},
		{"exits at once", pidLine + "process.exit(3);", "exited before ready", 0},
		{"never speaks", pidLine + "setInterval(() => {}, 1000);", "no ready frame within 300ms", 300 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeTestFile(t, script, tc.script)
			cfg := env.cfg
			cfg.RunnerPath, cfg.StartupTimeout = script, tc.timeout
			_, err := Spawn(t.Context(), cfg, env.db, unusedTools, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Spawn error = %v, want it to mention %q", err, tc.want)
			}
			// 启动超时要带上进程用掉的 CPU 时间：它能把“没跑起来”和“跑得慢”区分开。
			if tc.timeout > 0 && !strings.Contains(err.Error(), "runner CPU time ") {
				t.Errorf("startup timeout must report the runner's CPU time: %v", err)
			}
			if pid := parsePID(t, err.Error()); pidAlive(pid) {
				t.Errorf("runner pid %d survived a failed Spawn", pid)
			}
		})
	}
}

func TestSpawn_RequiresDBAndTools(t *testing.T) {
	env := newTestEnv(t)
	for name, spawn := range map[string]func() (*Worker, error){
		"nil db": func() (*Worker, error) { return Spawn(t.Context(), env.cfg, nil, unusedTools, nil) },
		"nil tools": func() (*Worker, error) {
			return Spawn(t.Context(), env.cfg, env.db, nil, nil)
		},
	} {
		if w, err := spawn(); err == nil {
			w.Close()
			t.Errorf("%s: Spawn must fail", name)
		}
	}
}

func TestClose_ForceTerminatesAStubbornRunner(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(t.TempDir(), "stubborn.js")
	// 只发一个合法的 ready 帧，之后既不读 stdin 也不退出：优雅关闭对它无效，只能靠强杀兜底。
	source := "process.stdout.write('{\"v\":1,\"type\":\"ready\",\"pid\":' + process.pid + '}\\n');setInterval(() => {}, 1000);"
	writeTestFile(t, script, source)
	cfg := env.cfg
	cfg.RunnerPath = script
	w, err := Spawn(t.Context(), cfg, env.db, unusedTools, nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	pid := w.PID()

	// 关闭逻辑失效时也要回收测试子进程，避免测试一直等待管道写入。
	guard := time.AfterFunc(2*closeGrace, func() { _ = w.cmd.Process.Kill() })
	t.Cleanup(func() { _ = w.Close() })
	prompt := startPrompt(w, t.Context(), strings.Repeat("x", 1<<20))
	eventually(t, "prompt to hold the stdin write lock", func() bool {
		if w.writeMu.TryLock() {
			w.writeMu.Unlock()
			return false
		}
		return true
	})
	if err := w.Close(); err == nil || !strings.Contains(err.Error(), "did not exit within") {
		t.Errorf("Close = %v, want the forced-termination error", err)
	}
	if !guard.Stop() {
		t.Error("Close did not terminate the runner before the test deadline")
	}
	if out := <-prompt; out.err == nil {
		t.Error("the blocked prompt must return an error when the runner exits")
	}
	if pidAlive(pid) {
		t.Errorf("stubborn runner pid %d survived Close", pid)
	}
	if w.ExitError() == nil {
		t.Error("a force-killed runner must leave a non-nil ExitError")
	}
}

func TestSpawn_HonoursCancelledContext(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(t.TempDir(), "mute.js")
	writeTestFile(t, script, "process.stderr.write('PID=' + process.pid + '\\n');setInterval(() => {}, 1000);")
	cfg := env.cfg
	cfg.RunnerPath = script
	// 留出足够时间让哑进程启动并自报 PID，这样才有东西可查；取消时它永远不会发 ready。
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	_, err := Spawn(ctx, cfg, env.db, unusedTools, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Spawn with an expired ctx = %v, want context.DeadlineExceeded", err)
	}
	if pid := parsePID(t, err.Error()); pidAlive(pid) {
		t.Errorf("runner pid %d survived a cancelled Spawn", pid)
	}
}

func TestWorker_ToolOutputWithInvalidUTF8StillReachesTheModel(t *testing.T) {
	env := newTestEnv(t, fakeStep{text: "Reading.", toolCall: true}, fakeStep{text: "FINAL"})
	w := env.spawn(t, func(context.Context, string, json.RawMessage) (string, error) {
		return "head\xff mid\xfe tail", nil // 两处各自独立的非法 UTF-8：json/v2 拒绝原样编码
	}, nil)

	res, err := w.Prompt(t.Context(), "Read the binary-ish file.", 8)
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if res.StopReason != "end_turn" {
		t.Errorf("stop reason = %q, want end_turn", res.StopReason)
	}
	_, _, _, bodies := env.upstream.snapshot()
	if !strings.Contains(bodies[len(bodies)-1], "head\uFFFD mid\uFFFD tail") {
		t.Errorf("the model must receive the tool output with invalid bytes replaced:\n%s", bodies[len(bodies)-1])
	}
}

func TestReadDotEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	t.Run("a missing file means nothing is configured", func(t *testing.T) {
		vars, err := readDotEnv(path)
		if err != nil || len(vars) != 0 {
			t.Fatalf("readDotEnv = (%v, %v), want no variables and no error", vars, err)
		}
	})
	// BOM、注释、CRLF、成对引号、等号两侧空格、值里的 # 都要原样处理。
	writeTestFile(t, path, "\uFEFF# 模板注释\r\n\r\nA=one\r\nQ=\"two words\"\r\nS='three'\r\n  SPACED = four \r\nURL=https://example.test/v4#fragment\r\n")
	vars, err := readDotEnv(path)
	if err != nil {
		t.Fatalf("readDotEnv: %v", err)
	}
	want := map[string]string{"A": "one", "Q": "two words", "S": "three", "SPACED": "four", "URL": "https://example.test/v4#fragment"}
	if !maps.Equal(vars, want) {
		t.Errorf("parsed = %v, want %v", vars, want)
	}
	t.Run("UTF-16 is rejected with a hint", func(t *testing.T) {
		writeTestFile(t, path, string([]byte{0xFF, 0xFE, 'A', 0, '=', 0, '1', 0}))
		if _, err := readDotEnv(path); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("readDotEnv error = %v, want a hint to save the file as UTF-8", err)
		}
	})
	t.Run("a line without = is an error", func(t *testing.T) {
		writeTestFile(t, path, "A=1\nBROKEN\n")
		if _, err := readDotEnv(path); err == nil || !strings.Contains(err.Error(), "KEY=VALUE") {
			t.Errorf("readDotEnv error = %v, want it to name the broken line format", err)
		}
	})
}

func TestLoadRealModelConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	complete := "YUANJIAN_REAL_LLM_PROVIDER=zhipu\n" +
		"YUANJIAN_REAL_LLM_BASE_URL=https://example.test/v4\n" +
		"YUANJIAN_REAL_LLM_MODEL=file-model\n" +
		"YUANJIAN_REAL_LLM_API=openai-completions\n"
	clearRealModelEnv(t)

	if _, missing, err := loadRealModelConfig(path); err != nil || len(missing) != 4 {
		t.Fatalf("without a file = (%v, %v), want all four variables reported missing", missing, err)
	}
	writeTestFile(t, path, complete)
	t.Run("file values, environment overrides", func(t *testing.T) {
		cfg, missing, err := loadRealModelConfig(path)
		if err != nil || len(missing) != 0 {
			t.Fatalf("loadRealModelConfig = (%v, %v)", missing, err)
		}
		want := realModelConfig{provider: "zhipu", baseURL: "https://example.test/v4", model: "file-model", api: APIOpenAI}
		if cfg != want {
			t.Errorf("config = %+v, want %+v", cfg, want)
		}
		t.Setenv("YUANJIAN_REAL_LLM_MODEL", "env-model")
		if cfg, _, _ := loadRealModelConfig(path); cfg.model != "env-model" {
			t.Errorf("model = %q, want the environment variable to win over the file", cfg.model)
		}
	})
	t.Run("a key in the file is refused", func(t *testing.T) {
		writeTestFile(t, path, complete+"YUANJIAN_REAL_LLM_API_KEY=sk-leaked\n")
		if _, _, err := loadRealModelConfig(path); err == nil || !strings.Contains(err.Error(), "must not contain") {
			t.Errorf("loadRealModelConfig error = %v, want it to refuse the plaintext key", err)
		}
	})
}

func TestRealModelKey(t *testing.T) {
	vaultDir := filepath.Join(t.TempDir(), "vault")
	const key = "sk-from-this-terminal-session"
	clearRealModelEnv(t)
	if got, imported, err := realModelKey(vaultDir, "zhipu"); err != nil || got != "" || imported {
		t.Fatalf("empty vault = (%q, %v, %v), want no key and no error", got, imported, err)
	}
	t.Setenv(realModelKeyEnv, key)
	if got, imported, err := realModelKey(vaultDir, "zhipu"); err != nil || got != key || !imported {
		t.Fatalf("import = (%q, %v, %v), want the key from the environment to be stored", got, imported, err)
	}
	// 终端会话结束后环境变量消失，密钥库仍能解出同一把 Key；别的供应商看不到它。
	t.Setenv(realModelKeyEnv, "")
	if got, imported, err := realModelKey(vaultDir, "zhipu"); err != nil || got != key || imported {
		t.Fatalf("read back = (%q, %v, %v), want the stored key", got, imported, err)
	}
	if got, _, _ := realModelKey(vaultDir, "other"); got != "" {
		t.Errorf("another provider must not see this key, got %q", got)
	}
}

// clearRealModelEnv 清掉宿主终端里可能存在的真实模型变量，让断言只取决于测试给出的输入。
func clearRealModelEnv(t *testing.T) {
	t.Helper()
	for _, suffix := range []string{"PROVIDER", "BASE_URL", "MODEL", "API"} {
		t.Setenv("YUANJIAN_REAL_LLM_"+suffix, "")
	}
	t.Setenv(realModelKeyEnv, "")
}

// writeTestFile 写一个测试输入文件。
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestPreviewKeepsWholeRunes(t *testing.T) {
	// 每个汉字 3 字节，而 toolResultPreview 不是 3 的倍数：按字节硬切会切出半个字。
	long := strings.Repeat("汉", toolResultPreview) + "END"
	if got := preview(long); !utf8.ValidString(got) || strings.Contains(got, "END") || !strings.Contains(got, "truncated") {
		t.Errorf("preview must be valid UTF-8, cut before END and announce the truncation: %q…", got[len(got)-80:])
	}
	if got := preview("short"); got != "short" {
		t.Errorf("short results must pass through unchanged, got %q", got)
	}
}
