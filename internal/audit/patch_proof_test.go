package audit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/scanflow"
)

func TestPatchProofAntiCheatAndNoContainerBlocked(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"vuln.py": "def run(x): return x\n",
	})
	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	v := start.WorkItems[0]
	hRes, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: v.ItemID, TaskID: start.TaskID, FilePath: v.FilePath, BriefArtID: v.BriefArtID},
		nil,
		func(ctx context.Context, _ HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "x", VulnClass: "cmd", FilePath: "vuln.py", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occID := hRes.OccurrenceIDs[0]
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, occID, "alice", "support", "ok"); err != nil {
		t.Fatal(err)
	}

	// 1) 无容器优雅降级：返回 blocked 并保持 E2。
	blocked, err := RunPatchProof(ctx, db, nil, PatchProofSpec{
		OccurrenceID: occID, ProjectID: proj.ProjectID, TaskID: start.TaskID, RevisionID: rev.RevisionID,
		Image: "python:3.12-slim", PoCCommand: []string{"python3", "poc.py"}, ExpectedPoCMarker: "VULN_HIT",
	})
	if err != nil || blocked.Status != "blocked" || blocked.EvidenceLevel != "E2" {
		t.Fatalf("expected blocked at E2 without container, got %+v err=%v", blocked, err)
	}
	var execStatus string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT status FROM executions WHERE occurrence_id = ? AND kind = 'patch_proof'`, occID).Scan(&execStatus); err != nil || execStatus != "blocked" {
		t.Fatalf("expected blocked execution row, got %q err=%v", execStatus, err)
	}

	// 2) 跨项目/错版本校验拒绝执行。
	if _, err := RunPatchProof(ctx, db, nil, PatchProofSpec{
		OccurrenceID: occID, ProjectID: "wrong-project",
	}); err == nil {
		t.Fatalf("expected project_id mismatch rejected")
	}
	if _, err := RunPatchProof(ctx, db, nil, PatchProofSpec{
		OccurrenceID: occID, RevisionID: "wrong-rev",
	}); err == nil {
		t.Fatalf("expected revision_id mismatch rejected")
	}

	// 3) 反作弊拦截：修改测试文件、删断言、空 except pass。
	if err := CheckPatchAntiCheat(map[string]string{"tests/test_app.py": "pass"}, ""); err == nil {
		t.Fatalf("expected test file edit rejected")
	}
	if err := CheckPatchAntiCheat(map[string]string{"app.py": "ok"}, "-self.assertEqual(1, 2)\n"); err == nil {
		t.Fatalf("expected removed assertion rejected")
	}
	if err := CheckPatchAntiCheat(map[string]string{"app.py": "ok"}, "+except Exception: pass\n"); err == nil {
		t.Fatalf("expected empty except pass rejected")
	}
}

func TestPatchProofPythonContainerEndToEndE2ToE4(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"cmd_helper.py": `import subprocess

def echo_text(value: str) -> str:
    proc = subprocess.run(f"printf %s {value}", shell=True, capture_output=True, text=True, check=True)
    return proc.stdout
`,
		"test_ok.py": `import unittest
from cmd_helper import echo_text

class SmokeTest(unittest.TestCase):
    def test_plain(self):
        self.assertEqual(echo_text("hello"), "hello")

if __name__ == "__main__":
    unittest.main()
`,
		".env": "SECRET_DO_NOT_COPY=1\n",
	})
	runner, err := sandbox.NewRunner(db, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	if sandbox.DetectRuntime(ctx, "").Backend == sandbox.BackendNone {
		t.Skip("no Docker/Podman runtime available")
	}

	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var cmdItem WorkItemView
	for _, it := range start.WorkItems {
		if it.FilePath == "cmd_helper.py" {
			cmdItem = it
		}
	}
	makeE2 := func(title string) string {
		hRes, hErr := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
			scanflow.WorkItem{ItemID: cmdItem.ItemID, TaskID: start.TaskID, FilePath: cmdItem.FilePath, BriefArtID: cmdItem.BriefArtID},
			nil,
			func(ctx context.Context, _ HunterInvocation) ([]CandidateFinding, error) {
				return []CandidateFinding{{
					Title: title, VulnClass: "cmd_injection",
					FilePath: "cmd_helper.py", StartLine: 3, EndLine: 5, SymbolRef: "cmd_helper.py::echo_text",
				}}, nil
			})
		if hErr != nil {
			t.Fatal(hErr)
		}
		id := hRes.OccurrenceIDs[0]
		if dErr := RecordHumanBlindDecision(ctx, db, proj.ProjectID, id, "alice", "support", "confirmed"); dErr != nil {
			t.Fatal(dErr)
		}
		return id
	}

	occID := makeE2("Shell injection in echo_text")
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
	origBefore, err := os.ReadFile(filepath.Join(proj.RootPath, "cmd_helper.py"))
	if err != nil {
		t.Fatal(err)
	}

	// 1) 正向 E2 -> E4（含真实基线回归、ExpectedPoCMarker 核实、Go 自算 Diff 与 patched_hashes）。
	res, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:      occID,
		ProjectID:         proj.ProjectID,
		TaskID:            start.TaskID,
		RevisionID:        rev.RevisionID,
		Image:             "python:3.12-slim",
		BaselineTestCmd:   []string{"python3", "-B", "test_ok.py"},
		PoCFileRel:        "poc_inject.py",
		PoCContent:        pocScript,
		PoCCommand:        []string{"python3", "-B", "poc_inject.py"},
		ExpectedPoCMarker: "VULNERABLE_INJECTED:",
		PatchFiles:        map[string]string{"cmd_helper.py": patched},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "proved" || res.EvidenceLevel != "E4" || res.PatchArtID == "" || res.PatchedHashes["cmd_helper.py"] == "" {
		t.Fatalf("expected Python command injection proved at E4 with patched hash, got %+v", res)
	}
	origAfter, _ := os.ReadFile(filepath.Join(proj.RootPath, "cmd_helper.py"))
	if string(origBefore) != string(origAfter) {
		t.Fatalf("RunPatchProof must never mutate original workspace directory")
	}

	// 2) 环境失败（ModuleNotFoundError）退出码 1 不得误升 E3。
	occEnv := makeE2("Env error must not promote")
	envFail, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:      occEnv,
		Image:             "python:3.12-slim",
		PoCCommand:        []string{"python3", "-c", "import definitely_missing_pkg_xyz"},
		ExpectedPoCMarker: "VULNERABLE_INJECTED:",
	})
	if err != nil || envFail.Status != "failed" || envFail.EvidenceLevel != "E2" {
		t.Fatalf("expected env error rejected from E3, got %+v err=%v", envFail, err)
	}

	// 3) 缺少 BaselineTestCmd 时有补丁也不得升 E4（停留在 repro_only / E3）。
	occNoBase := makeE2("Missing baseline test")
	noBase, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:      occNoBase,
		Image:             "python:3.12-slim",
		PoCFileRel:        "poc_inject.py",
		PoCContent:        pocScript,
		PoCCommand:        []string{"python3", "-B", "poc_inject.py"},
		ExpectedPoCMarker: "VULNERABLE_INJECTED:",
		PatchFiles:        map[string]string{"cmd_helper.py": patched},
	})
	if err != nil || noBase.Status != "repro_only" || noBase.EvidenceLevel != "E3" || noBase.Reason != "baseline_test_cmd_required_for_e4" {
		t.Fatalf("expected missing BaselineTestCmd capped at E3 repro_only, got %+v err=%v", noBase, err)
	}

	// 4) 编译型项目缺少 BuildArtifactRel 或缺失产物时禁止晋升 E4。
	occBuild := makeE2("Missing build artifact rel")
	noArtRel, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:      occBuild,
		Image:             "python:3.12-slim",
		BuildCommand:      []string{"python3", "-c", "print('noop')"},
		ExpectedPoCMarker: "VULNERABLE_INJECTED:",
		PoCCommand:        []string{"python3", "-c", "print('VULNERABLE_INJECTED:'); import sys; sys.exit(1)"},
	})
	if err != nil || noArtRel.Status != "rejected" || noArtRel.Reason != "build_artifact_rel_required" {
		t.Fatalf("expected missing BuildArtifactRel rejected, got %+v err=%v", noArtRel, err)
	}

	missingBuild, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:      occBuild,
		Image:             "python:3.12-slim",
		BuildCommand:      []string{"python3", "-c", "print('no binary emitted')"},
		BuildArtifactRel:  "build/missing.bin",
		ExpectedPoCMarker: "VULNERABLE_INJECTED:",
		PoCCommand:        []string{"python3", "-c", "import sys; sys.exit(1)"},
	})
	if err != nil || missingBuild.Status != "failed" || missingBuild.EvidenceLevel != "E2" {
		t.Fatalf("expected missing build artifact blocked from E4, got %+v err=%v", missingBuild, err)
	}

	// 5) 无效补丁不得升 E4（明确断言 cheatRes）；针对 denied path 和覆盖 PoC 脚本的补丁必须 rejected。
	occCheat := makeE2("Self-computed diff anti-cheat")
	cheatRes, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:      occCheat,
		Image:             "python:3.12-slim",
		BaselineTestCmd:   []string{"python3", "-B", "test_ok.py"},
		PoCFileRel:        "poc_inject.py",
		PoCContent:        pocScript,
		PoCCommand:        []string{"python3", "-B", "poc_inject.py"},
		ExpectedPoCMarker: "VULNERABLE_INJECTED:",
		PatchFiles:        map[string]string{"cmd_helper.py": "assert False\n", "other.py": "# clean\n"},
	})
	if err != nil || cheatRes.Status != "repro_only" || cheatRes.EvidenceLevel != "E3" {
		t.Fatalf("expected invalid cheat patch stopped at E3/repro_only, got %+v err=%v", cheatRes, err)
	}
	// P0：补丁试图覆盖 PoC 脚本（即使大小写不同）必须被拒绝，严禁伪造 E4！
	overwritePoC, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:      occCheat,
		Image:             "python:3.12-slim",
		BaselineTestCmd:   []string{"python3", "-B", "test_ok.py"},
		PoCFileRel:        "poc_inject.py",
		PoCContent:        pocScript,
		PoCCommand:        []string{"python3", "-B", "poc_inject.py"},
		ExpectedPoCMarker: "VULNERABLE_INJECTED:",
		PatchFiles:        map[string]string{"PoC_Inject.PY": "raise SystemExit(0)\n"},
	})
	if err != nil || overwritePoC.Status != "rejected" || !strings.Contains(overwritePoC.Reason, "patch_must_not_overwrite_poc") || overwritePoC.EvidenceLevel != "E3" {
		t.Fatalf("expected patch overwriting PoC rejected at E3, got %+v err=%v", overwritePoC, err)
	}
	// 针对 denied path 的写入必须被拒绝
	deniedRes, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:      occCheat,
		Image:             "python:3.12-slim",
		BaselineTestCmd:   []string{"python3", "-B", "test_ok.py"},
		PoCFileRel:        "poc_inject.py",
		PoCContent:        pocScript,
		PoCCommand:        []string{"python3", "-B", "poc_inject.py"},
		ExpectedPoCMarker: "VULNERABLE_INJECTED:",
		PatchFiles:        map[string]string{"secrets/hack.py": "x = 1\n"},
	})
	if err != nil || deniedRes.Status != "rejected" || !strings.Contains(deniedRes.Reason, "patch_path_denied") {
		t.Fatalf("expected patch targeting denied path rejected, got %+v err=%v", deniedRes, err)
	}

	// 再验证真实含删断言（在源码中放入 assert 并在 PatchFiles 删除）会被自算 Diff 拦截。
	db2, proj2, rev2 := seedAuditProject(t, map[string]string{
		"guard.py": "def f(x):\n    assert x > 0\n    return x\n",
		"ok.py":    "print('ok')\n",
	})
	st2, err := StartStage01(ctx, db2, AuditPlanRequest{ProjectID: proj2.ProjectID, RevisionID: rev2.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	gItem := st2.WorkItems[0]
	for _, it := range st2.WorkItems {
		if it.FilePath == "guard.py" {
			gItem = it
		}
	}
	hr, err := RunHunter(ctx, db2, dataDir, proj2.ProjectID, rev2.RevisionID, st2.TaskID,
		scanflow.WorkItem{ItemID: gItem.ItemID, TaskID: st2.TaskID, FilePath: gItem.FilePath, BriefArtID: gItem.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "x", VulnClass: "logic", FilePath: "guard.py", StartLine: 1, EndLine: 3}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	_ = RecordHumanBlindDecision(ctx, db2, proj2.ProjectID, hr.OccurrenceIDs[0], "alice", "support", "ok")
	runner2, err := sandbox.NewRunner(db2, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	delAssert, err := RunPatchProof(ctx, db2, runner2, PatchProofSpec{
		OccurrenceID:      hr.OccurrenceIDs[0],
		Image:             "python:3.12-slim",
		BaselineTestCmd:   []string{"python3", "ok.py"},
		PoCCommand:        []string{"python3", "-c", "print('BOOM_VULN'); import sys; sys.exit(1)"},
		ExpectedPoCMarker: "BOOM_VULN",
		PatchFiles:        map[string]string{"guard.py": "def f(x):\n    return x\n"},
	})
	if err != nil || delAssert.Status != "rejected" || !strings.Contains(delAssert.Reason, "removed test assertion") {
		t.Fatalf("expected removed assertion caught by Go self-computed diff, got %+v err=%v", delAssert, err)
	}
}

func TestCheckPatchAntiCheatTestPathPrecision(t *testing.T) {
	for _, allowed := range []string{"latest_x.py", "contest.py", "attestation.go"} {
		if err := CheckPatchAntiCheat(map[string]string{allowed: "x = 1\n"}, ""); err != nil {
			t.Fatalf("expected non-test file %s allowed, got %v", allowed, err)
		}
	}
	for _, blocked := range []string{"conftest.py", "test_helper.py", "app_test.py", "tests/a.py", "pkg/test/a.py", "foo_test.go"} {
		if err := CheckPatchAntiCheat(map[string]string{blocked: "x = 1\n"}, ""); err == nil {
			t.Fatalf("expected test file %s rejected", blocked)
		}
	}
}
