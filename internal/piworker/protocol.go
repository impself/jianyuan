// Package piworker 用 Go 托管 pi-runner 子进程：白名单环境启动、Windows Job Object 防僵尸、
// v=1 JSONL 双向帧路由与受控工具回调。
//
// 帧结构严格对齐 S1-04 的 pi-runner/src/protocol.ts（规格 03 第 2.3 节）；改协议时两边必须一起改。
package piworker

import (
	// encoding/json 只用来给公共签名提供 json.RawMessage（施工单规定的形状）；
	// 帧的编解码走 Go 1.27 的 encoding/json/v2。
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
)

// protocolVersion 对应 protocol.ts 的 PROTOCOL_VERSION，maxFrameBytes 对应 MAX_FRAME_BYTES。
const (
	protocolVersion = 1
	maxFrameBytes   = 4 << 20
)

// 线上协议取值，对应 protocol.ts 的 ModelApi。
const (
	APIAnthropic = "anthropic-messages"
	APIOpenAI    = "openai-completions"
)

// initFrame 对应 InitFrame。API 为空时省略，pi-runner 按 anthropic-messages 处理。
type initFrame struct {
	V             int      `json:"v"`
	Type          string   `json:"type"`
	ReqID         string   `json:"req_id"`
	SessionID     string   `json:"session_id"`
	PISessionFile string   `json:"pi_session_file"`
	Role          string   `json:"role"`
	Model         string   `json:"model"`
	API           string   `json:"api,omitempty"`
	ProxyURL      string   `json:"proxy_url"`
	AllowedTools  []string `json:"allowed_tools"`
	SystemPrompt  string   `json:"system_prompt"`
}

type promptFrame struct {
	V        int    `json:"v"`
	Type     string `json:"type"`
	ReqID    string `json:"req_id"`
	Text     string `json:"text"`
	MaxTurns int    `json:"max_turns"`
}

// toolResultFrame 对应 ToolResultFrame；ArtifactID 与 Truncated 只在结果过大转存后出现。
type toolResultFrame struct {
	V          int    `json:"v"`
	Type       string `json:"type"`
	CallID     string `json:"call_id"`
	OK         bool   `json:"ok"`
	Content    string `json:"content"`
	ArtifactID string `json:"artifact_id,omitempty"`
	Truncated  bool   `json:"truncated,omitzero"`
}

// controlFrame 是 cancel 与 shutdown 共用的形状。
type controlFrame struct {
	V     int    `json:"v"`
	Type  string `json:"type"`
	ReqID string `json:"req_id"`
}

// frame 是 pi-runner 发来的任一出站帧（protocol.ts 的 ServerFrame 联合），按 Type 取用对应字段。
// 它只用于解码，所以标签里不带省略选项；未知成员按 v2 默认忽略，协议加字段不会破坏旧代码。
type frame struct {
	V          int            `json:"v"`
	Type       string         `json:"type"`
	ReqID      *string        `json:"req_id"` // error 帧的 req_id 可以是 null
	PID        int            `json:"pid"`
	Delta      string         `json:"delta"`
	CallID     string         `json:"call_id"`
	Tool       string         `json:"tool"`
	Args       jsontext.Value `json:"args"`
	StopReason string         `json:"stop_reason"`
	Usage      *Usage         `json:"usage"`
	Code       string         `json:"code"`
	Message    string         `json:"message"`
}

// parseFrame 解析并校验一行出站帧；无法识别的帧是协议违规，调用方必须停止信任这条流。
func parseFrame(line []byte) (*frame, error) {
	var f frame
	// 模型输出里偶有孤立代理项之类的非法 UTF-8：按 v1 的做法替换成 U+FFFD，
	// 不让一个奇怪的字符把整条流判成协议违规。
	if err := jsonv2.Unmarshal(line, &f, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, fmt.Errorf("piworker: decode frame: %w", err)
	}
	if f.V != protocolVersion || f.Type == "" {
		return nil, fmt.Errorf("piworker: not a v=%d frame: %.200s", protocolVersion, line)
	}
	return &f, nil
}

// Usage 是一轮对话累计的 Token 用量，对应 protocol.ts 的 Usage。
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// ToolCall 是 pi-runner 交由 Go 校验并执行的一次工具调用。
type ToolCall struct {
	CallID string
	Tool   string
	Args   json.RawMessage
}

// EventType 是 RunnerEvent.Type 的取值：除 ToolResult 与 Exit 外，都与 pi-runner 的出站帧一一对应。
type EventType string

const (
	EventReady         EventType = "ready"
	EventTextDelta     EventType = "text_delta"
	EventThinkingDelta EventType = "thinking_delta"
	EventToolCall      EventType = "tool_call"
	EventToolResult    EventType = "tool_result" // Go 自己产生：一次工具调用的最终去向
	EventTurnEnd       EventType = "turn_end"
	EventError         EventType = "error"
	EventExit          EventType = "exit" // 进程已退出，一定是最后一个帧衍生事件
)

// RunnerEvent 是一次值得上报的状态变化；字段按 Type 取用，其余保持零值。
type RunnerEvent struct {
	Type       EventType
	ReqID      string
	PID        int       // Ready
	Delta      string    // TextDelta
	ToolCall   *ToolCall // ToolCall
	CallID     string    // ToolResult
	OK         bool      // ToolResult
	ArtifactID string    // ToolResult：过大结果转存后的 artifact_id
	Truncated  bool      // ToolResult
	Bytes      int       // ToolResult：工具原始返回的字节数
	StopReason string    // TurnEnd
	Usage      *Usage    // TurnEnd
	Code       string    // Error
	Message    string    // Error
	Err        error     // Exit：非 nil 表示 runner 异常退出
}

// TurnResult 是一轮 prompt 的最终结果。
type TurnResult struct {
	ReqID      string
	StopReason string
	Usage      Usage
}

// RunnerError 是 pi-runner 针对某轮返回的 error 帧，Code 与 protocol.ts 的 ErrorCode 一致。
type RunnerError struct {
	ReqID   string
	Code    string
	Message string
}

func (e *RunnerError) Error() string {
	return fmt.Sprintf("piworker: runner error %s (req %s): %s", e.Code, e.ReqID, e.Message)
}
