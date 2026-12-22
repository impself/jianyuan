package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"yuanjian/internal/gitws"
	"yuanjian/internal/workspace"
)

func TestParseSemgrepJSONAndDedup(t *testing.T) {
	raw := []byte(`warning: noisy preamble
{
  "results": [
    {
      "check_id": "c.buf-overflow",
      "path": "/workspace/src/parser.c",
      "start": {"line": 42},
      "end": {"line": 45},
      "extra": {"severity": "error", "message": "unsafe strcpy"}
    },
    {
      "check_id": "c.buf-overflow",
      "path": "/workspace/src/parser.c",
      "start": {"line": 42},
      "end": {"line": 45},
      "extra": {"severity": "error", "message": "duplicate finding"}
    },
    {
      "check_id": "py.exec-use",
      "path": "./app/run.py",
      "start": {"line": 7},
      "end": {"line": 7},
      "extra": {"severity": "warning", "message": "avoid eval"}
    }
  ]
}`)
	signals, err := ParseSemgrepJSON(raw)
	if err != nil {
		t.Fatalf("ParseSemgrepJSON: %v", err)
	}
	if len(signals) != 2 {
		t.Fatalf("expected 2 deduplicated signals, got %+v", signals)
	}
	if signals[0].Path != "app/run.py" || signals[0].RuleID != "py.exec-use" || signals[0].Severity != "WARNING" {
		t.Fatalf("unexpected signal[0]: %+v", signals[0])
	}
	if signals[1].Path != "src/parser.c" || signals[1].StartLine != 42 || signals[1].Severity != "ERROR" || signals[1].Message != "unsafe strcpy" {
		t.Fatalf("unexpected signal[1]: %+v", signals[1])
	}
	if _, err := ParseSemgrepJSON([]byte("not-json")); err == nil {
		t.Fatal("expected error for invalid semgrep JSON")
	}
}

func TestMCPRevokeWhileStarting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	rt := DetectRuntime(ctx, "")
	if rt.Backend == BackendNone {
		t.Skipf("BLOCKED: no active container runtime (%s)", rt.Reason)
	}
	env := newSandboxEnv(t)
	bridge, err := NewMCPBridge(env.db, env.dataDir, rt.Backend)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := bridge.launchMCPSession(ctx, "startup-mcp", ExecSpec{
		ProjectID: env.project.ProjectID, RevisionID: env.rev.RevisionID, Kind: "mcp", WorkDir: env.workDir,
		ReadOnlyWork: true, Image: "alpine:3.20", Command: []string{"sh", "-c", "echo ready; cat"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sess.cancel()
		if err := forceRemoveContainer(rt, sess.containerName); err != nil {
			t.Error(err)
		}
	})
	select {
	case frame := <-sess.lines:
		if frame.err != nil || string(frame.line) != "ready" {
			t.Fatalf("container did not start: %+v", frame)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := bridge.RevokeMCP(sess.id); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	result := make(chan error, 1)
	go func() { result <- bridge.publishMCPSession(sess) }()
	select {
	case err := <-result:
		if !errors.Is(err, ErrMCPRevoked) {
			t.Fatalf("publishing revoked session: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("startup revocation did not return: %v", ctx.Err())
	}
	t.Logf("revocation during startup completed in %v", time.Since(start))
	select {
	case <-sess.done:
	default:
		t.Fatal("container command did not exit after revocation")
	}
	if _, err := bridge.CallTool(ctx, sess.id, nil); !errors.Is(err, ErrMCPRevoked) {
		t.Fatalf("revoked session still callable: %v", err)
	}
	out, err := runCLI(ctx, rt.Binary, "ps", "-a", "-q", "--filter", "label="+RunLabelKey+"="+sess.execID)
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("container still exists: %q (%v)", out, err)
	}
	var status, reason string
	if err := env.db.ReadDB().QueryRowContext(ctx, `SELECT status, reason FROM executions WHERE execution_id = ?`, sess.execID).
		Scan(&status, &reason); err != nil || status != "failed" || reason != "revoked_by_user" {
		t.Fatalf("execution = %s / %s (%v)", status, reason, err)
	}
}

func TestRunSemgrepDisabledAndNoContainer(t *testing.T) {
	env := newSandboxEnv(t)
	runner, err := NewRunner(env.db, env.dataDir, BackendNone)
	if err != nil {
		t.Fatal(err)
	}
	resDisabled, err := RunSemgrep(t.Context(), runner, SemgrepOptions{Enabled: false})
	if err != nil || resDisabled.SkippedReason != "semgrep_disabled" {
		t.Fatalf("unexpected disabled result: %+v err=%v", resDisabled, err)
	}
	resBlocked, err := RunSemgrep(t.Context(), runner, SemgrepOptions{
		Enabled:     true,
		ProjectID:   env.project.ProjectID,
		RevisionID:  env.rev.RevisionID,
		WorkDir:     env.workDir,
		DeniedPaths: []string{".env", "secrets"},
		Ruleset:     "/workspace/rules.yml",
	})
	if err != nil || resBlocked.SkippedReason != ReasonRuntimeUnavailable || resBlocked.ExecutionID == "" {
		t.Fatalf("unexpected blocked semgrep result: %+v err=%v", resBlocked, err)
	}
	var status, kind string
	if err := env.db.ReadDB().QueryRowContext(t.Context(),
		`SELECT kind, status FROM executions WHERE execution_id = ?`, resBlocked.ExecutionID).
		Scan(&kind, &status); err != nil {
		t.Fatalf("query semgrep execution: %v", err)
	}
	if kind != "semgrep" || status != "blocked" {
		t.Fatalf("expected semgrep/blocked, got %s/%s", kind, status)
	}
}

func TestSkillReadOnlyNeverExecutesScripts(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(t.TempDir(), "script-must-not-run.txt")
	writeFile(t, dir, "SKILL.md", "# Demo Skill\nRead-only instructions.\n")
	writeFile(t, dir, "scripts/helper.sh", "#!/bin/sh\necho pwned > "+sentinel+"\n")

	doc, err := ReadSkillReadOnly(dir)
	if err != nil {
		t.Fatalf("ReadSkillReadOnly: %v", err)
	}
	if !doc.ReadOnly || !doc.HasScripts || !slices.Equal(doc.ScriptFiles, []string{"scripts/helper.sh"}) {
		t.Fatalf("unexpected skill document: %+v", doc)
	}
	if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("skill script must NEVER run implicitly")
	}
	if err := AuthorizeSkillScriptExecution(false); !errors.Is(err, ErrSkillScriptDenied) {
		t.Fatalf("expected ErrSkillScriptDenied, got %v", err)
	}
	if err := AuthorizeSkillScriptExecution(true); err != nil {
		t.Fatalf("explicit authorization should pass: %v", err)
	}
}

func TestMCPBlockedWithoutContainer(t *testing.T) {
	env := newSandboxEnv(t)
	bridge, err := NewMCPBridge(env.db, env.dataDir, BackendNone)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bridge.Close() }()

	err = bridge.StartMCPInContainer(t.Context(), MCPConfig{
		ID:          "demo-mcp",
		ProjectID:   env.project.ProjectID,
		RevisionID:  env.rev.RevisionID,
		WorkDir:     env.workDir,
		DeniedPaths: []string{".env", "secrets"},
		Image:       "alpine:3.20",
		Command:     []string{"cat"},
	})
	if !errors.Is(err, ErrContainerUnavailable) {
		t.Fatalf("expected ErrContainerUnavailable, got %v", err)
	}
	var count int
	if err := env.db.ReadDB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM executions WHERE kind = 'mcp' AND status = 'blocked' AND reason = ?`,
		ReasonRuntimeUnavailable).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected 1 blocked mcp execution, got %d err=%v", count, err)
	}
}

func TestMCPRealContainerStdioAndRevoke(t *testing.T) {
	ctx := t.Context()
	rt := DetectRuntime(ctx, "")
	if rt.Backend == BackendNone {
		t.Skipf("BLOCKED: no active container runtime (%s)", rt.Reason)
	}
	env := newSandboxEnv(t)
	bridge, err := NewMCPBridge(env.db, env.dataDir, rt.Backend)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bridge.Close() }()

	if err := bridge.StartMCPInContainer(ctx, MCPConfig{
		ID:          "echo-mcp",
		ProjectID:   env.project.ProjectID,
		RevisionID:  env.rev.RevisionID,
		WorkDir:     env.workDir,
		DeniedPaths: []string{".env", "secrets"},
		Image:       "alpine:3.20",
		Command:     []string{"sh", "-c", `IFS= read -r line; printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}'; cat`},
	}); err != nil {
		t.Fatalf("StartMCPInContainer: %v", err)
	}

	req := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	resp, err := bridge.CallTool(ctx, "echo-mcp", req)
	if err != nil || string(resp) != `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}` {
		t.Fatalf("CallTool response mismatch: %q err=%v", string(resp), err)
	}

	startRevoke := time.Now()
	if err := bridge.RevokeMCP("echo-mcp"); err != nil {
		t.Fatalf("RevokeMCP: %v", err)
	}
	elapsed := time.Since(startRevoke)
	t.Logf("RevokeMCP terminated container in %v", elapsed)

	if _, err := bridge.CallTool(ctx, "echo-mcp", req); !errors.Is(err, ErrMCPRevoked) {
		t.Fatalf("expected ErrMCPRevoked after revoke, got %v", err)
	}
	out, err := runCLI(ctx, rt.Binary, "ps", "-a", "-q", "--filter", "label="+AppLabelKey+"="+AppLabelVal)
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("orphan mcp container left behind: %q err=%v", string(out), err)
	}
	var reason string
	if err := env.db.ReadDB().QueryRowContext(ctx,
		`SELECT reason FROM executions WHERE kind = 'mcp' ORDER BY started_at DESC LIMIT 1`).Scan(&reason); err != nil || reason != "revoked_by_user" {
		t.Fatalf("expected revoked_by_user reason, got %q err=%v", reason, err)
	}
}

func TestMCPMatchesResponseIDAfterTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	rt := DetectRuntime(ctx, "")
	if rt.Backend == BackendNone {
		t.Skipf("BLOCKED: %s", rt.Reason)
	}
	env := newSandboxEnv(t)
	bridge, err := NewMCPBridge(env.db, env.dataDir, rt.Backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bridge.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := bridge.StartMCPInContainer(ctx, MCPConfig{
		ID: "rpc-pairing", ProjectID: env.project.ProjectID, RevisionID: env.rev.RevisionID, WorkDir: env.workDir,
		Image: "alpine:3.20", Command: []string{"sh", "-c", `
IFS= read -r notice && IFS= read -r first && IFS= read -r second || exit 1
printf '%s\n' '{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"working"}}'
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":"late"}'
printf '%s\n' '{"jsonrpc":"2.0","id":"1","result":"current"}'
cat
`},
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := bridge.CallTool(ctx, "rpc-pairing", []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); err != nil || got != nil {
		t.Fatalf("notification waited for a reply: %q (%v)", got, err)
	}
	first := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	firstCtx, stop := context.WithTimeout(ctx, 250*time.Millisecond)
	defer stop()
	if _, err := bridge.CallTool(firstCtx, "rpc-pairing", first); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first request = %v, want timeout", err)
	}
	if _, err := bridge.CallTool(ctx, "rpc-pairing", first); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("reused request ID was accepted: %v", err)
	}
	second := []byte(`{"jsonrpc":"2.0","id":"1","method":"tools/list"}`)
	if got, err := bridge.CallTool(ctx, "rpc-pairing", second); err != nil || string(got) != `{"jsonrpc":"2.0","id":"1","result":"current"}` {
		t.Fatalf("wrong response after timeout: %q (%v)", got, err)
	}
}

func findLocalSemgrepImage(t *testing.T, rt RuntimeInfo) string {
	t.Helper()
	out, err := runCLI(t.Context(), rt.Binary, "images", "--format", "{{.Repository}}:{{.Tag}}", "semgrep/semgrep")
	if err != nil {
		t.Skipf("cannot query local semgrep images: %v", err)
	}
	for line := range strings.Lines(string(out)) {
		ref := strings.TrimSpace(line)
		if ref != "" && !strings.Contains(ref, "<none>") {
			return ref
		}
	}
	t.Skip("no local semgrep/semgrep image available")
	return ""
}

func TestSemgrepRealContainerScan(t *testing.T) {
	rt := DetectRuntime(t.Context(), "")
	if rt.Backend == BackendNone {
		t.Skipf("BLOCKED: %s", rt.Reason)
	}
	image := findLocalSemgrepImage(t, rt)
	env := newSandboxEnv(t)
	runner, err := NewRunner(env.db, env.dataDir, rt.Backend)
	if err != nil {
		t.Fatal(err)
	}
	fixture := "def message():\n    print('stage2 fixture')\n"
	ruleYML := `rules:
  - id: yj-stage2-print
    pattern: print("stage2 fixture")
    message: Stage 2 local fixture
    languages: [python]
    severity: ERROR
`
	if err := os.WriteFile(filepath.Join(env.workDir, "app.py"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.workDir, "rules.yml"), []byte(ruleYML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.workDir, ".env"), []byte("SECRET_SENTINEL=never_scan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.workDir, "outside.py"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	rev, err := workspace.CreateRevision(ctx, env.db, env.project)
	if err != nil {
		t.Fatal(err)
	}
	res, err := RunSemgrep(ctx, runner, SemgrepOptions{
		Enabled:      true,
		ProjectID:    env.project.ProjectID,
		RevisionID:   rev.RevisionID,
		WorkDir:      env.workDir,
		AllowedPaths: []string{"app.py", "rules.yml"},
		DeniedPaths:  []string{".env"},
		Image:        image,
		Ruleset:      "/workspace/rules.yml",
		Timeout:      120 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunSemgrep(%s): %v", image, err)
	}
	if res.SkippedReason != "" || res.ExecutionID == "" || res.OutputArtID == "" {
		t.Fatalf("unexpected Semgrep result metadata: %+v", res)
	}
	raw, _, err := env.db.ReadArtifact(ctx, res.OutputArtID)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Signals) != 1 {
		t.Fatalf("expected 1 signal (and .env masked), got %d: %+v\nraw=%s", len(res.Signals), res.Signals, string(raw))
	}
	sig := res.Signals[0]
	if sig.Path != "app.py" || sig.StartLine != 2 || !strings.HasSuffix(sig.RuleID, "yj-stage2-print") || sig.Source != "semgrep" {
		t.Fatalf("unexpected StaticSignal: %+v", sig)
	}
	if strings.Contains(string(raw), "never_scan") {
		t.Fatalf("denied .env leaked into semgrep artifact")
	}
	out, err := runCLI(ctx, rt.Binary, "ps", "-a", "-q", "--filter", "label="+AppLabelKey+"="+AppLabelVal)
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("orphan semgrep container left behind: %q err=%v", string(out), err)
	}
	manifest, err := workspace.ReadManifest(ctx, env.db, rev)
	if err != nil {
		t.Fatal(err)
	}
	hashes := make(map[string]string)
	for _, f := range manifest {
		hashes[f.Path] = f.SHA256
	}
	paths := []string{"app.py", "outside.py"}
	req := gitws.GateRequest{ProjectID: env.project.ProjectID, Action: "git_commit", Preset: "strict", ChangedFiles: paths, HighRiskFiles: paths, ChangedFileHashes: hashes}
	decision, err := gitws.EvaluateGate(ctx, env.db, req)
	if err != nil || decision.Allowed || !slices.Equal(decision.UncoveredHighRiskFiles, []string{"outside.py"}) {
		t.Fatalf("partial coverage: %+v, %v", decision, err)
	}
	hashes["app.py"] = hashes["rules.yml"]
	decision, err = gitws.EvaluateGate(ctx, env.db, req)
	if err != nil || !slices.Equal(decision.UncoveredHighRiskFiles, paths) {
		t.Fatalf("changed content: %+v, %v", decision, err)
	}
	t.Logf("semgrep image=%s exec=%s art=%s signal=%+v", image, res.ExecutionID, res.OutputArtID, sig)
}
