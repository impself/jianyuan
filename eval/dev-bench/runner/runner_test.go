package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"yuanjian/internal/app"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/store"
)

func TestValidateIsolationPath(t *testing.T) {
	blocked := []string{
		"eval_data/heldout/manifest.json",
		`D:\repo\eval_data\heldout\case.json`,
		"eval/heldout/tasks.json",
		"../eval_data/foo",
	}
	for _, p := range blocked {
		if err := ValidateIsolationPath(p); !errors.Is(err, errHeldoutForbidden) {
			t.Errorf("ValidateIsolationPath(%q) = %v, want errHeldoutForbidden", p, err)
		}
	}
	allowed := []string{
		"eval/dev-bench/manifest.json",
		"eval/dev-bench/fixtures/legacy-orders",
		".workbuddy/s2-07/diffs",
	}
	for _, p := range allowed {
		if err := ValidateIsolationPath(p); err != nil {
			t.Errorf("ValidateIsolationPath(%q) unexpected err: %v", p, err)
		}
	}
}

func TestArchiveRefusesExistingEvidence(t *testing.T) {
	evidence := t.TempDir()
	dir := filepath.Join(evidence, "DEV-REG-01")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(dir, "ledger.sqlite")
	if err := os.WriteFile(ledger, []byte("previous evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := archiveTaskEvidence(evidence, "DEV-REG-01", t.TempDir(), &evidenceSnapshot{}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("archive overwrite must be refused: %v", err)
	}
	if raw, err := os.ReadFile(ledger); err != nil || string(raw) != "previous evidence" {
		t.Fatalf("previous evidence changed: %q (%v)", raw, err)
	}
}

func TestLoadManifestAndIsolationGuard(t *testing.T) {
	manifestPath := filepath.Join(findRepoRoot(), "eval", "dev-bench", "manifest.json")
	m, baseDir, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatalf("LoadManifest real manifest: %v", err)
	}
	if len(m.Tasks) < 4 {
		t.Fatalf("expected >= 4 tasks, got %d", len(m.Tasks))
	}
	if _, err := os.Stat(filepath.Join(baseDir, filepath.FromSlash(m.FixtureDir))); err != nil {
		t.Fatalf("fixture dir missing: %v", err)
	}

	tmp := t.TempDir()
	bad := filepath.Join(tmp, "manifest.json")
	content := `{"schema_version":1,"dataset":"dev-bench","fixture_dir":"../../eval_data/heldout","docker_image":"python:3.12-slim","test_command":["python3"],"tasks":[{"id":"T1","prompt":"hi","eval_test":"tests/t.py"}]}`
	if err := os.WriteFile(bad, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadManifest(bad); !errors.Is(err, errHeldoutForbidden) {
		t.Fatalf("expected errHeldoutForbidden, got %v", err)
	}
}

func TestComputeSummaryAndDiffHygiene(t *testing.T) {
	diff := strings.Join([]string{
		"+++ b/orders/reporting.py",
		"+from orders.pricing import apply_tax",
		"+def legacy_calc_total_v1(): pass",
		"+++ b/orders/extra.py",
		"+x = 1",
	}, "\n")
	files, added, removed := countDiffStats(diff)
	if !slices.Equal(files, []string{"orders/extra.py", "orders/reporting.py"}) || added != 3 || removed != 0 {
		t.Fatalf("countDiffStats mismatch: files=%v added=%d removed=%d", files, added, removed)
	}
	notes := CheckDiffHygiene(TaskSpec{
		ExpectedFiles:            []string{"orders/reporting.py"},
		ForbiddenTouchPatterns:   []string{"legacy_calc_total_v1"},
		ForbiddenImportsInReport: []string{"orders.pricing"},
	}, files, diff)
	want := []string{"layer_violation_import:orders.pricing", "touched_forbidden:legacy_calc_total_v1", "unexpected_file:orders/extra.py"}
	if !slices.Equal(notes, want) {
		t.Fatalf("CheckDiffHygiene = %v, want %v", notes, want)
	}

	results := []TaskResult{
		{
			FirstPass:       true,
			InputTokens:     100,
			OutputTokens:    50,
			TotalTokens:     150,
			WallMs:          1000,
			ModelCallStates: []string{"settled"},
			HygieneReview:   &HygieneReview{Reviewed: true, NoRedundancy: true, NoUnrelatedChanges: true, ReusedExisting: true},
		},
		{
			FirstPass:       true,
			InputTokens:     200,
			OutputTokens:    100,
			TotalTokens:     300,
			WallMs:          3000,
			ModelCallStates: []string{"settled"},
			HygieneReview:   &HygieneReview{Reviewed: true, NoRedundancy: false, NoUnrelatedChanges: true, ReusedExisting: false},
		},
	}
	sum := ComputeSummary(results)
	if sum.FirstPassRate != 1.0 || sum.HygienePassRate == nil || *sum.HygienePassRate != 0.5 || sum.JointPassRate == nil || *sum.JointPassRate != 0.5 {
		t.Fatalf("unexpected rates: %+v", sum)
	}
	if sum.AvgTotalTokens != 225 || sum.AvgWallMs != 2000 || !sum.AllModelCallsSettled {
		t.Fatalf("unexpected aggregates: %+v", sum)
	}
}

func TestRunTaskPipelineWithLocalModel(t *testing.T) {
	if rt := sandbox.DetectRuntime(t.Context(), ""); rt.Backend == sandbox.BackendNone {
		t.Skipf("container runtime unavailable: %s", rt.Reason)
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found")
	}
	repoRoot := findRepoRoot()
	runnerPath := filepath.Join(repoRoot, "pi-runner", "dist", "index.js")
	if _, err := os.Stat(runnerPath); err != nil {
		t.Skip("pi-runner bundle missing")
	}

	manifest, baseDir, err := LoadManifest(filepath.Join(repoRoot, "eval", "dev-bench", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	origBytes, err := os.ReadFile(filepath.Join(baseDir, "fixtures", "legacy-orders", "orders", "pricing.py"))
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if idx == 1 {
			args, _ := json.Marshal(map[string]string{
				"path":     "orders/pricing.py",
				"old_text": "    if cents < 0:\n        raise ValueError(\"cents must be non-negative\")\n    return (cents * tax_bps) // 10_000",
				"new_text": "    if cents < 0:\n        raise ValueError(\"cents must be non-negative\")\n    if tax_bps < 0 or tax_bps > 10_000:\n        raise ValueError(\"tax_bps must be between 0 and 10000\")\n    return (cents * tax_bps) // 10_000",
			})
			tc, _ := json.Marshal(map[string]any{
				"tool_calls": []map[string]any{{
					"index":    0,
					"id":       "call_1",
					"type":     "function",
					"function": map[string]string{"name": "edit_worktree_file", "arguments": string(args)},
				}},
			})
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s,\"finish_reason\":null}]}\n\n", tc)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":40}}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":160,\"completion_tokens\":10}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	diffDir := t.TempDir()
	evidenceDir := t.TempDir()
	res := runTask(t.Context(), runConfig{
		Manifest:    manifest,
		BaseDir:     baseDir,
		Group:       "G0",
		Model:       app.ModelConfig{Provider: "local-test", BaseURL: upstream.URL + "/v1", Model: "mock-g0", API: "openai-completions"},
		APIKey:      "local-placeholder",
		NodePath:    nodePath,
		RunnerPath:  runnerPath,
		DiffDir:     diffDir,
		EvidenceDir: evidenceDir,
	}, manifest.Tasks[0])

	if !res.FirstPass || !res.FinalPass || res.FirstExecutionID != res.ExecutionID || res.TaskState != "waiting_approval" || res.ExecutionStatus != "passed" {
		t.Fatalf("unexpected task result: %+v", res)
	}
	if !res.ArtifactsVerified || res.LedgerPath == "" || res.EvidenceDir == "" {
		t.Fatalf("expected verified archived ledger and artifacts: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(evidenceDir, manifest.Tasks[0].ID, "secrets.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secrets.bin must never be archived, stat err=%v", err)
	}
	if _, err := os.Stat(res.LedgerPath); err != nil {
		t.Fatalf("archived ledger.sqlite missing: %v", err)
	}
	if !slices.Equal(res.ModelCallStates, []string{"settled", "settled"}) || res.TotalTokens != 330 {
		t.Fatalf("unexpected model calls/tokens: states=%v total=%d", res.ModelCallStates, res.TotalTokens)
	}
	if len(res.AutoHygieneNotes) != 0 {
		t.Fatalf("unexpected hygiene notes: %v", res.AutoHygieneNotes)
	}
	afterBytes, err := os.ReadFile(filepath.Join(baseDir, "fixtures", "legacy-orders", "orders", "pricing.py"))
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != string(origBytes) {
		t.Fatal("fixture file was mutated during devbench run")
	}
}

func TestIndependentCandidateScores(t *testing.T) {
	ctx := t.Context()
	if rt := sandbox.DetectRuntime(ctx, ""); rt.Backend == sandbox.BackendNone {
		t.Skipf("container runtime unavailable: %s", rt.Reason)
	}
	manifest, base, err := LoadManifest(filepath.Join(findRepoRoot(), "eval", "dev-bench", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	data, first, final := t.TempDir(), t.TempDir(), t.TempDir()
	if err := copyTree(filepath.Join(base, manifest.FixtureDir), final, true); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(final, first, true); err != nil {
		t.Fatal(err)
	}
	// 首次候选缺少定价模块，最终候选包含完整实现。两次执行同一套真实测试。
	if err := os.Rename(filepath.Join(first, "orders", "pricing.py"), filepath.Join(first, "orders", "pricing.old")); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ps := app.NewProjectService(db)
	project, err := ps.OpenProject(ctx, final)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := ps.RefreshRevision(ctx, project.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := sandbox.NewRunner(db, data, "")
	if err != nil {
		t.Fatal(err)
	}
	spec := sandbox.ExecSpec{ProjectID: project.ProjectID, RevisionID: rev.RevisionID, Kind: "test", WorkDir: first,
		ReadOnlyWork: true, Image: manifest.DockerImage, Command: manifest.TestCommand, DeniedPaths: []string{".env"}}
	a, err := runner.RunIsolated(ctx, spec)
	if err != nil || a.Status != "failed" {
		t.Fatalf("first: %+v %v", a, err)
	}
	spec.WorkDir = final
	b, err := runner.RunIsolated(ctx, spec)
	if err != nil || b.Status != "passed" {
		t.Fatalf("final: %+v %v", b, err)
	}
	var result TaskResult
	result.recordCandidateResults(a, b)
	if result.FirstPass || !result.FinalPass || result.FirstExecutionID == result.ExecutionID || result.FirstTestLogArtifactID == result.TestLogArtifactID {
		t.Fatalf("candidate evidence: %+v", result)
	}
	t.Logf("first=%s (%s), final=%s (%s)", result.FirstExecutionStatus, result.FirstExecutionID, result.ExecutionStatus, result.ExecutionID)
}
