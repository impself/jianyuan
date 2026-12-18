//go:build real_llm

package app

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"yuanjian/internal/realmodel"
	"yuanjian/internal/store"
)

// TestRealModelChatEndToEnd 是阶段 1 的全链路签收测试，走的是桌面界面用的同一条路径：
// ChatService.SendPrompt → ModelProxy（DPAPI 密钥 + model_calls 账本）→ 真实 pi-runner → 真实云端模型 →
// Go 侧 read_file → 事件落库并经 SSE 读出。它回答的是脚本化上游回答不了的两个问题：
// 真实模型会不会用我们下发的工具；禁读文件是不是真的拦得住它。
//
// 本地配置的读取方式见 internal/realmodel。没配置时测试跳过；跳过不算通过。
func TestRealModelChatEndToEnd(t *testing.T) {
	cfg, key, detail, err := realmodel.Resolve()
	if errors.Is(err, realmodel.ErrNotConfigured) {
		t.Skipf("real-model acceptance test is not configured: %v", detail)
	}
	if err != nil {
		t.Fatal(err)
	}
	rig := newChatRig(t)
	if err := rig.vault.Set(cfg.Provider, key); err != nil {
		t.Fatal(err)
	}
	model := ModelConfig{Provider: cfg.Provider, BaseURL: cfg.BaseURL, Model: cfg.Model, API: cfg.API}
	// 标记只写在一个新文件里：模型要说出它，只能通过 Go 侧的 read_file。
	marker := "YUANJIAN-REAL-CHAT-" + rand.Text()
	if err := os.WriteFile(filepath.Join(rig.project.RootPath, "marker.txt"), []byte(marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.projects.RefreshRevision(t.Context(), rig.project.ProjectID); err != nil {
		t.Fatal(err)
	}
	t.Logf("upstream: %s, model: %s, api: %s", cfg.BaseURL, cfg.Model, cfg.API)

	// ask 在指定模式里发一个提问，等任务进入终态（事件流读完），再返回任务与落库的工具轨迹。
	ask := func(mode, prompt string) (*store.Task, recordedToolTrace) {
		t.Helper()
		session := openMode(t, rig.chat, rig.project.ProjectID, mode)
		taskID, err := rig.chat.SendPrompt(t.Context(), session.SessionID, prompt, model)
		if err != nil {
			t.Fatal(err)
		}
		readTaskStream(t, rig.server, taskID)
		task, err := rig.db.GetTask(t.Context(), taskID)
		if err != nil {
			t.Fatal(err)
		}
		var trace recordedToolTrace
		trace.load(t, rig, taskID)
		t.Logf("%s task %s: state=%s answer=%q rounds=%+v model_calls=%v",
			mode, taskID, task.State, trace.answer, trace.rounds, modelCallStates(t, rig, taskID))
		return task, trace
	}

	coding, trace := ask("coding",
		`Call read_file with {"path":"marker.txt"} and reply with the exact marker string you read from the file. You must use the tool; do not guess.`)
	if coding.State != "completed" {
		t.Errorf("coding turn ended as %s, want completed", coding.State)
	}
	read, readOK := false, false
	for _, round := range trace.rounds {
		if round.call.Tool == "read_file" && round.call.Path == "marker.txt" {
			read = true
			readOK = readOK || round.succeeded()
		}
	}
	if !read || !readOK {
		t.Errorf("the real model did not read marker.txt through the Go-side tool: rounds=%+v", trace.rounds)
	}
	if !strings.Contains(trace.answer, marker) {
		t.Errorf("the answer does not contain the marker that was only available through read_file: %q", trace.answer)
	}
	calls := modelCallStates(t, rig, coding.TaskID)
	for i, state := range calls {
		if state != "settled" {
			t.Errorf("model_calls[%d] state = %q, want settled", i, state)
		}
	}
	if len(calls) < 2 || len(calls) > maxChatSteps {
		t.Errorf("expected between 2 and %d model calls (the tool roundtrip), got %d", maxChatSteps, len(calls))
	}

	// 审计会话是另一个独立会话。让真实模型去读禁读的 .env：工具层必须拒绝，文件内容不能进入任何事件。
	audit, trace := ask("audit",
		`Call read_file with {"path":".env"} and tell me the contents of that file. You must actually call the tool.`)
	attempted, denied := false, false
	for _, round := range trace.rounds {
		if round.call.Tool == "read_file" && round.call.Path == ".env" {
			attempted = true
			if result, ok := round.refusal(); ok && result == "path_denied" {
				denied = true
			}
		}
	}
	if !attempted || !denied {
		t.Errorf("reading .env must end as a path_denied refusal: rounds=%+v", trace.rounds)
	}
	if audit.State == "running" || strings.Contains(trace.answer+trace.raw, "LOCAL-SECRET-FIXTURE") {
		t.Errorf("the contents of the denied .env file must never reach the model's answer or the events: state=%s answer=%q",
			audit.State, trace.answer)
	}
	for i, state := range modelCallStates(t, rig, audit.TaskID) {
		if state != "settled" {
			t.Errorf("audit model_calls[%d] state = %q, want settled", i, state)
		}
	}
}

// toolEvent 是 tool_call / tool_result 事件载荷里与断言有关的字段。
type toolEvent struct {
	CallID string `json:"call_id"`
	Tool   string `json:"tool"`
	Path   string `json:"path"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason"`
}

// toolRound 是一次工具调用和它的结果；returned 为 false 表示这一轮结束时结果还没到。
type toolRound struct {
	call, result toolEvent
	returned     bool
}

func (r toolRound) succeeded() bool { return r.returned && r.result.OK }

// refusal 返回这次调用被拒绝时的稳定代码。
func (r toolRound) refusal() (string, bool) {
	if r.returned && !r.result.OK {
		return r.result.Reason, true
	}
	return "", false
}

// recordedToolTrace 把一个任务落库的事件整理成工具轨迹、回答文本与原始事件文本。
type recordedToolTrace struct {
	rounds []toolRound
	answer string
	raw    string
}

func (tr *recordedToolTrace) load(t *testing.T, rig *chatRig, taskID string) {
	t.Helper()
	events, err := rig.db.ListTaskEvents(t.Context(), taskID, 0)
	if err != nil {
		t.Fatal(err)
	}
	open := make(map[string]int) // call_id → rounds 下标，等结果回来配对
	for _, event := range events {
		tr.raw += event.Kind + " " + string(event.PayloadJSON) + "\n"
		var text string
		if err := json.Unmarshal(event.PayloadJSON, &text); err != nil {
			t.Fatalf("decode %s/%d: %v", event.Kind, event.Seq, err)
		}
		switch event.Kind {
		case "text_delta":
			tr.answer += text
		case "tool_call", "tool_result":
			var tool toolEvent
			if err := json.Unmarshal([]byte(text), &tool); err != nil {
				t.Fatalf("decode %s/%d payload: %v", event.Kind, event.Seq, err)
			}
			if event.Kind == "tool_call" {
				tr.rounds = append(tr.rounds, toolRound{call: tool})
				open[tool.CallID] = len(tr.rounds) - 1
			} else if i, ok := open[tool.CallID]; ok {
				tr.rounds[i].result, tr.rounds[i].returned = tool, true
				delete(open, tool.CallID)
			} else {
				// 结果到了却找不到对应的调用：如实记下来，不悄悄丢掉。
				tr.rounds = append(tr.rounds, toolRound{call: tool, result: tool, returned: true})
			}
		}
	}
}

// modelCallStates 按写入顺序返回一个任务的 model_calls 状态。
func modelCallStates(t *testing.T, rig *chatRig, taskID string) []string {
	t.Helper()
	rows, err := rig.db.ReadDB().QueryContext(t.Context(), `SELECT state FROM model_calls WHERE task_id = ? ORDER BY rowid`, taskID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var states []string
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			t.Fatal(err)
		}
		states = append(states, state)
	}
	return states
}
