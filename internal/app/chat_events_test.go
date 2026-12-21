package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"yuanjian/internal/piworker"
)

func TestToolJournalPairsRefusalsWithFailedResults(t *testing.T) {
	journal := newToolJournal()
	// 同一个读取被拒三次：两次有登记的原因，第三次没有登记，应当按 unavailable 处理。
	refusals := []*toolRefusal{
		{code: "path_denied", cause: errors.New("first")},
		{code: "revision_mismatch", cause: errors.New("second")},
	}
	tools := journal.observeTools(func(_ context.Context, _ string, _ json.RawMessage) (string, error) {
		if len(refusals) == 0 {
			return "", errors.New("unregistered failure")
		}
		return "", refusals[0]
	})
	readArgs := json.RawMessage(`{"path":"src/main.go","start_line":1}`)
	for range 3 {
		if _, err := tools(context.Background(), "read_file", readArgs); err == nil {
			t.Fatal("expected the tool call to be refused")
		}
		if len(refusals) > 0 {
			refusals = refusals[1:]
		}
	}

	var got []chatEvent
	sink := journal.observeRunner(func(ev chatEvent) { got = append(got, ev) })
	sink(piworker.RunnerEvent{Type: piworker.EventTextDelta, Delta: "你好"})
	for _, call := range []*piworker.ToolCall{
		{CallID: "c1", Tool: "read_file", Args: readArgs},
		{CallID: "c2", Tool: "read_file", Args: readArgs},
		{CallID: "c3", Tool: "read_file", Args: readArgs},
		{CallID: "c4", Tool: "list_dir", Args: json.RawMessage(`{"path":"."}`)},
	} {
		sink(piworker.RunnerEvent{Type: piworker.EventToolCall, ToolCall: call})
	}
	sink(piworker.RunnerEvent{Type: piworker.EventToolCall}) // 没带调用详情的事件：不产生界面事件
	// 结果乱序到达，另有一个不认识的调用编号。
	for _, callID := range []string{"c4", "c3", "c2", "c1", "c9"} {
		sink(piworker.RunnerEvent{Type: piworker.EventToolResult, CallID: callID, OK: false})
	}

	want := []chatEvent{
		{"text_delta", "你好"},
		{"tool_call", `{"call_id":"c1","tool":"read_file","path":"src/main.go","start_line":1}`},
		{"tool_call", `{"call_id":"c2","tool":"read_file","path":"src/main.go","start_line":1}`},
		{"tool_call", `{"call_id":"c3","tool":"read_file","path":"src/main.go","start_line":1}`},
		{"tool_call", `{"call_id":"c4","tool":"list_dir","path":"."}`},
		// list_dir 的失败不会领走 read_file 的原因。
		{"tool_result", `{"call_id":"c4","tool":"list_dir","ok":false,"bytes":0}`},
		// 同一个读取的几次失败按发生的先后领走原因，跟着结果到达的先后走。
		{"tool_result", `{"call_id":"c3","tool":"read_file","ok":false,"bytes":0,"reason":"path_denied"}`},
		{"tool_result", `{"call_id":"c2","tool":"read_file","ok":false,"bytes":0,"reason":"revision_mismatch"}`},
		{"tool_result", `{"call_id":"c1","tool":"read_file","ok":false,"bytes":0,"reason":"unavailable"}`},
		// 不认识的调用编号：连工具名都没有，也没有原因。
		{"tool_result", `{"call_id":"c9","ok":false,"bytes":0}`},
	}
	if !slices.Equal(got, want) {
		t.Errorf("events\n got: %v\nwant: %v", got, want)
	}
}

func TestAppendChatEventCoalescesAdjacentDeltasOnly(t *testing.T) {
	var pending []chatEvent
	inputs := []chatEvent{
		{"thinking_delta", "先看"},
		{"thinking_delta", "权限"},
		{"text_delta", "结论"},
		{"text_delta", "如下"},
		{"tool_call", `{"call_id":"c1","tool":"read_file"}`},
		{"tool_call", `{"call_id":"c2","tool":"read_file"}`},
		{"thinking_delta", "再看"},
		{"thinking_delta", "边界"},
	}
	for _, ev := range inputs {
		pending = appendChatEvent(pending, ev)
	}
	want := []chatEvent{
		{"thinking_delta", "先看权限"},
		{"text_delta", "结论如下"},
		{"tool_call", `{"call_id":"c1","tool":"read_file"}`},
		{"tool_call", `{"call_id":"c2","tool":"read_file"}`},
		{"thinking_delta", "再看边界"},
	}
	if !slices.Equal(pending, want) {
		t.Fatalf("coalesced events\n got: %v\nwant: %v", pending, want)
	}
}

func TestChatRunCoalescesThinkingDeltaBurst(t *testing.T) {
	if chatRunTimeout != 10*time.Minute {
		t.Fatalf("chatRunTimeout = %s, want 10m0s", chatRunTimeout)
	}
	rig := newChatRig(t)
	ctx := t.Context()
	const chunks = 20
	var want strings.Builder
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := range chunks {
			part := fmt.Sprintf("t%02d ", i)
			want.WriteString(part)
			openaiChunk(w, fmt.Sprintf(`{"role":"assistant","reasoning_content":%q}`, part), "null")
			flusher.Flush()
			time.Sleep(2 * time.Millisecond)
		}
		openaiChunk(w, `{"role":"assistant","content":"done"}`, "null")
		openaiChunk(w, `{}`, `"stop"`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	session := openMode(t, rig.chat, rig.project.ProjectID, "audit")
	taskID, err := rig.chat.SendPrompt(ctx, session.SessionID, "think deeply", rig.model(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	readTaskStream(t, rig.server, taskID)

	events, err := rig.db.ListTaskEvents(ctx, taskID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var thinkRows int
	var got strings.Builder
	for _, ev := range events {
		if ev.Kind == "thinking_delta" {
			thinkRows++
			var text string
			if err := json.Unmarshal(ev.PayloadJSON, &text); err != nil {
				t.Fatal(err)
			}
			got.WriteString(text)
		}
	}
	if thinkRows == 0 || thinkRows >= chunks {
		t.Fatalf("thinking_delta rows = %d, want between 1 and %d (coalesced)", thinkRows, chunks-1)
	}
	if got.String() != want.String() {
		t.Fatalf("joined thinking = %q, want %q", got.String(), want.String())
	}
	t.Logf("coalesced %d thinking chunks into %d task_events row(s)", chunks, thinkRows)
}
