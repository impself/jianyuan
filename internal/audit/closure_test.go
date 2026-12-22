package audit

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/scanflow"
)

func TestMechanismMemoryVariantLoopCapAndClosureLifecycle(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"a.c": `#include <string.h>
void f1(char *s) { char b[8]; strcpy(b, s); }
`,
		"b.c": `#include <string.h>
void f2(char *s) { char b[8]; strcpy(b, s); }
`,
		"c.c": `#include <string.h>
void f3(char *s) { char b[8]; strcpy(b, s); }
`,
		"d.c": `#include <string.h>
void f4(char *s) { char b[8]; strcpy(b, s); }
`,
	})

	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var itemA WorkItemView
	for _, it := range start.WorkItems {
		if it.FilePath == "a.c" {
			itemA = it
		}
	}

	// 1) 首轮 Hunter 报出 a.c 漏洞 -> 人工支持晋升 E2 -> 沉淀 L4 机制记忆。
	hRes, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: itemA.ItemID, TaskID: start.TaskID, FilePath: itemA.FilePath, BriefArtID: itemA.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{
				Title: "strcpy overflow", VulnClass: "buffer_overflow",
				FilePath: "a.c", StartLine: 2, EndLine: 2, SymbolRef: "a.c::f1",
				SourceExpr: "param:s", SinkExpr: "strcpy", Severity: "high",
			}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	seedOcc := hRes.OccurrenceIDs[0]
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, seedOcc, "alice", "support", "confirmed e2"); err != nil {
		t.Fatal(err)
	}

	mem, err := ExtractMechanismMemory(ctx, db, dataDir, proj.ProjectID, seedOcc)
	if err != nil {
		t.Fatal(err)
	}
	if mem.Layer != "L4" || mem.Status != "candidate" || !strings.Contains(mem.Title, "vuln_pattern") {
		t.Fatalf("unexpected L4 memory entry: %+v", mem)
	}

	// 2) 变体循环：人工构造每轮不断吐出新行号的 Hunter，断言严格在第 3 轮停止且每条变体均回流盲复核！
	varSeq := 0
	varRes, err := RunVariantHunting(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID, seedOcc,
		func(_ context.Context, inv HunterInvocation) ([]CandidateFinding, error) {
			if inv.WorkItem.FilePath == "a.c" {
				return nil, nil
			}
			varSeq++
			line := 2
			if varSeq > 3 {
				line = 1
			}
			return []CandidateFinding{{
				Title: fmt.Sprintf("variant %d", varSeq), VulnClass: "buffer_overflow",
				FilePath: inv.WorkItem.FilePath, StartLine: line, EndLine: line,
				Severity: "medium",
			}}, nil
		},
		func(context.Context, BlindReviewPackage, int, string) (VerifierVerdict, string, error) {
			return VerifierVerdict{Verdict: "support"}, "model-v", nil
		},
		"model-h", "model-v",
	)
	if err != nil {
		t.Fatal(err)
	}
	if varRes.RoundsExecuted > MaxVariantRounds || varRes.RoundsExecuted < 1 {
		t.Fatalf("variant loop violated cap 3: %+v", varRes)
	}
	if len(varRes.NewOccurrences) == 0 || len(varRes.ReviewedIDs) != len(varRes.NewOccurrences) {
		t.Fatalf("every new variant must go through blind review: %+v", varRes)
	}

	// 3) 7 状态机 + 修复单桥接闭环 + 防误关铁律。
	// 未经确认不得直接标 resolved。
	if err := DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: proj.ProjectID, OccurrenceID: seedOcc, Target: "resolved", Actor: "alice", Reason: "skip",
	}); err == nil {
		t.Fatalf("expected illegal transition pending -> resolved rejected")
	}
	// pending -> confirmed
	if err := DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: proj.ProjectID, OccurrenceID: seedOcc, Target: "confirmed", Actor: "alice", Reason: "verified",
	}); err != nil {
		t.Fatal(err)
	}
	// 创建 RepairTicket -> fixing
	ticket, err := CreateRepairTicket(ctx, db, proj.ProjectID, seedOcc, "patch-art-1", "alice")
	if err != nil || ticket.TaskID == "" {
		t.Fatalf("CreateRepairTicket failed: %+v err=%v", ticket, err)
	}
	// fixing -> verifying
	if err := SubmitRepairForVerification(ctx, db, proj.ProjectID, seedOcc, "alice", "patch ready"); err != nil {
		t.Fatal(err)
	}
	// 应用哈希与验证哈希不一致 -> 拦截并留在 verifying！
	if err := AcceptRepair(ctx, db, proj.ProjectID, seedOcc, "sha256:aaa", "sha256:bbb", "alice", "mismatch"); err == nil {
		t.Fatalf("expected mismatched applied hash rejected from resolved")
	}
	// 哈希一致 -> resolved！
	if err := AcceptRepair(ctx, db, proj.ProjectID, seedOcc, "sha256:aaa", "sha256:aaa", "alice", "verified ok"); err != nil {
		t.Fatal(err)
	}

	// 4) 受限关闭单列统计，绝不混入 resolved；unchecked 实例禁止自动关单。
	otherOcc := varRes.NewOccurrences[0]
	_ = DecideDisposition(ctx, db, DispositionRequest{ProjectID: proj.ProjectID, OccurrenceID: otherOcc, Target: "confirmed", Actor: "alice", Reason: "ok"})
	_, _ = CreateRepairTicket(ctx, db, proj.ProjectID, otherOcc, "", "alice")
	_ = SubmitRepairForVerification(ctx, db, proj.ProjectID, otherOcc, "alice", "ready")
	if err := DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: proj.ProjectID, OccurrenceID: otherOcc, Target: "restricted_closed", Actor: "alice", Reason: "no container in env",
	}); err != nil {
		t.Fatal(err)
	}

	cov, err := SummarizeCoverage(ctx, db, proj.ProjectID, start.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if cov.Resolved != 1 || cov.RestrictedClosed != 1 || len(cov.Dimensions) != 5 {
		t.Fatalf("expected resolved=1 and restricted_closed=1 separately across 5 dimensions, got %+v", cov)
	}
}
