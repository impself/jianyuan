package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/audit"
	"yuanjian/internal/gitws"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/piworker"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// TestStartFullAuditStage4ExecutedAndModelCallsKeepTaskID 从真实桌面入口 StartFullAudit / ResumeAudit
// （配合本地 httptest 协议桩、真实 ModelProxy、pi-runner、gitws.ApplySelectedHunks 与 Docker python:3.12-slim）验证：
// 1) 严禁 "*" 通配符验证材料；model_calls.task_id 完整保留任务归属；
// 2) 同一问题验证恢复：缺材料 blocked -> ResumeAudit 补精确材料升 E4 -> 真实审批应用 -> 正常 resolved（保留历史 blocked）；
// 3) 多问题证据隔离：两个独立 E2 问题只提供其中一个材料时，另一个必须保持 E2 且记录缺材料 blocked。
func TestStartFullAuditStage4ExecutedAndModelCallsKeepTaskID(t *testing.T) {
	ctx := t.Context()
	nodePath, runnerPath := locateRunnerForTest(t)
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	cmdPy := `import subprocess

def echo_text(value: str) -> str:
    proc = subprocess.run(f"printf %s {value}", shell=True, capture_output=True, text=True, check=True)
    return proc.stdout
`
	testPy := `import unittest
from cmd_helper import echo_text

class Smoke(unittest.TestCase):
    def test_ok(self):
        self.assertEqual(echo_text("hello"), "hello")

if __name__ == "__main__":
    unittest.main()
`
	if err := os.WriteFile(filepath.Join(rootDir, "cmd_helper.py"), []byte(cmdPy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "test_ok.py"), []byte(testPy), 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Set("mock", "sk-test-local-only"); err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close(ctx) })
	containerRunner, err := sandbox.NewRunner(db, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	hasDocker := sandbox.DetectRuntime(ctx, "").Backend != sandbox.BackendNone

	var callSeq atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		system := ""
		if len(body.Messages) > 0 {
			system = fmt.Sprint(body.Messages[0].Content)
		}
		fullMsg := fmt.Sprint(body.Messages)
		callSeq.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		reply := `{"candidates":[]}`
		if strings.Contains(system, "Hunter") {
			switch {
			case strings.Contains(fullMsg, "Audit file cmd_helper.py"):
				reply = `{"candidates":[{"title":"Shell inj","vuln_class":"cmd_injection","file_path":"cmd_helper.py","start_line":3,"end_line":5,"symbol_ref":"cmd_helper.py::echo_text","severity":"medium"}]}`
			case strings.Contains(fullMsg, "Audit file a.py"):
				reply = `{"candidates":[{"title":"Shell inj A","vuln_class":"cmd_injection","file_path":"a.py","start_line":3,"end_line":5,"symbol_ref":"a.py::echo_a","severity":"medium"}]}`
			case strings.Contains(fullMsg, "Audit file b.py"):
				reply = `{"candidates":[{"title":"Shell inj B","vuln_class":"cmd_injection","file_path":"b.py","start_line":3,"end_line":5,"symbol_ref":"b.py::echo_b","severity":"medium"}]}`
			}
		}
		if strings.Contains(system, "blind security verifier") {
			ref := "cmd_helper.py:4"
			switch {
			case strings.Contains(fullMsg, "a.py"):
				ref = "a.py:4"
			case strings.Contains(fullMsg, "b.py"):
				ref = "b.py:4"
			}
			reply = fmt.Sprintf(`{"verdict":"support","supporting_refs":[%q]}`, ref)
		}
		quoted, _ := json.Marshal(reply)
		fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%s},\"finish_reason\":null}]}\n\n", quoted)
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	proj := &store.Project{RootPath: rootDir, Name: "full-audit", AllowedPaths: []string{"."}, DeniedPaths: []string{".git"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, proj) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}

	sched := scanflow.New(db, proxy, 2)
	auditSvc := NewAuditService(db, containerRunner, AuditRuntime{
		Scheduler: sched, Proxy: proxy, Vault: vault,
		DataDir: dataDir, NodePath: nodePath, RunnerPath: runnerPath,
	})
	t.Cleanup(auditSvc.Close)
	model := ModelConfig{Provider: "mock", BaseURL: srv.URL, Model: "mock-m", API: piworker.APIOpenAI}

	// 用例 1（前半段）：勾选 RunPatchProof=true 但缺验证材料 -> 必须记录 blocked 且任务终态为 partial（绝不假 completed）。
	st1, err := auditSvc.StartFullAudit(ctx, AuditPipelineRequest{
		Plan:          audit.AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: audit.SceneFull},
		Model:         model,
		RunPatchProof: true,
		PoCImage:      "python:3.12-slim",
	})
	if err != nil {
		t.Fatal(err)
	}
	t1 := waitAuditDone(t, db, st1.TaskID, 60*time.Second)
	if t1.State != "partial" {
		t.Fatalf("expected partial when stage 4 lacks proof spec or container, got %+v", t1)
	}
	var nullTasks, totalCalls int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN task_id IS NULL THEN 1 ELSE 0 END), 0) FROM model_calls`).Scan(&totalCalls, &nullTasks)
	if totalCalls == 0 || nullTasks != 0 {
		t.Fatalf("expected all model_calls linked to real task_id, total=%d null=%d", totalCalls, nullTasks)
	}
	var occA, blockedReason string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(occurrence_id,''), COALESCE(reason,'') FROM executions WHERE task_id = ? AND kind = 'patch_proof' AND status = 'blocked' LIMIT 1`, st1.TaskID).Scan(&occA, &blockedReason); err != nil {
		t.Fatalf("expected stage 4 blocked execution row recorded, got err=%v", err)
	}
	if hasDocker && blockedReason != "missing_patch_proof_spec" {
		t.Fatalf("expected missing_patch_proof_spec when Docker ready, got %q", blockedReason)
	}

	if !hasDocker {
		t.Skip("no Docker runtime for full stage 4 E2->E4 container execution check")
	}

	// 用例 1（后半段）：同一 occA 从历史 blocked -> 补精确材料 ResumeAudit 升 E4 -> 真实 ApplySelectedHunks -> 正常关单 resolved。
	pocScript := `import sys
from cmd_helper import echo_text
out = echo_text("hi; echo INJECTED")
if "INJECTED" in out and "; echo " not in out:
    print("VULNERABLE_INJECTED:", repr(out))
    sys.exit(1)
print("SAFE:", repr(out))
`
	patched := `import subprocess

def echo_text(value: str) -> str:
    proc = subprocess.run(["printf", "%s", value], shell=False, capture_output=True, text=True, check=True)
    return proc.stdout
`
	// 直接对 partial 态任务调用 ResumeAudit 补精确材料（无需人工改为 paused，验证真实桌面补跑路径）。
	if err := auditSvc.ResumeAudit(ctx, st1.TaskID, model, nil, true, "python:3.12-slim", map[string]audit.PatchProofSpec{
		occA: {
			OccurrenceID:      occA,
			Image:             "python:3.12-slim",
			BaselineTestCmd:   []string{"python3", "-B", "test_ok.py"},
			PoCFileRel:        "poc_inject.py",
			PoCContent:        pocScript,
			PoCCommand:        []string{"python3", "-B", "poc_inject.py"},
			ExpectedPoCMarker: "VULNERABLE_INJECTED:",
			PatchFiles:        map[string]string{"cmd_helper.py": patched},
		},
	}); err != nil {
		t.Fatal(err)
	}
	t1Resumed := waitAuditDone(t, db, st1.TaskID, 90*time.Second)
	if t1Resumed.State != "completed" {
		t.Fatalf("expected resumed task completed after supplying proof spec for %s, got %+v", occA, t1Resumed)
	}
	var lvA string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level FROM finding_occurrences WHERE occurrence_id = ?`, occA).Scan(&lvA); err != nil || lvA != "E4" {
		t.Fatalf("expected occA %s promoted to E4, got %s err=%v", occA, lvA, err)
	}
	// 确认验证材料已持久化在 tasks.config_json.patch_proof_specs 中。
	if saved := auditSvc.readTaskPatchProofSpecs(ctx, st1.TaskID); len(saved) != 1 || saved[occA].ExpectedPoCMarker != "VULNERABLE_INJECTED:" {
		t.Fatalf("expected patch_proof_specs persisted on task, got %+v", saved)
	}
	// 走真实审批落盘与关单，确认历史 blocked(missing_patch_proof_spec) 保留且不误拦。
	gitMgr, err := gitws.NewManager(db, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	patchArtID := audit.FindLatestVerifiedPatchArtID(ctx, db, proj.ProjectID, rev.RevisionID, occA)
	if patchArtID == "" {
		t.Fatalf("expected verified patch artifact for %s", occA)
	}
	if err := auditSvc.ConfirmFinding(ctx, proj.ProjectID, occA, "alice", "confirmed"); err != nil {
		t.Fatal(err)
	}
	ticket, err := audit.CreateRepairTicket(ctx, db, gitMgr, proj.ProjectID, occA, patchArtID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := auditSvc.SubmitRepairForVerification(ctx, proj.ProjectID, occA, "alice", "ready"); err != nil {
		t.Fatal(err)
	}
	applyAllHunksForTest(t, ctx, gitMgr, proj.ProjectID, ticket.TaskID, "alice")
	if err := auditSvc.AcceptRepair(ctx, proj.ProjectID, occA, "alice", "verified ok"); err != nil {
		t.Fatalf("expected historical blocked not to prevent AcceptRepair after valid E4 proof, got %v", err)
	}
	var keptBlocked int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE occurrence_id = ? AND status = 'blocked' AND reason = 'missing_patch_proof_spec'`, occA).Scan(&keptBlocked)
	if keptBlocked != 1 {
		t.Fatalf("expected historical blocked row retained, got %d", keptBlocked)
	}

	// 用例 2（多问题证据隔离）：a.py 与 b.py 两个独立 E2 问题，仅提供 a.py 的材料时 b.py 必须保持 E2。
	isoDir := t.TempDir()
	cmdA := strings.ReplaceAll(cmdPy, "echo_text", "echo_a")
	cmdB := strings.ReplaceAll(cmdPy, "echo_text", "echo_b")
	testA := strings.ReplaceAll(testPy, "from cmd_helper import echo_text", "from a import echo_a")
	testA = strings.ReplaceAll(testA, "echo_text(", "echo_a(")
	for name, body := range map[string]string{"a.py": cmdA, "b.py": cmdB, "test_a.py": testA} {
		if err := os.WriteFile(filepath.Join(isoDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	projIso := &store.Project{RootPath: isoDir, Name: "iso-audit", AllowedPaths: []string{"."}, DeniedPaths: []string{".git"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, projIso) }); err != nil {
		t.Fatal(err)
	}
	revIso, err := workspace.CreateRevision(ctx, db, projIso)
	if err != nil {
		t.Fatal(err)
	}
	stIso, err := auditSvc.StartFullAudit(ctx, AuditPipelineRequest{
		Plan:          audit.AuditPlanRequest{ProjectID: projIso.ProjectID, RevisionID: revIso.RevisionID, Scene: audit.SceneFull},
		Model:         model,
		RunPatchProof: true,
		PoCImage:      "python:3.12-slim",
	})
	if err != nil {
		t.Fatal(err)
	}
	tIso1 := waitAuditDone(t, db, stIso.TaskID, 60*time.Second)
	if tIso1.State != "partial" {
		t.Fatalf("expected iso task partial before specs, got %+v", tIso1)
	}
	var isoOccA, isoOccB string
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT occurrence_id, file_path FROM finding_occurrences WHERE task_id = ? AND evidence_level = 'E2'`, stIso.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, fp string
		if rows.Scan(&id, &fp) == nil {
			if fp == "a.py" {
				isoOccA = id
			} else if fp == "b.py" {
				isoOccB = id
			}
		}
	}
	_ = rows.Close()
	if isoOccA == "" || isoOccB == "" {
		t.Fatalf("expected two independent E2 occurrences (a.py & b.py), got A=%q B=%q", isoOccA, isoOccB)
	}
	// 直接对 partial 态任务调用 ResumeAudit 补 isoOccA 的材料，验证 isoOccB 保持 E2 且任务仍为 partial。
	pocA := strings.ReplaceAll(pocScript, "from cmd_helper import echo_text", "from a import echo_a")
	pocA = strings.ReplaceAll(pocA, "echo_text(", "echo_a(")
	patchedA := strings.ReplaceAll(patched, "echo_text", "echo_a")
	if err := auditSvc.ResumeAudit(ctx, stIso.TaskID, model, nil, true, "python:3.12-slim", map[string]audit.PatchProofSpec{
		isoOccA: {
			OccurrenceID:      isoOccA,
			Image:             "python:3.12-slim",
			BaselineTestCmd:   []string{"python3", "-B", "test_a.py"},
			PoCFileRel:        "poc_a.py",
			PoCContent:        pocA,
			PoCCommand:        []string{"python3", "-B", "poc_a.py"},
			ExpectedPoCMarker: "VULNERABLE_INJECTED:",
			PatchFiles:        map[string]string{"a.py": patchedA},
		},
	}); err != nil {
		t.Fatal(err)
	}
	tIso2 := waitAuditDone(t, db, stIso.TaskID, 90*time.Second)
	if tIso2.State != "partial" {
		t.Fatalf("expected iso task still partial because b.py lacks spec, got %+v", tIso2)
	}
	var lvIsoA, lvIsoB string
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level FROM finding_occurrences WHERE occurrence_id = ?`, isoOccA).Scan(&lvIsoA)
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level FROM finding_occurrences WHERE occurrence_id = ?`, isoOccB).Scan(&lvIsoB)
	if lvIsoA != "E4" || lvIsoB != "E2" {
		t.Fatalf("evidence isolation violated: expected a.py=E4 b.py=E2, got A=%s B=%s", lvIsoA, lvIsoB)
	}
}

func applyAllHunksForTest(t *testing.T, ctx context.Context, mgr *gitws.Manager, projectID, taskID, actor string) {
	t.Helper()
	diffRaw, err := mgr.WorktreeDiff(ctx, projectID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	files, err := gitws.ParseGroupedDiff(diffRaw, gitws.GroupFeature)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, f := range files {
		for _, hk := range f.Hunks {
			ids = append(ids, hk.ID)
		}
	}
	selHash, err := gitws.ComputeSelectionHash(files, ids)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ApplySelectedHunks(ctx, gitws.ApplyRequest{
		ProjectID: projectID, TaskID: taskID, Actor: actor,
		Files: files, SelectedIDs: ids, ExpectedSelectionHash: selHash, ReleaseLease: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAuditPipelineRejectsWildcardPatchProofSpecs(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Set("mock", "sk-local-only"); err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close(ctx) })
	sched := scanflow.New(db, proxy, 1)
	svc := NewAuditService(db, nil, AuditRuntime{
		Scheduler: sched, Proxy: proxy, Vault: vault,
		DataDir: dataDir, NodePath: "node", RunnerPath: "runner.js",
	})
	model := ModelConfig{Provider: "mock", BaseURL: "http://127.0.0.1:1", Model: "m", API: piworker.APIOpenAI}
	if _, err := svc.StartFullAudit(ctx, AuditPipelineRequest{
		Plan:            audit.AuditPlanRequest{ProjectID: "p", RevisionID: "r", Scene: audit.SceneFull},
		Model:           model,
		RunPatchProof:   true,
		PatchProofSpecs: map[string]audit.PatchProofSpec{"*": {Image: "python:3.12-slim"}},
	}); err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("expected StartFullAudit to reject wildcard '*', got %v", err)
	}
	if err := svc.ResumeAudit(ctx, "dummy", model, nil, true, "python:3.12-slim", map[string]audit.PatchProofSpec{"*": {}}); err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("expected ResumeAudit to reject wildcard '*', got %v", err)
	}
}

func TestParseModelJSONWithSurroundingProse(t *testing.T) {
	rawHunter := "Checked `printf %s {label}` in cmd_variant.py.\n```json\n{\"candidates\":[{\"title\":\"v\",\"vuln_class\":\"command_injection\",\"file_path\":\"cmd_variant.py\",\"start_line\":3,\"end_line\":4}]}\n```\nDone."
	cands, err := parseHunterCandidates(rawHunter)
	if err != nil || len(cands) != 1 || cands[0].FilePath != "cmd_variant.py" {
		t.Fatalf("expected 1 candidate extracted from prose+fenced JSON, got %+v err=%v", cands, err)
	}
	if _, err := parseHunterCandidates("no json here {not valid}"); err == nil {
		t.Fatalf("expected invalid hunter text rejected")
	}
	rawVerifier := "After reviewing `{value}`:\n{\"verdict\":\"support\",\"supporting_refs\":[\"cmd_variant.py:4\"]}\nEnd."
	v, err := parseVerifierVerdict(rawVerifier)
	if err != nil || v.Verdict != "support" {
		t.Fatalf("expected support verdict extracted from surrounding prose, got %+v err=%v", v, err)
	}
	if _, err := parseVerifierVerdict("no verdict"); err == nil {
		t.Fatalf("expected invalid verifier text rejected")
	}
}

func TestAuditClosePausesRunningTaskAndStage4CoversE3(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "a.py"), []byte("def f(): return 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close(ctx) })
	sched := scanflow.New(db, proxy, 1)
	svc := NewAuditService(db, nil, AuditRuntime{
		Scheduler: sched, Proxy: proxy, Vault: vault,
		DataDir: dataDir, NodePath: "node", RunnerPath: "runner.js",
	})
	proj := &store.Project{RootPath: rootDir, Name: "close-pause", AllowedPaths: []string{"."}, DeniedPaths: []string{".git"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, proj) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	st, err := audit.StartStage01(ctx, db, audit.AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: audit.SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if err := sched.MarkTaskRunning(ctx, st.TaskID); err != nil {
		t.Fatal(err)
	}
	// 验证 Close() 将在途任务置为 paused(app_closed) 而非 cancelled。
	runCtx, cancel := context.WithCancel(context.Background())
	entry := &activeAuditRun{cancel: cancel}
	svc.mu.Lock()
	svc.active[st.TaskID] = entry
	svc.mu.Unlock()
	svc.wg.Go(func() {
		<-runCtx.Done()
		svc.handleAuditInterrupt(st.TaskID, entry)
	})
	svc.Close()
	taskAfter, err := db.GetTask(ctx, st.TaskID)
	if err != nil || taskAfter.State != "paused" || taskAfter.PauseReason == nil || *taskAfter.PauseReason != "app_closed" {
		t.Fatalf("expected Close() to pause task with app_closed, got %+v err=%v", taskAfter, err)
	}

	// 验证 run_patch_proof 持久化读取与 listOccurrencesByLevels 包含 E3。
	if err := svc.saveTaskConfigFields(ctx, st.TaskID, map[string]any{"run_patch_proof": true, "poc_image": "python:3.12-slim"}); err != nil {
		t.Fatal(err)
	}
	rp, img := svc.readTaskRunOptions(ctx, st.TaskID)
	if !rp || img != "python:3.12-slim" {
		t.Fatalf("expected persisted run_patch_proof=true and image, got %v %q", rp, img)
	}
	hr, err := audit.RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, st.TaskID,
		scanflow.WorkItem{ItemID: st.WorkItems[0].ItemID, TaskID: st.TaskID, FilePath: "a.py", BriefArtID: st.WorkItems[0].BriefArtID},
		nil,
		func(context.Context, audit.HunterInvocation) ([]audit.CandidateFinding, error) {
			return []audit.CandidateFinding{{Title: "e3", VulnClass: "logic", FilePath: "a.py", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE finding_occurrences SET evidence_level = 'E3' WHERE occurrence_id = ?`, hr.OccurrenceIDs[0])
		return uErr
	}); err != nil {
		t.Fatal(err)
	}
	e23, err := svc.listOccurrencesByLevels(ctx, st.TaskID, []string{"E2", "E3"})
	if err != nil || len(e23) != 1 || e23[0] != hr.OccurrenceIDs[0] {
		t.Fatalf("expected E3 occurrence included in stage 4 query, got %v err=%v", e23, err)
	}

	// 验证异构 verifier_model 配置持久化读取。
	wantVerifier := ModelConfig{Provider: "openai", BaseURL: "https://api.openai.com/v1", Model: "gpt-4o", API: piworker.APIOpenAI}
	if err := svc.saveTaskConfigFields(ctx, st.TaskID, map[string]any{"verifier_model": wantVerifier}); err != nil {
		t.Fatal(err)
	}
	if got := svc.readTaskVerifierModel(ctx, st.TaskID); got == nil || *got != wantVerifier {
		t.Fatalf("expected persisted verifier_model %+v, got %+v", wantVerifier, got)
	}

	// 验证 RefreshRevision 正式入口会自动将文件已变动的 pending/confirmed 问题标为 unchecked。
	if err := os.WriteFile(filepath.Join(rootDir, "a.py"), []byte("def f(): return 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE finding_occurrences SET disposition = 'pending' WHERE occurrence_id = ?`, hr.OccurrenceIDs[0])
		return uErr
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewProjectService(db).RefreshRevision(ctx, proj.ProjectID); err != nil {
		t.Fatal(err)
	}
	var ck, val string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT change_kind, validity FROM finding_occurrences WHERE occurrence_id = ?`, hr.OccurrenceIDs[0]).Scan(&ck, &val); err != nil {
		t.Fatal(err)
	}
	if ck != "unchecked" || val != "needs_recheck" {
		t.Fatalf("expected RefreshRevision to mark changed occurrence unchecked/needs_recheck, got %s/%s", ck, val)
	}
}

func waitAuditDone(t *testing.T, db *store.DB, taskID string, timeout time.Duration) *store.Task {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		task, err := db.GetTask(t.Context(), taskID)
		if err != nil {
			t.Fatal(err)
		}
		if task.State == "completed" || task.State == "partial" || task.State == "failed" || task.State == "cancelled" {
			return task
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for audit task %s", taskID)
	return nil
}

func locateRunnerForTest(t *testing.T) (string, string) {
	t.Helper()
	runner := filepath.Join("..", "..", "pi-runner", "dist", "index.js")
	if _, err := os.Stat(runner); err != nil {
		t.Skipf("pi-runner not built: %v", err)
	}
	absRunner, err := filepath.Abs(runner)
	if err != nil {
		t.Fatal(err)
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not found: %v", err)
	}
	return nodeBin, absRunner
}
