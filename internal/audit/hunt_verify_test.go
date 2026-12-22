package audit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/scanflow"
)

func TestHunterVerificationGuardsAndBlindIsolationSentinel(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"vuln.c": `#include <string.h>
#include <sys/socket.h>
int main(int fd) {
    char buf[16];
    int n = recv(fd, buf, 128, 0);
    memcpy(buf, buf, n);
    return 0;
}
`,
	})

	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{EnableSemgrep: false})
	if err != nil {
		t.Fatal(err)
	}
	v := start.WorkItems[0]
	wi := scanflow.WorkItem{
		ItemID: v.ItemID, TaskID: start.TaskID, FilePath: v.FilePath,
		Tier: v.Tier, RiskScore: v.RiskScore, BriefArtID: v.BriefArtID,
	}

	const sentinel = "HUNTER_SECRET_SENTINEL_XYZ_9876"
	var staleErr error
	hRes, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID, wi, []string{"L4-prev-overflow"},
		func(hctx context.Context, inv HunterInvocation) ([]CandidateFinding, error) {
			// 验证真实只读切片工具与 4 步无新证据空转护栏。
			sliceOut, err := inv.CallTool(hctx, "read_code_slice", json.RawMessage(`{"path":"vuln.c","start_line":1,"end_line":8}`))
			if err != nil || !strings.Contains(sliceOut, "memcpy") {
				t.Fatalf("read_code_slice failed: %q err=%v", sliceOut, err)
			}
			for range 5 {
				_, staleErr = inv.CallTool(hctx, "read_code_slice", json.RawMessage(`{"path":"vuln.c","start_line":1,"end_line":8}`))
			}
			return []CandidateFinding{
				{
					Title:         "Unbounded memcpy",
					VulnClass:     "buffer_overflow",
					FilePath:      "vuln.c",
					StartLine:     5,
					EndLine:       6,
					SymbolRef:     "vuln.c::main",
					Trace:         []string{"recv", "n", "memcpy"},
					Preconditions: "remote packet length exceeds 16 bytes",
					ExploitIdea:   "send 128 bytes " + sentinel,
					Reasoning:     "I am 99% sure! " + sentinel,
					Severity:      "high",
					Confidence:    0.99,
				},
				{
					// 编造不存在行号，必须被 Go 拦在 E0。
					Title:     "Fabricated overflow",
					VulnClass: "buffer_overflow",
					FilePath:  "vuln.c",
					StartLine: 999,
					EndLine:   1005,
					Severity:  "high",
				},
			}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if staleErr == nil || hRes.StopReason != "stale_no_new_evidence" {
		t.Fatalf("expected stale_no_new_evidence stop guard, got stopReason=%q err=%v", hRes.StopReason, staleErr)
	}
	if len(hRes.OccurrenceIDs) != 2 {
		t.Fatalf("expected 2 occurrences, got %+v", hRes)
	}
	goodOcc, fakeOcc := hRes.OccurrenceIDs[0], hRes.OccurrenceIDs[1]
	if hRes.EvidenceMap[goodOcc] != "E1" {
		t.Fatalf("expected valid occurrence promoted to E1, got %s", hRes.EvidenceMap[goodOcc])
	}
	if hRes.EvidenceMap[fakeOcc] != "E0" {
		t.Fatalf("expected fabricated line range blocked at E0, got %s", hRes.EvidenceMap[fakeOcc])
	}

	// 对 E0 条目执行盲复核必须被拒绝。
	if _, err := RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: fakeOcc, DataDir: dataDir,
		RunVerifier: func(context.Context, BlindReviewPackage, int, string) (VerifierVerdict, string, error) {
			return VerifierVerdict{Verdict: "support"}, "model-v", nil
		},
	}); err == nil {
		t.Fatalf("expected blind review rejected on E0 occurrence")
	}

	// 情况 1：高危条目第 1 轮 support、第 2 轮 reject -> 分歧保持 pending，严禁多数票自动通过！
	var sessions []string
	brDisagree, err := RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: goodOcc, DataDir: dataDir, HunterModel: "model-h", VerifierModel: "model-v", MaxRounds: 2,
		RunVerifier: func(_ context.Context, pkg BlindReviewPackage, round int, sid string) (VerifierVerdict, string, error) {
			sessions = append(sessions, sid)
			if round == 1 {
				return VerifierVerdict{Verdict: "support", SupportingRefs: []string{"vuln.c:6"}}, "model-v", nil
			}
			return VerifierVerdict{Verdict: "reject", CounterEvid: []string{"needs length check proof"}}, "model-v", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !brDisagree.NeedsHuman || brDisagree.Disposition != "pending" || brDisagree.EvidenceLevel != "E1" {
		t.Fatalf("expected disagreement kept pending at E1, got %+v", brDisagree)
	}
	if len(sessions) != 2 || sessions[0] == sessions[1] || sessions[0] == hRes.SessionID {
		t.Fatalf("verifier must use fresh distinct sessions per round, got %v hunter=%s", sessions, hRes.SessionID)
	}

	// 哨兵隔离审计：逐字节检查落盘的 package_art_id 原件，绝不含 Hunter 推理/哨兵/置信度/严重度/历史意见。
	for _, artID := range brDisagree.PackageArtIDs {
		raw, _, err := db.ReadArtifact(ctx, artID)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, forbidden := range []string{sentinel, "confidence", "severity", "reasoning", "exploit_idea", "0.99", "I am 99%"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("BLIND ISOLATION VIOLATION: package_art_id %s leaked %q: %s", artID, forbidden, text)
			}
		}
	}

	// 验证异构标记已写入 finding_reviews。
	var hetero int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT is_heterogeneous FROM finding_reviews WHERE review_id = ?`, brDisagree.ReviewIDs[0]).Scan(&hetero); err != nil || hetero != 1 {
		t.Fatalf("expected is_heterogeneous=1, got %d err=%v", hetero, err)
	}

	// 人工裁决支持后晋升 E2 并记录 approvals(finding_decide)。
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, goodOcc, "alice", "support", "confirmed manually"); err != nil {
		t.Fatal(err)
	}
	var level string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level FROM finding_occurrences WHERE occurrence_id = ?`, goodOcc).Scan(&level); err != nil || level != "E2" {
		t.Fatalf("expected E2 after human support, got %q err=%v", level, err)
	}
}

func TestHunterAndBlindReviewEndToEndPythonPromoteE2(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"app.py": `import subprocess
from flask import request
def run_cmd():
    host = request.args.get("host")
    subprocess.run(f"ping {host}", shell=True)
`,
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
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{
				Title: "Command injection", VulnClass: "cmd_injection",
				FilePath: "app.py", StartLine: 4, EndLine: 5, SymbolRef: "app.py::run_cmd",
				Trace: []string{"request.args", "host", "subprocess.run"}, Severity: "medium",
			}}, nil
		})
	if err != nil || len(hRes.OccurrenceIDs) != 1 || hRes.EvidenceMap[hRes.OccurrenceIDs[0]] != "E1" {
		t.Fatalf("unexpected python hunter result: %+v err=%v", hRes, err)
	}
	br, err := RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: hRes.OccurrenceIDs[0], DataDir: dataDir, HunterModel: "m1", VerifierModel: "m2",
		RunVerifier: func(context.Context, BlindReviewPackage, int, string) (VerifierVerdict, string, error) {
			return VerifierVerdict{Verdict: "support", SupportingRefs: []string{"app.py:5"}}, "m2", nil
		},
	})
	if err != nil || br.EvidenceLevel != "E2" || br.NeedsHuman {
		t.Fatalf("expected Python E2 blind review pass, got %+v err=%v", br, err)
	}
}
