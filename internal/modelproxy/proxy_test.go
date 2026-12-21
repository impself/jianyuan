package modelproxy

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

const testAPIKey = "sk-real-SECRET-KEY-0123456789abcdef"

type testEnv struct {
	db         *store.DB
	vault      *secrets.Vault
	proxy      *Proxy
	projectID  string
	revisionID string
	sessionID  string
}

type callRow struct {
	callID, provider, model, state string
	taskID                         sql.NullString
	input, cached, output          int64
	cost                           float64
	settledAt                      sql.NullInt64
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := t.Context()
	dataDir := filepath.Join(t.TempDir(), "张三 My Data", "元鉴")
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		_ = db.Close()
		t.Fatalf("OpenVault: %v", err)
	}
	proxy, err := New(db, vault)
	if err != nil {
		_ = db.Close()
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := proxy.Close(context.Background()); err != nil {
			t.Errorf("proxy.Close: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})

	p := &store.Project{RootPath: `C:\proxy-test`, Name: "proxy-test"}
	var rev *store.Revision
	var sess *store.Session
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateProject(ctx, tx, p); err != nil {
			return err
		}
		rev = &store.Revision{ProjectID: p.ProjectID, ManifestHash: "sha256:" + strings.Repeat("a", 64), ManifestArtID: "art-manifest"}
		if err := db.CreateRevision(ctx, tx, rev); err != nil {
			return err
		}
		sess = &store.Session{
			ProjectID: p.ProjectID, RevisionID: rev.RevisionID, Mode: "coding", Role: "main",
			PISessionPath: filepath.Join(dataDir, "sessions", "main.jsonl"),
		}
		return db.CreateSession(ctx, tx, sess)
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	return &testEnv{db: db, vault: vault, proxy: proxy, projectID: p.ProjectID, revisionID: rev.RevisionID, sessionID: sess.SessionID}
}

func (e *testEnv) mustSetKey(t *testing.T, provider, key string) {
	t.Helper()
	if err := e.vault.Set(provider, key); err != nil {
		t.Fatalf("vault.Set(%s): %v", provider, err)
	}
}

func (e *testEnv) mustRegister(t *testing.T, g RunGuard) string {
	t.Helper()
	if g.SessionID == "" {
		g.SessionID = e.sessionID
	}
	if g.Provider == "" {
		g.Provider = "openai"
	}
	u, err := e.proxy.RegisterRun(g)
	if err != nil {
		t.Fatalf("RegisterRun: %v", err)
	}
	return u
}

func (e *testEnv) countCalls(t *testing.T, where string, args ...any) int64 {
	t.Helper()
	q := `SELECT COUNT(*) FROM model_calls`
	if where != "" {
		q += ` WHERE ` + where
	}
	var n int64
	if err := e.db.ReadDB().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count model_calls: %v", err)
	}
	return n
}

func (e *testEnv) lastCall(t *testing.T) callRow {
	t.Helper()
	var c callRow
	err := e.db.ReadDB().QueryRow(`SELECT call_id, task_id, provider, model, state,
		input_tokens, cached_tokens, output_tokens, est_cost_usd, settled_at
		FROM model_calls ORDER BY rowid DESC LIMIT 1`).Scan(
		&c.callID, &c.taskID, &c.provider, &c.model, &c.state,
		&c.input, &c.cached, &c.output, &c.cost, &c.settledAt)
	if err != nil {
		t.Fatalf("query model_calls: %v", err)
	}
	return c
}

func doPOST(t *testing.T, url, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer yj-placeholder")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("Do %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return resp, raw
}

func TestProxy_ForwardAndNoSecretLeak(t *testing.T) {
	env := newTestEnv(t)
	env.mustSetKey(t, "openai", testAPIKey)

	var gotPath, gotQuery, gotAuth, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath, gotQuery, gotAuth, gotBody = r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","usage":{"prompt_tokens":1000,"completion_tokens":500,"prompt_tokens_details":{"cached_tokens":100}}}`)
	}))
	defer upstream.Close()

	var logBuf bytes.Buffer
	oldLog := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldLog)

	base := env.mustRegister(t, RunGuard{RunToken: "tok-fwd", UpstreamBase: upstream.URL, MaxCostUSD: 100, MaxSteps: 10})
	const reqBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
	resp, raw := doPOST(t, base+"/v1/chat/completions?foo=bar", reqBody)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"resp_1"`) {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	if gotAuth != "Bearer "+testAPIKey || gotPath != "/v1/chat/completions" || gotQuery != "foo=bar" || gotBody != reqBody {
		t.Errorf("上游接收异常: auth=%q path=%q query=%q", gotAuth, gotPath, gotQuery)
	}

	c := env.lastCall(t)
	if c.taskID.Valid || c.provider != "openai" || c.model != "gpt-4o-mini" || c.state != "settled" ||
		c.input != 1000 || c.cached != 100 || c.output != 500 || c.cost <= 0 || !c.settledAt.Valid {
		t.Errorf("model_calls 异常: %+v", c)
	}
	if strings.Contains(string(raw)+logBuf.String()+fmt.Sprint(c), testAPIKey) {
		t.Error("响应、日志或账本中泄漏了真实 API Key")
	}
}

func TestProxy_SSEStreamingOpenAIAndAnthropic(t *testing.T) {
	t.Run("OpenAI 实时流透传与用量", func(t *testing.T) {
		env := newTestEnv(t)
		env.mustSetKey(t, "openai", testAPIKey)
		release := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"delta\":\"hel\"}\n\n")
			flusher.Flush()
			<-release
			_, _ = io.WriteString(w, "data: {\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":30,\"cached_tokens\":20}}\n\ndata: [DONE]\n\n")
			flusher.Flush()
		}))
		defer upstream.Close()

		base := env.mustRegister(t, RunGuard{RunToken: "tok-sse", UpstreamBase: upstream.URL})
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true}`))
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			close(release)
			t.Fatalf("Do: %v", err)
		}
		defer resp.Body.Close()

		// 验证首块实时到达，未被代理整包缓冲
		rd := bufio.NewReader(resp.Body)
		firstCh := make(chan string, 1)
		go func() {
			line, _ := rd.ReadString('\n')
			firstCh <- line
		}()
		select {
		case first := <-firstCh:
			if !strings.Contains(first, "hel") {
				close(release)
				t.Fatalf("首行异常: %q", first)
			}
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("SSE 首行超时：代理缓冲了流")
		}
		close(release)
		rest, _ := io.ReadAll(rd)
		if !strings.Contains(string(rest), "[DONE]") {
			t.Errorf("缺少 [DONE]: %s", rest)
		}
		if c := env.lastCall(t); c.state != "settled" || c.input != 120 || c.cached != 20 || c.output != 30 || c.cost <= 0 {
			t.Errorf("SSE 落账异常: %+v", c)
		}
	})

	t.Run("Anthropic 双段 SSE 用量与 X-Api-Key 注入", func(t *testing.T) {
		env := newTestEnv(t)
		const antKey = "sk-ant-real-SECRET-001122334455"
		env.mustSetKey(t, "anthropic", antKey)
		var gotHeaders http.Header
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":25}}}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":40}}\n\n")
		}))
		defer upstream.Close()

		base := env.mustRegister(t, RunGuard{RunToken: "tok-ant", Provider: "anthropic", UpstreamBase: upstream.URL})
		resp, _ := doPOST(t, base+"/messages", `{"model":"claude-sonnet-4"}`)
		if resp.StatusCode != http.StatusOK || gotHeaders.Get("X-Api-Key") != antKey || gotHeaders.Get("Authorization") != "Bearer "+antKey {
			t.Fatalf("Anthropic header/status 异常: status=%d auth=%q x-api-key=%q", resp.StatusCode, gotHeaders.Get("Authorization"), gotHeaders.Get("X-Api-Key"))
		}
		if c := env.lastCall(t); c.state != "settled" || c.input != 100 || c.cached != 25 || c.output != 40 {
			t.Errorf("Anthropic 用量异常: %+v", c)
		}
	})

	t.Run("SSE 收到 DONE 后客户端主动关流仍结算为 settled", func(t *testing.T) {
		env := newTestEnv(t)
		env.mustSetKey(t, "openai", testAPIKey)
		hold := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"usage\":{\"prompt_tokens\":210,\"completion_tokens\":15}}\n\ndata: [DONE]\n\n")
			flusher.Flush()
			// 模拟上游在 [DONE] 后尚未发 FIN，客户端先 cancel 连接。
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(hold)
			upstream.Close()
		}()

		base := env.mustRegister(t, RunGuard{RunToken: "tok-done-cancel", UpstreamBase: upstream.URL})
		reqCtx, cancel := context.WithCancel(t.Context())
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true}`))
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		rd := bufio.NewReader(resp.Body)
		for {
			line, readErr := rd.ReadString('\n')
			if strings.Contains(line, "[DONE]") {
				cancel()
				_ = resp.Body.Close()
				break
			}
			if readErr != nil {
				cancel()
				_ = resp.Body.Close()
				t.Fatalf("unexpected EOF before [DONE]: %v", readErr)
			}
		}
		// 等待代理服务端 goroutine 完成写账。
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if c := env.lastCall(t); c.state != "sending" {
				if c.state != "settled" || c.input != 210 || c.output != 15 {
					t.Fatalf("DONE 后关流结算异常: %+v", c)
				}
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("model_call 长时间停留在 sending")
	})

	t.Run("SSE 未收到 DONE 前客户端关流仍保守记为 unknown", func(t *testing.T) {
		env := newTestEnv(t)
		env.mustSetKey(t, "openai", testAPIKey)
		hold := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"usage\":{\"prompt_tokens\":99,\"completion_tokens\":3}}\n\n")
			flusher.Flush()
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(hold)
			upstream.Close()
		}()

		base := env.mustRegister(t, RunGuard{RunToken: "tok-partial-cancel", UpstreamBase: upstream.URL})
		reqCtx, cancel := context.WithCancel(t.Context())
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true}`))
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		rd := bufio.NewReader(resp.Body)
		if _, err := rd.ReadString('\n'); err != nil {
			cancel()
			_ = resp.Body.Close()
			t.Fatalf("ReadString: %v", err)
		}
		cancel()
		_ = resp.Body.Close()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if c := env.lastCall(t); c.state != "sending" {
				if c.state != "unknown" {
					t.Fatalf("未收 DONE 断流被错误记为 %q, want unknown", c.state)
				}
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("model_call 长时间停留在 sending")
	})
}

func TestProxy_LimitsSequentialAndConcurrent(t *testing.T) {
	t.Run("MaxSteps 串行与并发原子拦截", func(t *testing.T) {
		env := newTestEnv(t)
		env.mustSetKey(t, "openai", testAPIKey)
		var hits atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			time.Sleep(20 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		}))
		defer upstream.Close()

		const maxSteps, total = 3, 8
		base := env.mustRegister(t, RunGuard{RunToken: "tok-conc", UpstreamBase: upstream.URL, MaxSteps: maxSteps})
		statuses := make([]int, total)
		var wg sync.WaitGroup
		for i := range total {
			wg.Go(func() {
				resp, raw := doPOST(t, base+"/chat/completions", `{"model":"gpt-4o"}`)
				if resp.StatusCode == http.StatusTooManyRequests && !strings.Contains(string(raw), "YUANJIAN_LIMIT_REACHED") {
					t.Errorf("429 缺少错误码: %s", raw)
				}
				statuses[i] = resp.StatusCode
			})
		}
		wg.Wait()

		okCnt, limCnt := 0, 0
		for _, s := range statuses {
			if s == http.StatusOK {
				okCnt++
			} else if s == http.StatusTooManyRequests {
				limCnt++
			}
		}
		if okCnt != maxSteps || limCnt != total-maxSteps || hits.Load() != maxSteps || env.countCalls(t, "") != maxSteps {
			t.Errorf("并发限额异常: ok=%d 429=%d hits=%d rows=%d", okCnt, limCnt, hits.Load(), env.countCalls(t, ""))
		}
	})

	t.Run("MaxCostUSD 与 MaxDuration 熔断", func(t *testing.T) {
		env := newTestEnv(t)
		env.mustSetKey(t, "openai", testAPIKey)
		var hits atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1000000,"completion_tokens":0}}`)
		}))
		defer upstream.Close()

		base := env.mustRegister(t, RunGuard{RunToken: "tok-cost", UpstreamBase: upstream.URL, MaxCostUSD: 0.5})
		if resp, _ := doPOST(t, base+"/chat/completions", `{"model":"gpt-4o"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("首次请求 status=%d", resp.StatusCode)
		}
		if resp, raw := doPOST(t, base+"/chat/completions", `{"model":"gpt-4o"}`); resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(raw), "YUANJIAN_LIMIT_REACHED") || hits.Load() != 1 {
			t.Fatalf("费用熔断未生效: status=%d hits=%d", resp.StatusCode, hits.Load())
		}

		durBase := env.mustRegister(t, RunGuard{RunToken: "tok-dur", UpstreamBase: upstream.URL, MaxDuration: 25 * time.Millisecond})
		time.Sleep(50 * time.Millisecond)
		if resp, raw := doPOST(t, durBase+"/chat/completions", `{"model":"gpt-4o"}`); resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(raw), "YUANJIAN_LIMIT_REACHED") || hits.Load() != 1 {
			t.Fatalf("时长熔断未生效: status=%d hits=%d", resp.StatusCode, hits.Load())
		}
	})
}

func TestProxy_FailureStatesAndRecovery(t *testing.T) {
	t.Run("上游断连记 unknown 且零重发", func(t *testing.T) {
		env := newTestEnv(t)
		env.mustSetKey(t, "openai", testAPIKey)
		var hits atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"partial":`)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer upstream.Close()

		base := env.mustRegister(t, RunGuard{RunToken: "tok-disc", UpstreamBase: upstream.URL})
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
		if resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		if c := env.lastCall(t); c.state != "unknown" || hits.Load() != 1 {
			t.Fatalf("断连状态异常: state=%q hits=%d", c.state, hits.Load())
		}
	})

	t.Run("发前失败（缺密钥 / 连接失败）记 released", func(t *testing.T) {
		env := newTestEnv(t)
		base := env.mustRegister(t, RunGuard{RunToken: "tok-nokey", UpstreamBase: "http://127.0.0.1:1"})
		if resp, raw := doPOST(t, base+"/chat/completions", `{"model":"gpt-4o"}`); resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(raw), "YUANJIAN_SECRET_MISSING") {
			t.Fatalf("缺密钥响应异常: status=%d body=%s", resp.StatusCode, raw)
		}
		if c := env.lastCall(t); c.state != "released" {
			t.Fatalf("缺密钥 state=%q, want released", c.state)
		}

		env.mustSetKey(t, "openai", testAPIKey)
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		deadAddr := ln.Addr().String()
		_ = ln.Close()
		dialBase := env.mustRegister(t, RunGuard{RunToken: "tok-dial", UpstreamBase: "http://" + deadAddr})
		if resp, raw := doPOST(t, dialBase+"/chat/completions", `{"model":"gpt-4o"}`); resp.StatusCode != http.StatusBadGateway || strings.Contains(string(raw), testAPIKey) {
			t.Fatalf("连接失败响应异常: status=%d", resp.StatusCode)
		}
		if c := env.lastCall(t); c.state != "released" || env.countCalls(t, "") != 2 {
			t.Fatalf("连接失败 state=%q rows=%d", c.state, env.countCalls(t, ""))
		}
	})

	t.Run("RecoverUnknownCalls 幂等恢复遗留 sending", func(t *testing.T) {
		env := newTestEnv(t)
		ctx, now := t.Context(), time.Now().UTC().UnixMilli()
		_ = env.db.WriteTx(ctx, func(tx *sql.Tx) error {
			for i := range 2 {
				_, err := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, session_id, provider, model, state, created_at) VALUES (?, ?, 'openai', 'gpt-4o', 'sending', ?)`, fmt.Sprintf("left-%d", i), env.sessionID, now)
				if err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, session_id, provider, model, state, input_tokens, created_at, settled_at) VALUES ('done-1', ?, 'openai', 'gpt-4o', 'settled', 10, ?, ?)`, env.sessionID, now, now)
			return err
		})
		if n, err := env.proxy.RecoverUnknownCalls(ctx); err != nil || n != 2 {
			t.Fatalf("RecoverUnknownCalls = (%d, %v), want (2, nil)", n, err)
		}
		if env.countCalls(t, "state = 'unknown'") != 2 || env.countCalls(t, "state = 'settled'") != 1 {
			t.Errorf("恢复后状态计数异常")
		}
		if n2, err := env.proxy.RecoverUnknownCalls(ctx); err != nil || n2 != 0 {
			t.Errorf("重复恢复应幂等返回 0: (%d, %v)", n2, err)
		}
	})

	t.Run("New 在构造时就把遗留的 sending 记为 unknown", func(t *testing.T) {
		env := newTestEnv(t)
		if err := env.db.WriteTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `INSERT INTO model_calls (call_id, session_id, provider, model, state, created_at)
				VALUES ('left-by-crash', ?, 'openai', 'gpt-4o', 'sending', 1)`, env.sessionID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// 下一个进程在同一份数据上启动代理：不需要任何人记得去调用恢复。
		next, err := New(env.db, env.vault)
		if err != nil {
			t.Fatalf("New over a crashed run's ledger: %v", err)
		}
		defer next.Close(context.Background())
		if n := env.countCalls(t, "state = 'unknown'"); n != 1 || env.countCalls(t, "state = 'sending'") != 0 {
			t.Errorf("after startup: unknown=%d sending=%d, want the leftover recovered", n, env.countCalls(t, "state = 'sending'"))
		}
	})
}

// 上游吐出一行没有换行的超长 SSE：代理不能把它整段攒进内存，这一笔调用也只能记为 unknown。
func TestProxy_OversizedUpstreamLineIsCutOff(t *testing.T) {
	env := newTestEnv(t)
	env.mustSetKey(t, "openai", testAPIKey)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Repeat("x", maxSSELineBytes+1))
	}))
	defer upstream.Close()
	base := env.mustRegister(t, RunGuard{RunToken: "tok-long-line", UpstreamBase: upstream.URL})

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || int64(len(body)) > maxSSELineBytes+4096 {
		t.Fatalf("status=%d forwarded=%d bytes", resp.StatusCode, len(body))
	}
	if c := env.lastCall(t); c.state != "unknown" {
		t.Errorf("cut-off stream settled as %q, want unknown", c.state)
	}
}

func TestProxy_AuthRevokeValidationAndTaskState(t *testing.T) {
	env := newTestEnv(t)
	env.mustSetKey(t, "openai", testAPIKey)
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()

	base := env.mustRegister(t, RunGuard{RunToken: "tok-auth", UpstreamBase: upstream.URL})
	if resp, _ := doPOST(t, strings.Replace(base, "tok-auth", "tok-wrong", 1)+"/chat", `{}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未知 token status=%d", resp.StatusCode)
	}
	if resp, _ := doPOST(t, env.proxy.baseURL+"/api/events", `{}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("非法路径 status=%d", resp.StatusCode)
	}
	env.proxy.RevokeRun("tok-auth")
	if resp, _ := doPOST(t, base+"/chat", `{}`); resp.StatusCode != http.StatusUnauthorized || hits.Load() != 0 {
		t.Fatalf("吊销未生效: status=%d hits=%d", resp.StatusCode, hits.Load())
	}

	// 参数校验与重复登记拒绝
	_ = env.mustRegister(t, RunGuard{RunToken: "tok-dup", UpstreamBase: upstream.URL})
	if _, err := env.proxy.RegisterRun(RunGuard{RunToken: "tok-dup", SessionID: env.sessionID, Provider: "openai", UpstreamBase: upstream.URL}); err == nil {
		t.Error("重复 token 应被拒绝")
	}
	if _, err := New(nil, env.vault); err == nil {
		t.Error("New(nil, vault) 应报错")
	}
	for _, g := range []RunGuard{
		{RunToken: "", SessionID: env.sessionID, Provider: "openai", UpstreamBase: upstream.URL},
		{RunToken: "bad/tok", SessionID: env.sessionID, Provider: "openai", UpstreamBase: upstream.URL},
		{RunToken: "t1", SessionID: env.sessionID, Provider: "openai", UpstreamBase: "ftp://x"},
		{RunToken: "t2", SessionID: env.sessionID, Provider: "openai", UpstreamBase: upstream.URL, MaxSteps: -1},
	} {
		if _, err := env.proxy.RegisterRun(g); err == nil {
			t.Errorf("非法 RunGuard 应被拒绝: %+v", g)
		}
	}

	// Task 非 running 拒 403，切 running 后放行并绑定 task_id
	ctx := t.Context()
	task := &store.Task{ProjectID: env.projectID, RevisionID: env.revisionID, Kind: "coding_edit", State: "queued"}
	_ = env.db.WriteTx(ctx, func(tx *sql.Tx) error { return env.db.CreateTask(ctx, tx, task) })
	taskBase := env.mustRegister(t, RunGuard{RunToken: "tok-task", TaskID: task.TaskID, UpstreamBase: upstream.URL})
	if resp, raw := doPOST(t, taskBase+"/chat", `{"model":"gpt-4o"}`); resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "YUANJIAN_RUN_NOT_ACTIVE") {
		t.Fatalf("queued 任务未拒 403: status=%d body=%s", resp.StatusCode, raw)
	}
	task.State = "running"
	_ = env.db.WriteTx(ctx, func(tx *sql.Tx) error { return env.db.UpdateTask(ctx, tx, task) })
	if resp, _ := doPOST(t, taskBase+"/chat", `{"model":"gpt-4o"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("running 任务失败: status=%d", resp.StatusCode)
	}
	if c := env.lastCall(t); !c.taskID.Valid || c.taskID.String != task.TaskID {
		t.Errorf("task_id 未绑定: %+v", c.taskID)
	}
}
