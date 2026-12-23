package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yuanjian/internal/modelproxy"
	"yuanjian/internal/piworker"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func openAppDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db, dir
}

func projectFixture(t *testing.T, db *store.DB) (*ProjectService, *store.Project) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "中文 项目")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"hello.txt": "WORKSPACE-FILE-CONTENT\n", ".env": "LOCAL-SECRET-FIXTURE\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	projects := NewProjectService(db)
	project, err := projects.OpenProject(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	return projects, project
}

func dbCount(t *testing.T, db *store.DB, query string) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(t.Context(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func openMode(t *testing.T, chat *ChatService, projectID, mode string) *store.Session {
	t.Helper()
	session, err := chat.OpenModeSession(t.Context(), projectID, mode)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

const testProviderKey = "local-http-test-key"

// chatRig 是一轮对话测试需要的全套后端：数据目录、样例项目、存了测试 Key 的密钥库、代理、对话服务与事件服务。
type chatRig struct {
	db       *store.DB
	vault    *secrets.Vault
	proxy    *modelproxy.Proxy
	chat     *ChatService
	server   *EventServer
	dataDir  string
	projects *ProjectService
	project  *store.Project
}

func newChatRig(t *testing.T) *chatRig {
	t.Helper()
	db, dataDir := openAppDB(t)
	projects, project := projectFixture(t, db)
	if _, err := projects.RefreshRevision(t.Context(), project.ProjectID); err != nil {
		t.Fatal(err)
	}
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Set("local-test", testProviderKey); err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := proxy.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := filepath.Abs("../../pi-runner/dist/index.js")
	if err != nil {
		t.Fatal(err)
	}
	chat := NewChatService(db, vault, proxy, ChatRuntime{NodePath: node, RunnerPath: runner, DataDir: dataDir})
	t.Cleanup(chat.Close)
	server, err := ListenEvents(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	return &chatRig{db: db, vault: vault, proxy: proxy, chat: chat, server: server, dataDir: dataDir, projects: projects, project: project}
}

// model 是指向本机脚本化上游（OpenAI 兼容接口）的模型配置。
func (r *chatRig) model(upstreamURL string) ModelConfig {
	return ModelConfig{Provider: "local-test", BaseURL: upstreamURL + "/v1", Model: "test-model", API: piworker.APIOpenAI}
}

// readTaskStream 读完一个任务的事件流（任务进入终态后服务端关连接），返回原始 SSE 文本。
func readTaskStream(t *testing.T, server *EventServer, taskID string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/events?task_id="+taskID, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Yuanjian-Token", server.Token)
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("stream of %s: %s %q (%v)", taskID, resp.Status, body, err)
	}
	return string(body)
}

// openaiChunk 是脚本化上游回放的 OpenAI 流式片段：先流出文字，再按需发起一次工具调用。
func openaiChunk(w io.Writer, delta, finish string) {
	fmt.Fprintf(w, "data: {\"id\":\"test\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%s}]}\n\n", delta, finish)
}

func toolCallDelta(id, name, args string) string {
	return fmt.Sprintf(`{"role":"assistant","tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}`, id, name, args)
}

func TestProjectAndModeSessions(t *testing.T) {
	db, dataDir := openAppDB(t)
	projects, project := projectFixture(t, db)
	ctx := t.Context()
	entries, err := os.ReadDir(project.RootPath)
	if err != nil || project.IsGitRepo || len(entries) != 2 {
		t.Fatalf("ordinary directory changed: entries=%v git=%v err=%v", entries, project.IsGitRepo, err)
	}
	reopened, err := projects.OpenProject(ctx, project.RootPath)
	if err != nil || reopened.ProjectID != project.ProjectID {
		t.Fatalf("OpenProject again: %v, %v", reopened, err)
	}
	if recent, err := projects.ListRecent(ctx); err != nil || len(recent) != 1 || recent[0].ProjectID != project.ProjectID {
		t.Fatalf("ListRecent: %v, %v", recent, err)
	}
	if err := projects.UpdateScope(ctx, project.ProjectID, []string{".."}, nil); err == nil {
		t.Fatal("accepted an invalid allowed_paths rule")
	}
	if err := projects.UpdateScope(ctx, project.ProjectID, []string{"hello.txt", "missing"}, nil); err != nil {
		t.Fatal(err)
	}
	revision, err := projects.RefreshRevision(ctx, project.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.VerifyArtifact(ctx, revision.ManifestArtID); err != nil {
		t.Fatal(err)
	}

	chat := NewChatService(db, nil, nil, ChatRuntime{DataDir: dataDir})
	for range 5 {
		for _, mode := range []string{"coding", "audit"} {
			session := openMode(t, chat, project.ProjectID, mode)
			if err := chat.SaveDraft(ctx, session.SessionID, mode+" 草稿"); err != nil {
				t.Fatal(err)
			}
		}
	}
	chat.Close()
	chat = NewChatService(db, nil, nil, ChatRuntime{DataDir: dataDir})
	defer chat.Close()
	coding, audit := openMode(t, chat, project.ProjectID, "coding"), openMode(t, chat, project.ProjectID, "audit")
	if coding.PISessionPath == audit.PISessionPath || coding.DraftText != "coding 草稿" || audit.DraftText != "audit 草稿" ||
		coding.RevisionID != revision.RevisionID || audit.RevisionID != revision.RevisionID {
		t.Fatalf("independent session state: coding=%+v audit=%+v", coding, audit)
	}
	if n := dbCount(t, db, "SELECT COUNT(*) FROM sessions"); n != 2 {
		t.Errorf("want two sessions, got %d", n)
	}
	if n := dbCount(t, db, "SELECT COUNT(*) FROM model_calls"); n != 0 {
		t.Errorf("switching modes created %d model calls", n)
	}
	files, err := revisionFiles(ctx, db, revision.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	tools := chat.workspaceTools(project.ProjectID, files, "")
	if _, err := tools(ctx, "read_file", []byte(`{"path":".env"}`)); !refusedWith(err, "path_denied") {
		t.Errorf("read_file must deny .env, got %v", err)
	}
	outsideArgs, err := json.Marshal(map[string]string{"path": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"read_file", "list_dir"} {
		if content, err := tools(ctx, tool, outsideArgs); content != "" || !refusedWith(err, "path_denied") {
			t.Errorf("%s outside workspace = (%q, %v), want only the stable denial", tool, content, err)
		}
	}
	if content, err := tools(ctx, "list_dir", []byte(`{"path":"missing"}`)); content != "" || !refusedWith(err, "not_found") {
		t.Errorf("list missing directory = (%q, %v), want only the stable not-found refusal", content, err)
	}
	if _, err := tools(ctx, "read_file", []byte(`{"path":"."}`)); !refusedWith(err, "not_a_file") {
		t.Errorf("read_file on a directory = %v, want the stable not-a-file refusal", err)
	}
	if _, err := tools(ctx, "read_file", []byte(`{"path":"hello.txt","offset":0}`)); !refusedWith(err, "bad_arguments") {
		t.Errorf("read_file with an unknown argument = %v, want the stable bad-arguments refusal", err)
	}
	if _, err := tools(ctx, "grep", []byte(`{"path":"."}`)); !refusedWith(err, "unavailable") {
		t.Errorf("an unavailable tool = %v, want the stable unavailable refusal", err)
	}
	if list, err := tools(ctx, "list_dir", []byte(`{"path":"."}`)); err != nil ||
		!strings.Contains(list, "hello.txt") || strings.Contains(list, ".env") {
		t.Errorf("list_dir: %s (%v)", list, err)
	}
	if err := os.WriteFile(filepath.Join(project.RootPath, "hello.txt"), []byte("new contents\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tools(ctx, "read_file", []byte(`{"path":"hello.txt"}`)); !refusedWith(err, "revision_mismatch") {
		t.Errorf("a changed file must not be returned as part of the locked revision: %v", err)
	}
}

// refusedWith 报告 err 是否是一次代码为 code 的稳定拒绝，且文字恰好是对应的原因（不多带本机信息）。
func refusedWith(err error, code string) bool {
	r, ok := errors.AsType[*toolRefusal](err)
	if !ok || r.code != code {
		return false
	}
	for _, known := range toolRefusals {
		if known.code == code {
			return r.cause == known.cause
		}
	}
	return code == "bad_arguments" && r == errBadToolArguments || code == "unavailable" && r == errToolUnavailable
}

func TestChatFailureCodesReachSSE(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("startup failure should not reach the upstream")
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	for _, code := range []string{"revision_read_failed", "proxy_register_failed", "runner_start_failed"} {
		t.Run(code, func(t *testing.T) {
			ctx := t.Context()
			rig := newChatRig(t)
			db, chat := rig.db, rig.chat
			session := openMode(t, chat, rig.project.ProjectID, "coding")
			switch code {
			case "revision_read_failed":
				revision, err := db.GetRevision(ctx, session.RevisionID)
				if err != nil {
					t.Fatal(err)
				}
				manifest, err := db.GetArtifact(ctx, revision.ManifestArtID)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(rig.dataDir, "artifacts", filepath.FromSlash(manifest.StoragePath))); err != nil {
					t.Fatal(err)
				}
			case "proxy_register_failed":
				if err := rig.proxy.Close(ctx); err != nil {
					t.Fatal(err)
				}
			case "runner_start_failed":
				chat.runtime.NodePath = filepath.Join(rig.dataDir, "unavailable-node.exe")
			}
			id, err := chat.SendPrompt(ctx, session.SessionID, "check project", rig.model(upstream.URL))
			if err != nil {
				t.Fatal(err)
			}
			body := readTaskStream(t, rig.server, id)
			if !strings.Contains(body, `"kind":"error","payload":"`+code+`"`) || strings.Contains(body, "unavailable-node.exe") {
				t.Fatalf("failure stream = %q, want code %q without system details", body, code)
			}
			task, err := db.GetTask(ctx, id)
			if err != nil || task.State != "failed" || dbCount(t, db, "SELECT COUNT(*) FROM model_calls") != 0 {
				t.Fatalf("failed setup did not persist a failed task with zero model calls: %v (%v)", task, err)
			}
			t.Logf("SSE and SQLite recorded %s with zero model calls", code)
		})
	}
}

func TestChatEventStream(t *testing.T) {
	rig := newChatRig(t)
	db, chat, server, project := rig.db, rig.chat, rig.server, rig.project
	settings := NewSettingsService(db, rig.vault, rig.dataDir)
	if providers, err := settings.ListProviders(); err != nil || !slices.Equal(providers, []string{"local-test"}) {
		t.Fatalf("providers: %v (%v)", providers, err)
	}
	const key = testProviderKey
	outsideArgs, err := json.Marshal(map[string]string{"path": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	release := make(chan struct{})
	// 每个挂起的请求各投递一个信号：请求到达上游、上游看到客户端断开。
	inFlight := make(chan struct{}, 2)
	disconnected := make(chan struct{}, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Authorization") != "Bearer "+key || r.URL.Path != "/v1/chat/completions" {
			t.Error("proxy must forward the request on the configured protocol and attach the vault key")
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch hits.Add(1) {
		case 1:
			var request struct {
				Tools []struct {
					Function struct {
						Name       string `json:"name"`
						Parameters struct {
							Properties map[string]struct {
								Type        string `json:"type"`
								Description string `json:"description"`
							} `json:"properties"`
							Required []string `json:"required"`
						} `json:"parameters"`
					} `json:"function"`
				} `json:"tools"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Error(err)
			}
			if len(request.Tools) != 2 {
				t.Errorf("expected two workspace tools, got %d", len(request.Tools))
			}
			for _, tool := range request.Tools {
				fields := tool.Function.Parameters.Properties
				if path := fields["path"]; path.Type != "string" || path.Description == "" || !slices.Equal(tool.Function.Parameters.Required, []string{"path"}) {
					t.Errorf("tool %s must tell the model that path is required", tool.Function.Name)
				}
				if tool.Function.Name == "read_file" && (fields["start_line"].Type != "integer" || fields["end_line"].Type != "integer" || len(fields) != 3) {
					t.Error("read_file must describe both optional line numbers")
				}
				if tool.Function.Name == "list_dir" && len(fields) != 1 {
					t.Error("list_dir must advertise only path")
				}
			}
			openaiChunk(w, `{"role":"assistant","content":"checking"}`, "null")
			openaiChunk(w, toolCallDelta("tc_1", "read_file", `{"path":"hello.txt"}`), "null")
			openaiChunk(w, `{}`, `"tool_calls"`)
		case 2:
			if !strings.Contains(string(body), "WORKSPACE-FILE-CONTENT") {
				t.Error("the second request did not carry the workspace file contents")
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			openaiChunk(w, `{"role":"assistant","content":"answer"}`, "null")
			openaiChunk(w, `{}`, `"stop"`)
		case 3:
			openaiChunk(w, toolCallDelta("tc_denied", "list_dir", string(outsideArgs)), "null")
			openaiChunk(w, `{}`, `"tool_calls"`)
		case 4:
			var request struct {
				Messages []struct {
					Role       string          `json:"role"`
					ToolCallID string          `json:"tool_call_id"`
					Content    json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Error("cannot decode upstream tool messages")
			}
			var denied string
			for _, message := range request.Messages {
				if message.Role == "tool" && message.ToolCallID == "tc_denied" {
					if err := json.Unmarshal(message.Content, &denied); err != nil {
						t.Error("cannot decode the denied tool result")
					}
					break
				}
			}
			if denied != "tool failed: "+workspace.ErrPathDenied.Error() {
				t.Error("the denied tool result must contain only the stable reason")
			}
			openaiChunk(w, `{"role":"assistant","content":"denied"}`, "null")
			openaiChunk(w, `{}`, `"stop"`)
		case 5, 6:
			openaiChunk(w, `{"role":"assistant","content":"waiting"}`, "null")
			w.(http.Flusher).Flush()
			inFlight <- struct{}{}
			<-r.Context().Done()
			disconnected <- struct{}{}
			return
		default:
			t.Error("unexpected model request")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)
	session := openMode(t, chat, project.ProjectID, "coding")
	model := rig.model(upstream.URL)
	taskID, err := chat.SendPrompt(t.Context(), session.SessionID, "read hello.txt", model)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := server.URL + "/api/events?task_id=" + taskID
	// 与 readTaskStream 一致：首轮需覆盖 Windows 冷启动加载 pi-runner（piworker 启动预算为 45s）。
	client := &http.Client{Timeout: 2 * time.Minute}
	get := func(token, after string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+after, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("X-Yuanjian-Token", token)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		return res
	}
	for _, invalid := range []string{"", "wrong"} {
		if res := get(invalid, ""); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("invalid token: HTTP %d, want 401", res.StatusCode)
		}
	}
	if res := get(server.Token, "&after_seq=-1"); res.StatusCode != http.StatusBadRequest {
		t.Errorf("invalid cursor: HTTP %d, want 400", res.StatusCode)
	}
	stream := get(server.Token, "&after_seq=1")
	if stream.StatusCode != http.StatusOK || stream.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream response: %s %v", stream.Status, stream.Header)
	}
	wantFirst := fmt.Sprintf("id: 2\nevent: task_event\ndata: {\"task_id\":%q,\"seq\":2,\"kind\":\"text_delta\",\"payload\":\"checking\"}\n\n", taskID)
	first := make([]byte, len(wantFirst))
	if n, err := io.ReadFull(stream.Body, first); err != nil || string(first) != wantFirst {
		persisted, readErr := db.ListTaskEvents(t.Context(), taskID, 0)
		t.Fatalf("live first event: %q (%v); upstream=%d, model_calls=%d, saved events=%d (%v)",
			first[:n], err, hits.Load(), dbCount(t, db, "SELECT COUNT(*) FROM model_calls"), len(persisted), readErr)
	}
	close(release)
	rest, err := io.ReadAll(stream.Body)
	if err != nil || !strings.Contains(string(rest), `"kind":"tool_call"`) || !strings.Contains(string(rest), `read_file`) ||
		!strings.Contains(string(rest), `"kind":"tool_result"`) || !strings.Contains(string(rest), `"payload":"answer"`) || !strings.Contains(string(rest), `"payload":"end_turn"`) {
		t.Fatalf("stream end: %q (%v)", rest, err)
	}
	replay, err := io.ReadAll(get(server.Token, "&after_seq=2").Body)
	if err != nil || string(replay) != string(rest) {
		t.Fatalf("replay: %q (%v), want %q", replay, err, rest)
	}
	if hits.Load() != 2 || dbCount(t, db, "SELECT COUNT(*) FROM tasks") != 1 || dbCount(t, db, "SELECT COUNT(*) FROM model_calls") != 2 {
		t.Error("the tool roundtrip must use two requests, and replay must create no new calls or tasks")
	}
	usage, err := settings.GetUsageSummary(t.Context())
	if err != nil || len(usage) != 1 || usage[0].Calls != 2 {
		t.Fatalf("settled usage: %v (%v)", usage, err)
	}
	// 同一个会话不能同时跑两个提问；审计会话是另一个会话，照常进行。
	audit := openMode(t, chat, project.ProjectID, "audit")
	taskID, err = chat.SendPrompt(t.Context(), audit.SessionID, "inspect the project scope", model)
	if err != nil {
		t.Fatal(err)
	}
	denied := readTaskStream(t, server, taskID)
	if !strings.Contains(denied, `"kind":"tool_call"`) || !strings.Contains(denied, `\"reason\":\"path_denied\"`) ||
		!strings.Contains(denied, `"payload":"denied"`) || hits.Load() != 4 {
		t.Fatalf("denied tool roundtrip: %q; upstream calls=%d", denied, hits.Load())
	}
	t.Log("the model received the stable denial text and the UI received its stable code; neither carries a local path")

	// 已完成任务的执行协程退出后，下一轮会在同一个会话文件中继续。
	taskID, err = chat.SendPrompt(t.Context(), session.SessionID, "cancel this turn", model)
	if err != nil {
		t.Fatal(err)
	}
	endpoint = server.URL + "/api/events?task_id=" + taskID
	select {
	case <-inFlight:
	case <-time.After(10 * time.Second):
		t.Fatal("cancellable request did not reach the upstream")
	}
	if _, err := chat.SendPrompt(t.Context(), session.SessionID, "second prompt on a busy session", model); err == nil ||
		!strings.Contains(err.Error(), "already has an active prompt") {
		t.Fatalf("a second prompt on a busy session = %v, want the stable rejection", err)
	}
	chat.CancelPrompt(session.SessionID)
	select {
	case <-disconnected:
	case <-time.After(10 * time.Second):
		t.Fatal("cancellation did not close the upstream request")
	}
	cancelled, err := io.ReadAll(get(server.Token, "").Body)
	if err != nil || !strings.Contains(string(cancelled), `"payload":"cancelled"`) || hits.Load() != 5 {
		t.Fatalf("cancellation events = %q (%v); upstream calls = %d", cancelled, err, hits.Load())
	}

	// 带着在途提问关闭应用（关窗）：任务要落成 cancelled，上游请求要被掐断。
	taskID, err = chat.SendPrompt(t.Context(), session.SessionID, "still running when the app closes", model)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-inFlight:
	case <-time.After(10 * time.Second):
		t.Fatal("request for the close scenario did not reach the upstream")
	}
	chat.Close()
	select {
	case <-disconnected:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not cut off the upstream request")
	}
	history, err := chat.ListHistory(t.Context(), session.SessionID)
	if err != nil || len(history) == 0 || history[len(history)-1].TaskID != taskID || history[len(history)-1].State != "cancelled" {
		t.Fatalf("the prompt in flight at Close = %+v (%v), want the last turn cancelled", history, err)
	}
}

// 每轮都请求读取文件，达到轮数上限时应保留已有文本和工具结果，并正常结束。
func TestChatStepBudgetEndsAsPartial(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		openaiChunk(w, fmt.Sprintf(`{"role":"assistant","content":"round %d"}`, n), "null")
		openaiChunk(w, toolCallDelta(fmt.Sprintf("tc_%d", n), "read_file", `{"path":"hello.txt"}`), "null")
		openaiChunk(w, `{}`, `"tool_calls"`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)
	rig := newChatRig(t)
	session := openMode(t, rig.chat, rig.project.ProjectID, "coding")
	taskID, err := rig.chat.SendPrompt(t.Context(), session.SessionID, "keep reading", rig.model(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	stream := readTaskStream(t, rig.server, taskID)
	task, err := rig.db.GetTask(t.Context(), taskID)
	settled := dbCount(t, rig.db, "SELECT COUNT(*) FROM model_calls WHERE state = 'settled'")
	if err != nil || task.State != "partial" || !strings.Contains(stream, `"kind":"finished","payload":"max_turns"`) ||
		!strings.Contains(stream, fmt.Sprintf(`"kind":"text_delta","payload":"round %d"`, maxChatSteps)) ||
		hits.Load() != maxChatSteps || settled != maxChatSteps || dbCount(t, rig.db, "SELECT COUNT(*) FROM model_calls") != maxChatSteps {
		t.Fatalf("budget: task=%+v err=%v upstream hits=%d settled=%d; stream tail: %s",
			task, err, hits.Load(), settled, stream[max(0, len(stream)-400):])
	}
	history, err := rig.chat.ListHistory(t.Context(), session.SessionID)
	if err != nil || len(history) != 1 || history[0].TaskID != taskID || history[0].State != "partial" {
		t.Fatalf("partial history: %+v (%v)", history, err)
	}
	textCount, toolResults := 0, 0
	for _, event := range history[0].Events {
		switch event.Kind {
		case "text_delta":
			textCount++
			if want := fmt.Sprintf("round %d", textCount); event.Text != want {
				t.Fatalf("saved text %d: got %q, want %q", textCount, event.Text, want)
			}
		case "tool_result":
			toolResults++
		case "error":
			t.Fatalf("unexpected error in saved history: %+v", event)
		}
	}
	if textCount != maxChatSteps || toolResults != maxChatSteps-1 {
		t.Fatalf("saved text segments=%d, tool results=%d", textCount, toolResults)
	}
	t.Logf("requests=%d settled=%d state=%s stop=max_turns saved_text=%d saved_tool_results=%d",
		hits.Load(), settled, task.State, textCount, toolResults)
}

// 进程被强行结束后留在 running 的提问：下一次启动要把它收尾成 cancelled 并写明原因。否则界面会一直
// 把它当成还在回答，又没有任何进程能停下来，那个会话就再也发不出新提问。
func TestRecoverInterrupted(t *testing.T) {
	rig := newChatRig(t)
	session := openMode(t, rig.chat, rig.project.ProjectID, "coding")
	ctx := t.Context()
	// 崩溃前的现场：一个事件只写到一半的提问、一笔发出后结果不明的模型调用；旁边还有一个别的类型的在途任务。
	crashed := &store.Task{ProjectID: rig.project.ProjectID, RevisionID: session.RevisionID,
		SessionID: &session.SessionID, Kind: "coding_review", State: "running"}
	other := &store.Task{ProjectID: rig.project.ProjectID, RevisionID: session.RevisionID, Kind: "audit_full", State: "running"}
	done := &store.Task{ProjectID: rig.project.ProjectID, RevisionID: session.RevisionID,
		SessionID: &session.SessionID, Kind: "coding_review", State: "completed"}
	err := rig.db.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, task := range []*store.Task{crashed, other, done} {
			if err := rig.db.CreateTask(ctx, tx, task); err != nil {
				return err
			}
		}
		for i, event := range []struct{ kind, text string }{{"prompt", "问题"}, {"text_delta", "回答到一半"}} {
			payload, err := json.Marshal(event.text)
			if err != nil {
				return err
			}
			if err := rig.db.AppendTaskEvent(ctx, tx, &store.TaskEvent{TaskID: crashed.TaskID,
				Seq: int64(i + 1), Kind: event.kind, PayloadJSON: payload}); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, session_id, provider, model, state, created_at)
			VALUES ('mid-flight', ?, 'local-test', 'test-model', 'sending', 1)`, session.SessionID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	// “下一个进程”在同一份数据上启动：代理先收拾账本，对话服务再收拾任务。
	next, err := modelproxy.New(rig.db, rig.vault)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close(ctx)
	n, err := rig.chat.RecoverInterrupted(ctx)
	if err != nil || n != 1 {
		t.Fatalf("RecoverInterrupted = (%d, %v), want exactly the crashed chat task", n, err)
	}
	states := map[string]string{}
	rows, err := rig.db.ReadDB().QueryContext(ctx, `SELECT task_id, state FROM tasks`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			t.Fatal(err)
		}
		states[id] = state
	}
	if err := rows.Err(); err != nil || rows.Close() != nil {
		t.Fatal(err)
	}
	if states[crashed.TaskID] != "cancelled" || states[other.TaskID] != "running" || states[done.TaskID] != "completed" {
		t.Errorf("states after recovery = %v: only the crashed chat task may change", states)
	}
	history, err := rig.chat.ListHistory(ctx, session.SessionID)
	var recovered *ChatTurn
	for i := range history {
		if history[i].TaskID == crashed.TaskID {
			recovered = &history[i]
		}
	}
	if err != nil || recovered == nil || recovered.State != "cancelled" || len(recovered.Events) != 3 ||
		recovered.Events[2].Kind != "finished" || recovered.Events[2].Text != interruptedFinish {
		t.Fatalf("recovered turn = %+v (%v), want the partial answer followed by an explicit %s finish", history, err, interruptedFinish)
	}
	if dbCount(t, rig.db, "SELECT COUNT(*) FROM model_calls WHERE state = 'unknown'") != 1 {
		t.Error("the call that was in flight at the crash must be recorded as unknown, never re-sent")
	}
	if n, err := rig.chat.RecoverInterrupted(ctx); err != nil || n != 0 {
		t.Errorf("second recovery = (%d, %v), want a no-op", n, err)
	}
}

// 桌面界面依赖的只读接口：当前版本、文件清单、会话历史、模型配置与事件处理器。
func TestDesktopBindings(t *testing.T) {
	ctx := t.Context()
	db, dataDir := openAppDB(t)
	projects, project := projectFixture(t, db)

	revision, err := projects.RefreshRevision(ctx, project.ProjectID)
	if err != nil || revision.ManifestHash == "" {
		t.Fatalf("CurrentRevision: %v (%v)", revision, err)
	}
	files, err := projects.ListDirectory(ctx, project.ProjectID, ".")
	if err != nil || !slices.Equal(files, []workspace.Entry{{Name: "hello.txt"}}) {
		t.Fatalf("ListDirectory = %v (%v), want only the allowed file", files, err)
	}
	// 界面预览与模型工具共用工作区的路径和禁读检查。
	if content, err := projects.ReadFile(ctx, project.ProjectID, "hello.txt"); err != nil || content == nil || *content != (FileContent{Path: "hello.txt", Content: "WORKSPACE-FILE-CONTENT\n"}) {
		t.Errorf("ReadFile hello.txt = %+v (%v), want the file content", content, err)
	}
	if content, err := projects.ReadFile(ctx, project.ProjectID, ".env"); err != nil || content.Code != "path_denied" || content.Content != "" {
		t.Errorf("ReadFile .env = %+v (%v), want a path_denied result without content", content, err)
	}
	if content, err := projects.ReadFile(ctx, project.ProjectID, "../outside.txt"); err != nil || content.Code != "path_denied" || content.Content != "" {
		t.Errorf("ReadFile outside the project = %+v (%v), want a path_denied result without content", content, err)
	}
	if _, err := projects.CurrentRevision(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("CurrentRevision of an unknown project = %v, want ErrNotFound", err)
	}

	chat := NewChatService(db, nil, nil, ChatRuntime{DataDir: dataDir})
	t.Cleanup(chat.Close)
	session := openMode(t, chat, project.ProjectID, "coding")
	if history, err := chat.ListHistory(ctx, session.SessionID); err != nil || len(history) != 0 {
		t.Fatalf("fresh session history = %v (%v), want empty", history, err)
	}
	task := &store.Task{ProjectID: project.ProjectID, RevisionID: session.RevisionID,
		SessionID: &session.SessionID, Kind: "coding_review", State: "completed"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateTask(ctx, tx, task); err != nil {
			return err
		}
		for i, event := range []struct{ kind, text string }{{"prompt", "问题"}, {"text_delta", "回答"}, {"finished", "end_turn"}} {
			payload, err := json.Marshal(event.text)
			if err != nil {
				return err
			}
			if err := db.AppendTaskEvent(ctx, tx, &store.TaskEvent{TaskID: task.TaskID,
				Seq: int64(i + 1), Kind: event.kind, PayloadJSON: payload}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	history, err := chat.ListHistory(ctx, session.SessionID)
	if err != nil || len(history) != 1 || history[0].State != "completed" || len(history[0].Events) != 3 ||
		history[0].Events[1].Seq != 2 || history[0].Events[1].Kind != "text_delta" || history[0].Events[1].Text != "回答" {
		t.Fatalf("ListHistory = %+v (%v)", history, err)
	}
	if n := dbCount(t, db, "SELECT COUNT(*) FROM model_calls"); n != 0 {
		t.Fatalf("restoring history created %d model calls", n)
	}

	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	settings := NewSettingsService(db, vault, dataDir)
	if config, err := settings.LoadModelConfig(); err != nil || config != (ModelConfig{}) {
		t.Fatalf("unset model config = %+v (%v)", config, err)
	}
	if err := settings.SaveModelConfig(ModelConfig{Provider: "p", BaseURL: "http://example.com/v1", Model: "m", API: piworker.APIOpenAI}); err == nil {
		t.Fatal("accepted a plain HTTP base URL outside loopback")
	}
	want := ModelConfig{Provider: "zhipu", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Model: "glm", API: piworker.APIOpenAI}
	if err := settings.SaveModelConfig(want); err != nil {
		t.Fatal(err)
	}
	if got, err := settings.LoadModelConfig(); err != nil || got != want {
		t.Fatalf("reloaded model config = %+v (%v), want %+v", got, err, want)
	}

	server, err := ListenEvents(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	client := &http.Client{Timeout: 5 * time.Second}
	for _, tc := range []struct {
		method, origin, token string
		status                int
	}{
		{http.MethodOptions, desktopOrigin, "", http.StatusNoContent},
		{http.MethodOptions, desktopOrigin + ":9245", "", http.StatusNoContent},
		{http.MethodOptions, "https://example.test", "", http.StatusForbidden},
		{http.MethodGet, desktopOrigin, "", http.StatusUnauthorized},
		{http.MethodGet, "https://example.test", server.Token, http.StatusForbidden},
		{http.MethodGet, desktopOrigin, server.Token, http.StatusOK},
		{http.MethodGet, desktopOrigin + ":9245", server.Token, http.StatusOK},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, server.URL+"/api/events?task_id="+task.TaskID+"&after_seq=2", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", tc.origin)
		if tc.method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", "GET")
			req.Header.Set("Access-Control-Request-Headers", "x-yuanjian-token")
		} else if tc.token != "" {
			req.Header.Set("X-Yuanjian-Token", tc.token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		if err := errors.Join(err, resp.Body.Close()); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != tc.status {
			t.Errorf("%s from %s: HTTP %d, want %d", tc.method, tc.origin, resp.StatusCode, tc.status)
		}
		wantAllowed := allowedDesktopOrigin(tc.origin)
		if got := resp.Header.Get("Access-Control-Allow-Origin"); (got == tc.origin) != wantAllowed {
			t.Errorf("unexpected allowed origin %q for %q", got, tc.origin)
		}
		if tc.status == http.StatusOK && (!strings.HasPrefix(string(body), "id: 3\n") || strings.Contains(string(body), "id: 2\n")) {
			t.Errorf("incorrect replay after seq=2: %q", body)
		}
	}
}
