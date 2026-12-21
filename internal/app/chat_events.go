// 界面看到的事件：工具调用的摘要、工具结果与拒绝代码的编码，以及把调用与结果对上号的 toolJournal。
// 这里写给界面的文字里不含本机路径：拒绝原因只有稳定的代码。

package app

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"yuanjian/internal/piworker"
)

// toolJournal 把一轮回答里的工具调用与结果对上号，让界面拿到的事件齐全：
//   - 调用到达时记下它的摘要，结果到达时据此补上工具名；
//   - 工具被拒时记下拒绝代码，按“工具 + 参数”排队，与之后到达的失败结果一一对应——
//     模型常把同一个被拒的读取原样再试一次，原因必须跟着顺序走。
//
// 读 stdout 的协程与各个工具协程会同时调用它，所以自带一把锁。
type toolJournal struct {
	mu       sync.Mutex
	calls    map[string]toolCallMeta // 调用编号 → 调用摘要，结果到达时取走
	failures map[string][]string     // 工具与参数 → 排队中的拒绝代码
}

func newToolJournal() *toolJournal {
	return &toolJournal{calls: map[string]toolCallMeta{}, failures: map[string][]string{}}
}

// observeTools 包住真正执行工具的 handler：调用被拒时记下拒绝代码，返回值原样透传。
func (j *toolJournal) observeTools(handler piworker.ToolHandler) piworker.ToolHandler {
	return func(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
		out, err := handler(ctx, tool, raw)
		if err != nil {
			refusal, ok := errors.AsType[*toolRefusal](err)
			if !ok {
				refusal = errToolUnavailable
			}
			j.mu.Lock()
			key := toolFailureKey(tool, raw)
			j.failures[key] = append(j.failures[key], refusal.code)
			j.mu.Unlock()
		}
		return out, err
	}
}

// observeRunner 把 runner 的事件翻译给界面：文字照发；调用带上摘要，结果带上工具名与拒绝代码。
func (j *toolJournal) observeRunner(emit func(chatEvent)) piworker.EventSink {
	return func(ev piworker.RunnerEvent) {
		switch ev.Type {
		case piworker.EventTextDelta:
			emit(chatEvent{"text_delta", ev.Delta})
		case piworker.EventThinkingDelta:
			emit(chatEvent{"thinking_delta", ev.Delta})
		case piworker.EventToolCall:
			if ev.ToolCall != nil {
				emit(chatEvent{"tool_call", j.called(ev.ToolCall).encodeCall()})
			}
		case piworker.EventToolResult:
			tool, reason := j.resulted(ev.CallID, ev.OK)
			emit(chatEvent{"tool_result", encodeToolResult(ev, tool, reason)})
		}
	}
}

// called 记下一个到达的调用并返回它的摘要。
func (j *toolJournal) called(call *piworker.ToolCall) toolCallMeta {
	meta := summarizeToolCall(call)
	j.mu.Lock()
	j.calls[call.CallID] = meta
	j.mu.Unlock()
	return meta
}

// resulted 取走一个调用的摘要，返回它的工具名；调用失败（ok 为假）时再返回排队中的拒绝代码。
func (j *toolJournal) resulted(callID string, ok bool) (tool, reason string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	meta := j.calls[callID]
	delete(j.calls, callID)
	if !ok {
		key := toolFailureKey(meta.Tool, meta.rawArgs)
		if queue := j.failures[key]; len(queue) > 0 {
			reason, j.failures[key] = queue[0], queue[1:]
		}
	}
	return meta.Tool, reason
}

type toolCallMeta struct {
	CallID    string `json:"call_id"`
	Tool      string `json:"tool"`
	Path      string `json:"path,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	rawArgs   json.RawMessage
}

// summarizeToolCall 取出调用里给界面看的字段：工具名、路径与行号。参数不合这个形状时这些字段留空。
func summarizeToolCall(call *piworker.ToolCall) toolCallMeta {
	meta := toolCallMeta{CallID: call.CallID, Tool: call.Tool, rawArgs: call.Args}
	var args toolArgs
	if json.Unmarshal(call.Args, &args) == nil {
		meta.Path, meta.StartLine, meta.EndLine = args.Path, args.StartLine, args.EndLine
	}
	return meta
}

func (m toolCallMeta) encodeCall() string {
	raw, err := json.Marshal(m)
	if err != nil {
		return m.Tool
	}
	return string(raw)
}

func encodeToolResult(ev piworker.RunnerEvent, tool, reason string) string {
	raw, err := json.Marshal(struct {
		CallID    string `json:"call_id"`
		Tool      string `json:"tool,omitempty"`
		OK        bool   `json:"ok"`
		Bytes     int    `json:"bytes"`
		Truncated bool   `json:"truncated,omitempty"`
		Reason    string `json:"reason,omitempty"`
	}{
		CallID:    ev.CallID,
		Tool:      tool,
		OK:        ev.OK,
		Bytes:     ev.Bytes,
		Truncated: ev.Truncated,
		Reason:    reason,
	})
	if err != nil {
		return tool
	}
	return string(raw)
}

func toolFailureKey(tool string, raw json.RawMessage) string {
	return tool + "\x00" + string(raw)
}
