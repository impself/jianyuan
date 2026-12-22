package gitws

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"yuanjian/internal/workspace"
)

func TestParseRemoteRepoAndRESTPRWithGate(t *testing.T) {
	cases := []struct {
		url      string
		provider string
		owner    string
		repo     string
	}{
		{"git@github.com:acme/yuanjian.git", "github", "acme", "yuanjian"},
		{"https://github.com/acme/yuanjian.git", "github", "acme", "yuanjian"},
		{"https://gitlab.example.com/group/sub/proj.git", "gitlab", "group/sub", "proj"},
	}
	for _, tc := range cases {
		got, err := ParseRemoteRepo(tc.url)
		if err != nil {
			t.Fatalf("ParseRemoteRepo(%q): %v", tc.url, err)
		}
		if got.Provider != tc.provider || got.Owner != tc.owner || got.Repo != tc.repo {
			t.Fatalf("ParseRemoteRepo(%q) = %+v", tc.url, got)
		}
	}

	ctx := t.Context()
	gitBin, repoDir, _, db, project := setupGateRepo(t)
	if _, err := CreatePR(ctx, db, PRRequest{GitBin: gitBin, RepoDir: repoDir, RemoteURL: "https://github.com/acme/demo.git"}); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("unexpected remote: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stage(ctx, gitBin, repoDir, []string{"app.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Commit(ctx, db, CommitRequest{GitBin: gitBin, RepoDir: repoDir, ProjectID: project.ProjectID, Actor: "alice", Message: "base"}); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGit(ctx, gitBin, repoDir, "push", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGit(ctx, gitBin, repoDir, "checkout", "-b", "feat/demo"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stage(ctx, gitBin, repoDir, []string{"app.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Commit(ctx, db, CommitRequest{GitBin: gitBin, RepoDir: repoDir, ProjectID: project.ProjectID, Actor: "alice", Message: "feat"}); err != nil {
		t.Fatal(err)
	}

	if _, err := InspectDeliveryTarget(ctx, gitBin, repoDir, "git_pr", "origin", "feat/demo", "main"); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("unpushed head: %v", err)
	}
	if _, err := RunGit(ctx, gitBin, repoDir, "push", "origin", "feat/demo"); err != nil {
		t.Fatal(err)
	}
	target, err := InspectDeliveryTarget(ctx, gitBin, repoDir, "git_pr", "origin", "feat/demo", "main")
	if err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, project)
	if err != nil {
		t.Fatal(err)
	}
	insertFindingOccurrence(t, db, project.ProjectID, rev.RevisionID, "occ_pr", "app.txt", "confirmed", "high")

	var hits atomic.Int32
	var gotAuth string
	var gotPath string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://attacker.invalid/steal", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"number": 42, "html_url": "https://github.com/acme/demo/pull/42", "state": "open"})
	}))
	defer apiSrv.Close()
	repo := RemoteRepo{Provider: "github", Owner: "acme", Repo: "demo", APIBaseURL: apiSrv.URL}
	req := PRRequest{
		GitBin: gitBin, RepoDir: repoDir, Remote: "origin",
		HeadBranch: "feat/demo", BaseBranch: "main", Title: "Fix", Body: "desc", Token: "ghp_secret",
		ProjectID: project.ProjectID, Actor: "alice", ExpectedCommitOID: target.CommitOID, ExpectedDiffHash: target.DiffHash,
	}

	// 1) 未豁免时被门禁拦截，绝不发出 HTTP 请求。
	if _, err := createPR(ctx, db, req, repo); !errors.Is(err, ErrGateBlocked) || hits.Load() != 0 {
		t.Fatalf("blocked PR must not send HTTP request: err=%v hits=%d", err, hits.Load())
	}

	// 2) 登记一次性豁免后成功调用 REST API 创建 PR；同一豁免不可二次复用。
	if _, err := RecordWaiver(ctx, db, WaiverRequest{
		ProjectID: project.ProjectID, Action: "git_pr", Remote: "origin",
		Branch: "feat/demo", BaseBranch: "main", CommitOID: target.CommitOID, DiffHash: target.DiffHash,
		Actor: "alice", Reason: "approved pr",
	}); err != nil {
		t.Fatal(err)
	}
	req.HighRiskFiles = []string{"app.txt"}
	if _, err := createPR(ctx, db, req, repo); !errors.Is(err, ErrGateBlocked) || hits.Load() != 0 {
		t.Fatalf("PR without risk confirmation: %v calls=%d", err, hits.Load())
	}
	req.ConfirmUncovered = true
	pr, err := createPR(ctx, db, req, repo)
	if err != nil || pr.Number != 42 || gotAuth != "Bearer ghp_secret" || gotPath != "/repos/acme/demo/pulls" {
		t.Fatalf("CreatePR failed: pr=%+v auth=%q path=%q err=%v", pr, gotAuth, gotPath, err)
	}
	if _, err := createPR(ctx, db, req, repo); !errors.Is(err, ErrGateBlocked) || hits.Load() != 1 {
		t.Fatalf("second PR reusing waiver must block without extra HTTP request: err=%v hits=%d", err, hits.Load())
	}
	if _, err := RunGit(ctx, gitBin, repoDir, "push", "origin", "feat/demo:main"); err != nil {
		t.Fatal(err)
	}
	if _, err := createPR(ctx, db, req, repo); !errors.Is(err, ErrTargetChanged) || hits.Load() != 1 {
		t.Fatalf("target branch changed: %v", err)
	}

	// 3) 非本机 HTTP API 地址必须被拒绝。
	if _, err := validatePRAPIBase("http://github.com/api/v3"); err == nil {
		t.Fatal("non-loopback HTTP API base must be rejected")
	}
}
