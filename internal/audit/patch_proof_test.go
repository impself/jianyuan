package audit

import (
	"context"
	"os"
	"path/filepath"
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
		WorkDir: proj.RootPath, Image: "python:3.12-slim", PoCCommand: []string{"python3", "poc.py"},
	})
	if err != nil || blocked.Status != "blocked" || blocked.EvidenceLevel != "E2" {
		t.Fatalf("expected blocked at E2 without container, got %+v err=%v", blocked, err)
	}
	var execStatus string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT status FROM executions WHERE occurrence_id = ? AND kind = 'patch_proof'`, occID).Scan(&execStatus); err != nil || execStatus != "blocked" {
		t.Fatalf("expected blocked execution row, got %q err=%v", execStatus, err)
	}

	// 2) 反作弊拦截：修改测试文件、删断言、空 except pass。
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
	hRes, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: cmdItem.ItemID, TaskID: start.TaskID, FilePath: cmdItem.FilePath, BriefArtID: cmdItem.BriefArtID},
		nil,
		func(ctx context.Context, _ HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{
				Title: "Shell injection in echo_text", VulnClass: "cmd_injection",
				FilePath: "cmd_helper.py", StartLine: 3, EndLine: 5, SymbolRef: "cmd_helper.py::echo_text",
			}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occID := hRes.OccurrenceIDs[0]
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, occID, "alice", "support", "confirmed"); err != nil {
		t.Fatal(err)
	}

	// PoC：若输入含 '; echo INJECTED' 被 shell 解释并输出 INJECTED，则 exit(1) 证明复现漏洞。
	pocScript := `import sys
from cmd_helper import echo_text
out = echo_text("hi; echo INJECTED")
if "INJECTED" in out and "; echo " not in out:
    print("VULNERABLE:", repr(out))
    sys.exit(1)
print("SAFE:", repr(out))
`
	patched := `import subprocess

def echo_text(value: str) -> str:
    proc = subprocess.run(["printf", "%s", value], shell=False, capture_output=True, text=True, check=True)
    return proc.stdout
`
	// 1) 验证原工作目录绝对不会被补丁改动。
	origBefore, err := os.ReadFile(filepath.Join(proj.RootPath, "cmd_helper.py"))
	if err != nil {
		t.Fatal(err)
	}

	res, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:    occID,
		ProjectID:       proj.ProjectID,
		TaskID:          start.TaskID,
		RevisionID:      rev.RevisionID,
		WorkDir:         proj.RootPath,
		Image:           "python:3.12-slim",
		BaselineTestCmd: []string{"python3", "-B", "test_ok.py"},
		PoCFileRel:      "poc_inject.py",
		PoCContent:      pocScript,
		PoCCommand:      []string{"python3", "-B", "poc_inject.py"},
		PatchFiles:      map[string]string{"cmd_helper.py": patched},
		PatchDiffText:   "-subprocess.run(f\"printf %s {value}\", shell=True)\n+subprocess.run([\"printf\", \"%s\", value], shell=False)\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "proved" || res.EvidenceLevel != "E4" || res.PatchArtID == "" {
		t.Fatalf("expected Python command injection proved at E4, got %+v", res)
	}
	origAfter, _ := os.ReadFile(filepath.Join(proj.RootPath, "cmd_helper.py"))
	if string(origBefore) != string(origAfter) {
		t.Fatalf("RunPatchProof must never mutate original workspace directory")
	}

	// 2) 验证构建型项目缺少构建产物时禁止晋升 E4。
	hRes2, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: cmdItem.ItemID, TaskID: start.TaskID, FilePath: cmdItem.FilePath, BriefArtID: cmdItem.BriefArtID},
		nil,
		func(ctx context.Context, _ HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "Missing build artifact", VulnClass: "buffer_overflow", FilePath: "cmd_helper.py", StartLine: 1, EndLine: 2}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occ2 := hRes2.OccurrenceIDs[0]
	_ = RecordHumanBlindDecision(ctx, db, proj.ProjectID, occ2, "alice", "support", "ok")
	missingBuild, err := RunPatchProof(ctx, db, runner, PatchProofSpec{
		OccurrenceID:     occ2,
		ProjectID:        proj.ProjectID,
		TaskID:           start.TaskID,
		RevisionID:       rev.RevisionID,
		WorkDir:          proj.RootPath,
		Image:            "python:3.12-slim",
		BuildCommand:     []string{"python3", "-c", "print('no binary emitted')"},
		BuildArtifactRel: "build/missing.bin",
		PoCCommand:       []string{"python3", "-c", "import sys; sys.exit(1)"},
	})
	if err != nil || missingBuild.Status != "failed" || missingBuild.EvidenceLevel != "E2" {
		t.Fatalf("expected missing build artifact blocked from E4, got %+v err=%v", missingBuild, err)
	}
}
