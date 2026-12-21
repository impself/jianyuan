// 模型用量的来路：逐行转发上游的流式响应（SSE）并从 data 行里读出 Token 用量，再把用量折算成保守的美元估算。
// 请求怎么转发、账本怎么记都不在本文件。

package modelproxy

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxSSELineBytes 是 SSE 单行的上限：正常的事件行只有几 KB，一行几十 MB 只可能是上游出了问题。
const maxSSELineBytes = 16 << 20

// tokenUsage 是一次模型调用的 Token 用量，由 relaySSE 与 mergeUsageBytes 从响应里读出。
type tokenUsage struct {
	InputTokens  int64
	CachedTokens int64
	OutputTokens int64
}

// relaySSE 逐行转发上游 SSE 并实时 flush，同时累积 data: JSON 中的 Token 用量并追踪显式结束哨兵。
// 单行超过 maxSSELineBytes 视为异常上游：停止转发并报错，由调用方记为 unknown。
func relaySSE(w http.ResponseWriter, body io.Reader) (tokenUsage, bool, error) {
	var usage tokenUsage
	var sawDone bool
	flusher, _ := w.(http.Flusher)
	reader := bufio.NewReader(body)
	var line []byte
	for {
		// ReadSlice 读到换行或缓冲区满为止：片段立刻转发，超长行不会被整段攒在内存里才发给客户端。
		fragment, err := reader.ReadSlice('\n')
		line = append(line, fragment...)
		if len(line) > maxSSELineBytes {
			return usage, sawDone, fmt.Errorf("modelproxy: upstream SSE line exceeds %d bytes", maxSSELineBytes)
		}
		if len(fragment) > 0 {
			if _, werr := w.Write(fragment); werr != nil {
				return usage, sawDone, werr
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		trimmedLine := strings.TrimSpace(string(line))
		if ev, ok := strings.CutPrefix(trimmedLine, "event:"); ok && strings.TrimSpace(ev) == "message_stop" {
			sawDone = true
		} else if payload, ok := strings.CutPrefix(trimmedLine, "data:"); ok {
			payload = strings.TrimSpace(payload)
			if payload == "[DONE]" {
				sawDone = true
			} else if payload != "" {
				if isMessageStopJSON([]byte(payload)) {
					sawDone = true
				}
				mergeUsageBytes([]byte(payload), &usage)
			}
		}
		line = line[:0]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return usage, sawDone, nil
			}
			return usage, sawDone, err
		}
	}
}

func isMessageStopJSON(raw []byte) bool {
	var env struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &env) == nil && env.Type == "message_stop"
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
