package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	files, err := chat.revisionFiles(ctx, revision.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	tools := chat.workspaceTools(project.ProjectID, files)
	if _, err := tools(ctx, "read_file", []byte(`{"path":".env"}`)); !errors.Is(err, workspace.ErrPathDenied) {
		t.Errorf("read_file must deny .env, got %v", err)
	}
	outside, err := json.Marshal(map[string]string{"path": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"read_file", "list_dir"} {
		if content, err := tools(ctx, tool, outside); content != "" || err != workspace.ErrPathDenied {
			t.Errorf("%s outside workspace = (%q, %v), want only the stable denial", tool, content, err)
		}
	}
	if content, err := tools(ctx, "list_dir", []byte(`{"path":"missing"}`)); content != "" || err != fs.ErrNotExist {
		t.Errorf("list missing directory = (%q, %v), want only the stable not-found error", content, err)
	}
	if list, err := tools(ctx, "list_dir", []byte(`{"path":"."}`)); err != nil ||
		!strings.Contains(list, "hello.txt") || strings.Contains(list, ".env") {
		t.Errorf("list_dir: %s (%v)", list, err)
	}
	if err := os.WriteFile(filepath.Join(project.RootPath, "hello.txt"), []byte("new contents\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tools(ctx, "read_file", []byte(`{"path":"hello.txt"}`)); err != workspace.ErrRevisionMismatch {
		t.Errorf("a changed file must not be returned as part of the locked revision: %v", err)
	}
}

func TestChatFailureCodesReachSSE(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("startup failure should not reach the upstream")
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := filepath.Abs("../../pi-runner/dist/index.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"revision_read_failed", "proxy_register_failed", "runner_start_failed"} {
		t.Run(code, func(t *testing.T) {
			ctx := t.Context()
			db, dataDir := openAppDB(t)
			_, project := projectFixture(t, db)
			vault, err := secrets.OpenVault(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := vault.Set("local-test", "local-test-key"); err != nil {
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
			runtime := ChatRuntime{NodePath: node, RunnerPath: runner, DataDir: dataDir}
			chat := NewChatService(db, vault, proxy, runtime)
			t.Cleanup(chat.Close)
			session := openMode(t, chat, project.ProjectID, "coding")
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
				if err := os.Remove(filepath.Join(dataDir, "artifacts", filepath.FromSlash(manifest.StoragePath))); err != nil {
					t.Fatal(err)
				}
			case "proxy_register_failed":
				if err := proxy.Close(ctx); err != nil {
					t.Fatal(err)
				}
			case "runner_start_failed":
				chat.runtime.NodePath = filepath.Join(dataDir, "unavailable-node.exe")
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
			model := ModelConfig{Provider: "local-test", BaseURL: upstream.URL, Model: "test-model", API: piworker.APIOpenAI}
			id, err := chat.SendPrompt(ctx, session.SessionID, "check project", model)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/events?task_id="+id, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Yuanjian-Token", server.Token)
			resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"kind":"error","payload":"`+code+`"`) ||
				strings.Contains(string(body), "unavailable-node.exe") {
				t.Fatalf("failure stream = %s %q (%v), want code %q without system details", resp.Status, body, err, code)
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
	db, dataDir := openAppDB(t)
	_, project := projectFixture(t, db)
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	settings := NewSettingsService(db, vault, dataDir)
	const key = "local-http-test-key"
	if err := settings.SaveProviderKey("local-test", key); err != nil {
		t.Fatal(err)
	}
	if providers, err := settings.ListProviders(); err != nil || !slices.Equal(providers, []string{"local-test"}) {
		t.Fatalf("providers: %v (%v)", providers, err)
	}
	outsideArgs, err := json.Marshal(map[string]string{"path": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	release := make(chan struct{})
	inFlight := make(chan struct{})
	disconnected := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Authorization") != "Bearer "+key || r.URL.Path != "/v1/chat/completions" {
			t.Error("proxy must forward the request on the configured protocol and attach the vault key")
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := func(delta, finish string) {
			fmt.Fprintf(w, "data: {\"id\":\"test\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%s}]}\n\n", delta, finish)
		}
		switch hits.Add(1) {
		case 1:
			chunk(`{"role":"assistant","content":"checking"}`, "null")
			chunk(`{"tool_calls":[{"index":0,"id":"tc_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"hello.txt\"}"}}]}`, "null")
			chunk(`{}`, `"tool_calls"`)
		case 2:
			if !strings.Contains(string(body), "WORKSPACE-FILE-CONTENT") {
				t.Error("the second request did not carry the workspace file contents")
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			chunk(`{"role":"assistant","content":"answer"}`, "null")
			chunk(`{}`, `"stop"`)
		case 3:
			chunk(fmt.Sprintf(`{"role":"assistant","tool_calls":[{"index":0,"id":"tc_denied","type":"function","function":{"name":"list_dir","arguments":%q}}]}`, string(outsideArgs)), "null")
			chunk(`{}`, `"tool_calls"`)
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
			chunk(`{"role":"assistant","content":"denied"}`, "null")
			chunk(`{}`, `"stop"`)
		case 5:
			chunk(`{"role":"assistant","content":"waiting"}`, "null")
			w.(http.Flusher).Flush()
			close(inFlight)
			<-r.Context().Done()
			close(disconnected)
			return
		default:
			t.Error("unexpected model request")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)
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
	session := openMode(t, chat, project.ProjectID, "coding")
	model := ModelConfig{Provider: "local-test", BaseURL: upstream.URL + "/v1", Model: "test-model", API: piworker.APIOpenAI}
	taskID, err := chat.SendPrompt(t.Context(), session.SessionID, "read hello.txt", model)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := server.URL + "/api/events?task_id=" + taskID
	client := &http.Client{Timeout: 30 * time.Second}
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
	audit := openMode(t, chat, project.ProjectID, "audit")
	taskID, err = chat.SendPrompt(t.Context(), audit.SessionID, "inspect the project scope", model)
	if err != nil {
		t.Fatal(err)
	}
	endpoint = server.URL + "/api/events?task_id=" + taskID
	denied, err := io.ReadAll(get(server.Token, "").Body)
	if err != nil || !strings.Contains(string(denied), `"kind":"tool_call"`) || !strings.Contains(string(denied), `"kind":"tool_result"`) ||
		!strings.Contains(string(denied), workspace.ErrPathDenied.Error()) || !strings.Contains(string(denied), `"payload":"denied"`) || hits.Load() != 4 {
		t.Fatalf("denied tool roundtrip: %q (%v); upstream calls=%d", denied, err, hits.Load())
	}
	t.Log("the upstream received a stable denial without system paths in the tool result")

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
}

// 桌面界面依赖的只读接口：当前版本、文件清单、会话历史、模型配置与事件处理器。
func TestDesktopBindings(t *testing.T) {
	ctx := t.Context()
	db, dataDir := openAppDB(t)
	projects, project := projectFixture(t, db)

	revision, err := projects.CurrentRevision(ctx, project.ProjectID)
	if err != nil || revision.ManifestHash == "" {
		t.Fatalf("CurrentRevision: %v (%v)", revision, err)
	}
	files, err := projects.ListFiles(ctx, project.ProjectID)
	if err != nil || !slices.Equal(files, []string{"hello.txt"}) {
		t.Fatalf("ListFiles = %v (%v), want only the allowed file", files, err)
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
