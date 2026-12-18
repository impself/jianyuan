// Package modelproxy 实现本机回环 LLM 反向代理与轻量用量护栏：
// 校验 run_token、注入 DPAPI 托管的真实 API Key、单写通道记账（sending→settled/released/unknown）与超限 429 熔断。
package modelproxy

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

// RunGuard 描述一次受控运行（会话或任务）的代理访问规则与轻量上限。
type RunGuard struct {
	RunToken     string        // 嵌入代理 URL：/v1/<run_token>/...
	TaskID       string        // 可空（主会话对话）
	SessionID    string        // 必填，对应 sessions.session_id
	Provider     string        // 如 "anthropic" | "openai"
	UpstreamBase string        // 如 "https://api.anthropic.com"
	MaxCostUSD   float64       // 0 表示不限制
	MaxSteps     int           // 0 表示不限制
	MaxDuration  time.Duration // 0 表示不限制
}

// Proxy 是监听在 127.0.0.1 随机端口上的回环反向代理。
type Proxy struct {
	db      *store.DB
	vault   *secrets.Vault
	srv     *http.Server
	baseURL string
	client  *http.Client

	mu     sync.RWMutex
	runs   map[string]runState
	closed bool
	wg     sync.WaitGroup
}

type runState struct {
	guard     RunGuard
	startedAt time.Time
}

const (
	// responseHeaderTimeout 是等上游响应头的上限。流式接口的头是立刻到的，迟迟不回说明上游已经不可用。
	responseHeaderTimeout = 90 * time.Second
	// maxBodyBytes 是请求体与非流式响应体的上限。带着整个上下文窗口的请求也只有几百 KB，远到不了这里；
	// 封顶是为了不让一个异常上游把进程内存打满。
	maxBodyBytes = 64 << 20
	// maxSSELineBytes 是 SSE 单行的上限：正常的事件行只有几 KB，一行几十 MB 只可能是上游出了问题。
	maxSSELineBytes = 16 << 20
)

// New 绑定 127.0.0.1:0（随机端口）并启动回环代理服务。
func New(db *store.DB, vault *secrets.Vault) (*Proxy, error) {
	if db == nil || vault == nil {
		return nil, errors.New("modelproxy: db and vault are required")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("modelproxy: listen loopback: %w", err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // 回环与直连上游不走系统代理
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	p := &Proxy{
		db:      db,
		vault:   vault,
		baseURL: "http://" + ln.Addr().String(),
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		runs: make(map[string]runState),
	}
	p.srv = &http.Server{Handler: p}
	p.wg.Go(func() { _ = p.srv.Serve(ln) })
	// 启动自检：上次运行被强行结束（断电、崩溃、被任务管理器结束）时留在 sending 的调用，结果已无从得知，
	// 只能记为 unknown，绝不重发。放在构造里，调用方想忘也忘不掉。
	recovered, err := p.RecoverUnknownCalls(context.Background())
	if err != nil {
		_ = p.Close(context.Background())
		return nil, fmt.Errorf("modelproxy: recover interrupted model calls: %w", err)
	}
	if recovered > 0 {
		log.Printf("modelproxy: %d model call(s) left sending by the previous run were marked unknown", recovered)
	}
	return p, nil
}

// RegisterRun 登记一次运行并返回应交给 pi-runner 的代理基础 URL（http://127.0.0.1:<port>/v1/<token>）。
func (p *Proxy) RegisterRun(g RunGuard) (string, error) {
	g.RunToken = strings.TrimSpace(g.RunToken)
	g.SessionID = strings.TrimSpace(g.SessionID)
	g.Provider = strings.TrimSpace(g.Provider)
	g.UpstreamBase = strings.TrimRight(strings.TrimSpace(g.UpstreamBase), "/")

	if !validToken(g.RunToken) || g.SessionID == "" || g.Provider == "" {
		return "", errors.New("modelproxy: valid RunToken, SessionID and Provider are required")
	}
	if g.MaxCostUSD < 0 || g.MaxSteps < 0 || g.MaxDuration < 0 {
		return "", errors.New("modelproxy: limits must not be negative")
	}
	u, err := url.Parse(g.UpstreamBase)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("modelproxy: invalid UpstreamBase %q", g.UpstreamBase)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return "", errors.New("modelproxy: proxy is closed")
	}
	if _, exists := p.runs[g.RunToken]; exists {
		return "", errors.New("modelproxy: run token already registered")
	}
	p.runs[g.RunToken] = runState{guard: g, startedAt: time.Now()}
	return p.baseURL + "/v1/" + g.RunToken, nil
}

// RevokeRun 吊销 run_token；之后该 token 的请求一律返回 401。
func (p *Proxy) RevokeRun(runToken string) {
	p.mu.Lock()
	delete(p.runs, strings.TrimSpace(runToken))
	p.mu.Unlock()
}

// Close 优雅停止代理并等待服务协程退出；可重复调用。
func (p *Proxy) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	clear(p.runs)
	p.mu.Unlock()

	err := p.srv.Shutdown(ctx)
	if err != nil {
		_ = p.srv.Close()
	}
	p.wg.Wait()
	return err
}

// ServeHTTP 解析 /v1/<run_token>/<rest> 并受控转发。
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	trimmed, ok := strings.CutPrefix(r.URL.EscapedPath(), "/v1/")
	if !ok {
		writeProxyError(w, http.StatusNotFound, "YUANJIAN_NOT_FOUND", "unknown proxy path")
		return
	}
	token, tail, hasTail := strings.Cut(trimmed, "/")
	if !validToken(token) {
		writeProxyError(w, http.StatusNotFound, "YUANJIAN_NOT_FOUND", "unknown proxy path")
		return
	}
	p.mu.RLock()
	run, active := p.runs[token]
	p.mu.RUnlock()
	if !active {
		writeProxyError(w, http.StatusUnauthorized, "YUANJIAN_INVALID_RUN_TOKEN", "invalid or revoked run token")
		return
	}
	rest := ""
	if hasTail {
		rest = "/" + tail
	}
	p.forward(w, r, run, rest)
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, run runState, rest string) {
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
		_ = r.Body.Close()
		if err != nil {
			writeProxyError(w, http.StatusBadRequest, "YUANJIAN_BAD_REQUEST", "failed to read request body")
			return
		}
		if len(body) > maxBodyBytes {
			writeProxyError(w, http.StatusRequestEntityTooLarge, "YUANJIAN_REQUEST_TOO_LARGE", "request body exceeds the proxy limit")
			return
		}
	}
	model := extractModel(body)

	// 事务内原子检查限额并落盘 sending；随后再发外部 HTTP 请求。
	callID, err := p.reserveCall(r.Context(), run, model)
	if err != nil {
		switch {
		case errors.Is(err, ErrLimitReached):
			writeProxyError(w, http.StatusTooManyRequests, "YUANJIAN_LIMIT_REACHED", "model usage limit reached")
		case errors.Is(err, ErrRunNotActive):
			writeProxyError(w, http.StatusForbidden, "YUANJIAN_RUN_NOT_ACTIVE", "run is not active")
		default:
			writeProxyError(w, http.StatusInternalServerError, "YUANJIAN_PROXY_ERROR", "failed to record model call")
		}
		return
	}

	apiKey, err := p.vault.Get(run.guard.Provider)
	if err != nil {
		p.markCallState(callID, callStateReleased)
		writeProxyError(w, http.StatusInternalServerError, "YUANJIAN_SECRET_MISSING", "provider key is not configured")
		return
	}

	target := run.guard.UpstreamBase + rest
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var wroteRequest atomic.Bool
	ctx := httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { wroteRequest.Store(true) },
	})
	upReq, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		p.markCallState(callID, callStateReleased)
		writeProxyError(w, http.StatusInternalServerError, "YUANJIAN_PROXY_ERROR", "failed to build upstream request")
		return
	}
	copyHeaders(upReq.Header, r.Header, true)
	injectUpstreamAuth(upReq.Header, run.guard.Provider, apiKey)
	apiKey = ""

	resp, err := p.client.Do(upReq)
	if err != nil {
		if wroteRequest.Load() {
			p.markCallState(callID, callStateUnknown)
		} else {
			p.markCallState(callID, callStateReleased)
		}
		writeProxyError(w, http.StatusBadGateway, "YUANJIAN_UPSTREAM_ERROR", "upstream request failed")
		return
	}
	defer resp.Body.Close()

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		copyHeaders(w.Header(), resp.Header, false)
		w.WriteHeader(resp.StatusCode)
		usage, streamErr := relaySSE(w, resp.Body)
		if streamErr != nil {
			p.markCallState(callID, callStateUnknown)
			return
		}
		p.settleCall(callID, model, usage)
		return
	}

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil || len(respBody) > maxBodyBytes {
		p.markCallState(callID, callStateUnknown)
		writeProxyError(w, http.StatusBadGateway, "YUANJIAN_UPSTREAM_ERROR", "upstream response interrupted")
		return
	}
	var usage tokenUsage
	mergeUsageBytes(respBody, &usage)
	p.settleCall(callID, model, usage)

	copyHeaders(w.Header(), resp.Header, false)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

var skipHopHeaders = map[string]bool{
	"Content-Length": true, "Connection": true, "Keep-Alive": true, "Proxy-Connection": true,
	"Proxy-Authenticate": true, "Proxy-Authorization": true, "Te": true, "Trailer": true,
	"Transfer-Encoding": true, "Upgrade": true,
}

func copyHeaders(dst, src http.Header, isRequest bool) {
	for k, vals := range src {
		ck := http.CanonicalHeaderKey(k)
		if skipHopHeaders[ck] {
			continue
		}
		if isRequest && (ck == "Host" || ck == "Accept-Encoding" || ck == "Authorization" || ck == "X-Api-Key" || ck == "X-Goog-Api-Key") {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func injectUpstreamAuth(h http.Header, provider, apiKey string) {
	h.Set("Authorization", "Bearer "+apiKey)
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic":
		h.Set("X-Api-Key", apiKey)
	case "google", "gemini":
		h.Set("X-Goog-Api-Key", apiKey)
	}
}

func validToken(tok string) bool {
	if tok == "" {
		return false
	}
	for i := range len(tok) {
		c := tok[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~') {
			return false
		}
	}
	return true
}

func extractModel(body []byte) string {
	var p struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &p) == nil {
		if m := strings.TrimSpace(p.Model); m != "" {
			return m
		}
	}
	return "unknown"
}

// relaySSE 逐行转发上游 SSE 并实时 flush，同时累积 data: JSON 中的 Token 用量。
// 单行超过 maxSSELineBytes 视为异常上游：停止转发并报错，由调用方记为 unknown。
func relaySSE(w http.ResponseWriter, body io.Reader) (tokenUsage, error) {
	var usage tokenUsage
	flusher, _ := w.(http.Flusher)
	reader := bufio.NewReader(body)
	var line []byte
	for {
		// ReadSlice 读到换行或缓冲区满为止：片段立刻转发，超长行不会被整段攒在内存里才发给客户端。
		fragment, err := reader.ReadSlice('\n')
		line = append(line, fragment...)
		if len(line) > maxSSELineBytes {
			return usage, fmt.Errorf("modelproxy: upstream SSE line exceeds %d bytes", maxSSELineBytes)
		}
		if len(fragment) > 0 {
			if _, werr := w.Write(fragment); werr != nil {
				return usage, werr
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if payload, ok := strings.CutPrefix(strings.TrimSpace(string(line)), "data:"); ok {
			if payload = strings.TrimSpace(payload); payload != "" && payload != "[DONE]" {
				mergeUsageBytes([]byte(payload), &usage)
			}
		}
		line = line[:0]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return usage, nil
			}
			return usage, err
		}
	}
}

// usageBlock 兼容 OpenAI / Anthropic / OpenAI Responses 三类常见响应结构。
type usageBlock struct {
	InputTokens        int64 `json:"input_tokens"`
	PromptTokens       int64 `json:"prompt_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	CompletionTokens   int64 `json:"completion_tokens"`
	CacheReadInput     int64 `json:"cache_read_input_tokens"`
	CachedTokens       int64 `json:"cached_tokens"`
	PromptTokenDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokenDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func mergeUsageBytes(raw []byte, dst *tokenUsage) {
	var env struct {
		Usage   *usageBlock `json:"usage"`
		Message *struct {
			Usage *usageBlock `json:"usage"`
		} `json:"message"`
		Response *struct {
			Usage *usageBlock `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return
	}
	applyUsage(env.Usage, dst)
	if env.Message != nil {
		applyUsage(env.Message.Usage, dst)
	}
	if env.Response != nil {
		applyUsage(env.Response.Usage, dst)
	}
}

func applyUsage(u *usageBlock, dst *tokenUsage) {
	if u == nil {
		return
	}
	if in := cmp.Or(u.InputTokens, u.PromptTokens); in > 0 {
		dst.InputTokens = in
	}
	if out := cmp.Or(u.OutputTokens, u.CompletionTokens); out > 0 {
		dst.OutputTokens = out
	}
	var detailCached int64
	if u.PromptTokenDetails != nil {
		detailCached = u.PromptTokenDetails.CachedTokens
	} else if u.InputTokenDetails != nil {
		detailCached = u.InputTokenDetails.CachedTokens
	}
	if c := cmp.Or(u.CacheReadInput, u.CachedTokens, detailCached); c > 0 {
		dst.CachedTokens = c
	}
}

// estimateCost 按极简前缀表保守估算美元消耗（仅用于轻量护栏，非精确账单）。
func estimateCost(model string, u tokenUsage) float64 {
	m := strings.ToLower(strings.TrimSpace(model))
	inRate, cachedRate, outRate := 3.0, 0.3, 15.0 // 默认按主流大模型保守估算
	switch {
	case strings.HasPrefix(m, "gpt"):
		inRate, cachedRate, outRate = 2.5, 1.25, 10.0
	case strings.HasPrefix(m, "gemini"):
		inRate, cachedRate, outRate = 1.25, 0.31, 10.0
	case strings.HasPrefix(m, "deepseek"):
		inRate, cachedRate, outRate = 0.27, 0.07, 1.1
	}
	cost := (float64(u.InputTokens)*inRate + float64(u.CachedTokens)*cachedRate + float64(u.OutputTokens)*outRate) / 1_000_000
	return max(0.0, cost)
}

func writeProxyError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}
