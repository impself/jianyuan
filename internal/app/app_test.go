package app

import (
	"context"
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
	if err := projects.UpdateScope(ctx, project.ProjectID, []string{"hello.txt"}, nil); err != nil {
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
	if list, err := tools(ctx, "list_dir", []byte(`{"path":"."}`)); err != nil ||
		!strings.Contains(list, "hello.txt") || strings.Contains(list, ".env") {
		t.Errorf("list_dir: %s (%v)", list, err)
	}
	if err := os.WriteFile(filepath.Join(project.RootPath, "hello.txt"), []byte("new contents\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tools(ctx, "read_file", []byte(`{"path":"hello.txt"}`)); !errors.Is(err, workspace.ErrPathDenied) {
		t.Errorf("a changed file must not be returned as part of the locked revision: %v", err)
	}
}

func TestChatEventStream(t *testing.T) {
	db, dataDir := openAppDB(t)
	_, project := projectFixture(t, db)
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	settings := NewSettingsService(db, vault)
	const key = "local-http-test-key"
	if err := settings.SaveProviderKey("local-test", key); err != nil {
		t.Fatal(err)
	}
	if providers, err := settings.ListProviders(); err != nil || !slices.Equal(providers, []string{"local-test"}) {
		t.Fatalf("providers: %v (%v)", providers, err)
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
	client := &http.Client{Timeout: 15 * time.Second}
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
	if _, err := io.ReadFull(stream.Body, first); err != nil || string(first) != wantFirst {
		t.Fatalf("live first event: %q (%v)", first, err)
	}
	close(release)
	rest, err := io.ReadAll(stream.Body)
	if err != nil || !strings.Contains(string(rest), `"payload":"answer"`) || !strings.Contains(string(rest), `"payload":"end_turn"`) {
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
	if err != nil || !strings.Contains(string(cancelled), `"payload":"cancelled"`) || hits.Load() != 3 {
		t.Fatalf("cancellation events = %q (%v); upstream calls = %d", cancelled, err, hits.Load())
	}
}
