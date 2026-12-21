package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"yuanjian/internal/analyzer"
)

func TestStaticGraphToolsRoundTrip(t *testing.T) {
	rig := newChatRig(t)
	rig.chat.runtime.StaticGraphTools = true
	for name, source := range map[string]string{
		"main.go": "package main\nfunc main() { helper() }\n",
		"lib.go":  "package main\nfunc helper() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(rig.project.RootPath, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rig.projects.RefreshRevision(t.Context(), rig.project.ProjectID); err != nil {
		t.Fatal(err)
	}
	tools := []struct {
		name, args, required, result string
	}{
		{"find_symbol", `{"query":"helper"}`, "query", `"symbol_ref":"lib.go::helper"`},
		{"get_callees", `{"symbol_ref":"main.go::main","max_depth":1}`, "symbol_ref", `"callee_ref":"lib.go::helper"`},
		{"get_callers", `{"symbol_ref":"lib.go::helper"}`, "symbol_ref", `"caller_ref":"main.go::main"`},
	}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step := int(calls.Add(1)) - 1
		type toolSchema struct {
			Function struct {
				Name, Description string
				Parameters        struct{ Required []string }
			}
		}
		var request struct {
			Tools    []toolSchema
			Messages []struct {
				Role       string
				ToolCallID string `json:"tool_call_id"`
				Content    json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if step == 0 {
			if len(request.Tools) != 5 {
				t.Errorf("advertised tools: want 5, got %d", len(request.Tools))
			}
			for _, tool := range tools {
				if !slices.ContainsFunc(request.Tools, func(candidate toolSchema) bool {
					fn := candidate.Function
					return fn.Name == tool.name && fn.Description != "" && slices.Equal(fn.Parameters.Required, []string{tool.required})
				}) {
					t.Errorf("missing schema for %s", tool.name)
				}
			}
		}
		if step > 0 && step <= len(tools) {
			previous := tools[step-1]
			found := false
			for _, msg := range request.Messages {
				if msg.Role == "tool" && msg.ToolCallID == previous.name {
					var content string
					if err := json.Unmarshal(msg.Content, &content); err != nil {
						t.Error(err)
					}
					found = strings.Contains(content, previous.result)
					break
				}
			}
			if !found {
				t.Errorf("missing result from %s", previous.name)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if step < len(tools) {
			tool := tools[step]
			openaiChunk(w, toolCallDelta(tool.name, tool.name, tool.args), "null")
			openaiChunk(w, `{}`, `"tool_calls"`)
		} else {
			openaiChunk(w, `{"role":"assistant","content":"graph checked"}`, "null")
			openaiChunk(w, `{}`, `"stop"`)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)
	session := openMode(t, rig.chat, rig.project.ProjectID, "audit")
	taskID, err := rig.chat.SendPrompt(t.Context(), session.SessionID, "查找 helper 的调用关系", rig.model(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	stream := readTaskStream(t, rig.server, taskID)
	for _, tool := range tools {
		if !strings.Contains(stream, tool.name) {
			t.Errorf("missing SSE event for %s: %s", tool.name, stream)
		}
	}
	settled := dbCount(t, rig.db, "SELECT COUNT(*) FROM model_calls WHERE state = 'settled'")
	hits := calls.Load()
	if hits != 4 || settled != 4 || !strings.Contains(stream, `"payload":"graph checked"`) {
		t.Fatalf("requests=%d settled=%d SSE=%s", hits, settled, stream)
	}
	task, err := rig.db.GetTask(t.Context(), taskID)
	if err != nil || task.State != "completed" {
		t.Fatalf("task: %+v (%v)", task, err)
	}
	items, err := analyzer.FindSymbols(t.Context(), rig.db, task.RevisionID, "lib.go::helper", 1)
	if err != nil || len(items) != 1 || items[0].EntryDistance != 1 {
		t.Fatalf("real SQLite graph: %+v (%v)", items, err)
	}
	t.Logf("Pi tool round trips=%d, local HTTP requests=%d, model_calls settled=%d, task=%s", len(tools), hits, settled, task.State)
}
