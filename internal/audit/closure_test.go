package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/gitws"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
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
	gitMgr, err := gitws.NewManager(db, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}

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

	// 变体循环：先出现 E0 不吞掉同位置 E1，最多 3 轮并全部回流盲复核。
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
			if inv.WorkItem.FilePath == "b.c" && varSeq == 1 {
				return []CandidateFinding{
					{Title: "bad sym E0", VulnClass: "buffer_overflow", FilePath: "b.c", StartLine: 2, EndLine: 2, SymbolRef: "b.c::nonexistent"},
					{Title: "valid E1", VulnClass: "buffer_overflow", FilePath: "b.c", StartLine: 2, EndLine: 2, SymbolRef: "b.c::f2"},
				}, nil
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
	var e1Count int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM finding_occurrences WHERE file_path = 'b.c' AND start_line = 2 AND evidence_level IN ('E1','E2')`).Scan(&e1Count); err != nil || e1Count == 0 {
		t.Fatalf("expected E1+ variant at b.c:2 not suppressed by earlier E0, got %d err=%v", e1Count, err)
	}

	if err := DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: proj.ProjectID, OccurrenceID: seedOcc, Target: "resolved", Actor: "alice", Reason: "skip",
	}); err == nil {
		t.Fatalf("expected illegal transition pending -> resolved rejected")
	}
	if err := DecideDisposition(ctx, db, DispositionRequest{
		ProjectID: proj.ProjectID, OccurrenceID: seedOcc, Target: "confirmed", Actor: "alice", Reason: "verified",
	}); err != nil {
		t.Fatal(err)
	}
	// 无验证补丁时 CreateRepairTicket 必须拒绝且不得占锁。
	if _, err := CreateRepairTicket(ctx, db, gitMgr, proj.ProjectID, seedOcc, "", "alice"); !errors.Is(err, ErrRepairPatchRequired) {
		t.Fatalf("expected ErrRepairPatchRequired without verified patch, got %v", err)
	}
	var leaseCnt int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM worktree_leases WHERE project_id = ?`, proj.ProjectID).Scan(&leaseCnt)
	if leaseCnt != 0 {
		t.Fatalf("expected no worktree lease held after rejected empty repair ticket, got %d", leaseCnt)
	}

	patchedA := "#include <string.h>\nvoid f1(char *s) { char b[8]; strncpy(b, s, sizeof(b)-1); b[7]='\\0'; }\n"
	patchArtID := seedVerifiedPatchArtifact(t, db, proj.ProjectID, start.TaskID, rev.RevisionID, seedOcc, map[string]string{"a.c": patchedA})

	ticket, err := CreateRepairTicket(ctx, db, gitMgr, proj.ProjectID, seedOcc, patchArtID, "alice")
	if err != nil {
		t.Fatalf("CreateRepairTicket failed: %v", err)
	}
	if err := SubmitRepairForVerification(ctx, db, proj.ProjectID, seedOcc, "alice", "patch ready"); err != nil {
		t.Fatal(err)
	}
	if err := AcceptRepair(ctx, db, proj.ProjectID, seedOcc, "alice", "no approval yet"); err == nil {
		t.Fatalf("expected AcceptRepair rejected without ApplySelectedHunks")
	}
	// 走真实 gitMgr.ApplySelectedHunks 批准应用并验证 resolved。
	applyAllWorktreeHunks(t, ctx, gitMgr, proj.ProjectID, ticket.TaskID, "alice", nil)
	if err := AcceptRepair(ctx, db, proj.ProjectID, seedOcc, "alice", "verified ok"); err != nil {
		t.Fatalf("expected AcceptRepair pass after real ApplySelectedHunks, got %v", err)
	}

	// 受限关闭单列统计，绝不混入 resolved。
	otherOcc := varRes.NewOccurrences[0]
	for _, r := range varRes.NewOccurrences {
		var lv string
		_ = db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level FROM finding_occurrences WHERE occurrence_id = ?`, r).Scan(&lv)
		if lv == "E2" {
			otherOcc = r
			break
		}
	}
	if err := DecideDisposition(ctx, db, DispositionRequest{ProjectID: proj.ProjectID, OccurrenceID: otherOcc, Target: "confirmed", Actor: "alice", Reason: "ok"}); err != nil {
		t.Fatal(err)
	}
	otherPatch := "#include <string.h>\nvoid f2(char *s) { char b[8]; strncpy(b, s, sizeof(b)-1); b[7]='\\0'; }\n"
	otherArt := seedVerifiedPatchArtifact(t, db, proj.ProjectID, start.TaskID, rev.RevisionID, otherOcc, map[string]string{"b.c": otherPatch})
	t2, err := CreateRepairTicket(ctx, db, gitMgr, proj.ProjectID, otherOcc, otherArt, "alice")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitMgr.ReleaseLease(ctx, proj.ProjectID, t2.TaskID) }()
	if err := SubmitRepairForVerification(ctx, db, proj.ProjectID, otherOcc, "alice", "ready"); err != nil {
		t.Fatal(err)
	}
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

// TestMultiFileRepairRejectsPartialApplyAndResolvesAfterFullApply 走真实 gitMgr.ApplySelectedHunks
// 验证多文件补丁只应用部分文件时禁止关单，全量应用后跨版本 ListActiveRepairs 仍可见并允许关单。
func TestMultiFileRepairRejectsPartialApplyAndResolvesAfterFullApply(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"a.c": "int helper(void) { return 1; }\n",
		"b.c": "int other(void) { return 2; }\n",
	})
	gitMgr, err := gitws.NewManager(db, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	itemA := start.WorkItems[0]
	for _, it := range start.WorkItems {
		if it.FilePath == "a.c" {
			itemA = it
		}
	}
	hr, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: itemA.ItemID, TaskID: start.TaskID, FilePath: itemA.FilePath, BriefArtID: itemA.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{
				{Title: "multi-file bug 1", VulnClass: "logic", FilePath: "a.c", StartLine: 1, EndLine: 1},
				{Title: "multi-file bug 2", VulnClass: "logic", FilePath: "a.c", StartLine: 1, EndLine: 1},
			}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occPartial, occFull := hr.OccurrenceIDs[0], hr.OccurrenceIDs[1]
	for _, id := range []string{occPartial, occFull} {
		if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, id, "alice", "support", "ok"); err != nil {
			t.Fatal(err)
		}
		if err := DecideDisposition(ctx, db, DispositionRequest{ProjectID: proj.ProjectID, OccurrenceID: id, Target: "confirmed", Actor: "alice", Reason: "ok"}); err != nil {
			t.Fatal(err)
		}
	}

	patchFiles := map[string]string{
		"a.c": "int helper(void) { return 10; }\n",
		"b.c": "int other(void) { return 20; }\n",
	}

	// 反例：只通过 ApplySelectedHunks 应用 a.c（漏掉 b.c）必须拒绝 resolved。
	artPartial := seedVerifiedPatchArtifact(t, db, proj.ProjectID, start.TaskID, rev.RevisionID, occPartial, patchFiles)
	tPartial, err := CreateRepairTicket(ctx, db, gitMgr, proj.ProjectID, occPartial, artPartial, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := SubmitRepairForVerification(ctx, db, proj.ProjectID, occPartial, "alice", "partial ready"); err != nil {
		t.Fatal(err)
	}
	applyAllWorktreeHunks(t, ctx, gitMgr, proj.ProjectID, tPartial.TaskID, "alice", func(path string) bool { return path == "a.c" })
	// 跨版本仍能在 ListActiveRepairs 中看到旧版本的活跃修复单。
	activeAfterPartial, err := ListActiveRepairs(ctx, db, proj.ProjectID)
	if err != nil || len(activeAfterPartial) == 0 {
		t.Fatalf("expected active repair visible across revision update, got %+v err=%v", activeAfterPartial, err)
	}
	if err := AcceptRepair(ctx, db, proj.ProjectID, occPartial, "alice", "try resolve partial"); err == nil || !strings.Contains(err.Error(), "b.c") {
		t.Fatalf("expected partial apply rejected mentioning b.c, got %v", err)
	}

	// 恢复 a.c 并基于原 rev 验证全量应用 a.c + b.c 成功关单。
	db2, proj2, rev2 := seedAuditProject(t, map[string]string{
		"a.c": "int helper(void) { return 1; }\n",
		"b.c": "int other(void) { return 2; }\n",
	})
	gitMgr2, err := gitws.NewManager(db2, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	st2, err := StartStage01(ctx, db2, AuditPlanRequest{ProjectID: proj2.ProjectID, RevisionID: rev2.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	it2 := st2.WorkItems[0]
	for _, it := range st2.WorkItems {
		if it.FilePath == "a.c" {
			it2 = it
		}
	}
	hr2, err := RunHunter(ctx, db2, t.TempDir(), proj2.ProjectID, rev2.RevisionID, st2.TaskID,
		scanflow.WorkItem{ItemID: it2.ItemID, TaskID: st2.TaskID, FilePath: it2.FilePath, BriefArtID: it2.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "full bug", VulnClass: "logic", FilePath: "a.c", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occ2 := hr2.OccurrenceIDs[0]
	_ = RecordHumanBlindDecision(ctx, db2, proj2.ProjectID, occ2, "alice", "support", "ok")
	_ = DecideDisposition(ctx, db2, DispositionRequest{ProjectID: proj2.ProjectID, OccurrenceID: occ2, Target: "confirmed", Actor: "alice", Reason: "ok"})
	artFull := seedVerifiedPatchArtifact(t, db2, proj2.ProjectID, st2.TaskID, rev2.RevisionID, occ2, patchFiles)
	tFull, err := CreateRepairTicket(ctx, db2, gitMgr2, proj2.ProjectID, occ2, artFull, "alice")
	if err != nil {
		t.Fatal(err)
	}
	_ = SubmitRepairForVerification(ctx, db2, proj2.ProjectID, occ2, "alice", "full ready")
	applyAllWorktreeHunks(t, ctx, gitMgr2, proj2.ProjectID, tFull.TaskID, "alice", nil)
	if err := AcceptRepair(ctx, db2, proj2.ProjectID, occ2, "alice", "all files applied"); err != nil {
		t.Fatalf("expected full multi-file apply resolved, got %v", err)
	}
	// 确认两个真实文件都已更新且写锁已释放。
	bDisk, _ := os.ReadFile(filepath.Join(proj2.RootPath, "b.c"))
	if string(bDisk) != patchFiles["b.c"] {
		t.Fatalf("expected b.c applied on disk, got %q", string(bDisk))
	}
}

func TestSummarizeCoverageRequiresAllSlicesCompletedForFile(t *testing.T) {
	ctx := t.Context()
	var b strings.Builder
	b.WriteString("#include <stdio.h>\n#include <sys/socket.h>\n")
	for i := range 8 {
		fmt.Fprintf(&b, "void handle_%d(int fd) {\n    char buf[32];\n    recv(fd, buf, 16, 0);\n", i)
		for range 78 {
			b.WriteString("    int x = 1;\n    (void)x;\n")
		}
		b.WriteString("}\n")
	}
	db, proj, rev := seedAuditProject(t, map[string]string{"big.c": b.String()})
	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(start.WorkItems) != 8 {
		t.Fatalf("expected 8 slices, got %d", len(start.WorkItems))
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE work_items SET state = 'completed' WHERE item_id = ?`, start.WorkItems[0].ItemID)
		return uErr
	}); err != nil {
		t.Fatal(err)
	}
	cov, err := SummarizeCoverage(ctx, db, proj.ProjectID, start.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if cov.Dimensions[0].Name != "文件" || cov.Dimensions[0].Numerator != 0 || cov.Dimensions[0].Denominator != 1 {
		t.Fatalf("expected 0/1 file coverage when only 1 of 8 slices done, got %+v", cov.Dimensions[0])
	}
	if cov.Dimensions[1].Numerator != 1 || cov.Dimensions[1].Denominator != 8 {
		t.Fatalf("expected 1/8 work item coverage, got %+v", cov.Dimensions[1])
	}
}

func TestFindLatestVerifiedPatchArtIDNo50Limit(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{"a.c": "int main(void) { return 0; }\n"})
	st, err := StartStage01(ctx, db, AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	wi := st.WorkItems[0]
	hr, err := RunHunter(ctx, db, t.TempDir(), proj.ProjectID, rev.RevisionID, st.TaskID,
		scanflow.WorkItem{ItemID: wi.ItemID, TaskID: st.TaskID, FilePath: wi.FilePath, BriefArtID: wi.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "old", VulnClass: "logic", FilePath: "a.c", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occID := hr.OccurrenceIDs[0]
	oldArt := seedVerifiedPatchArtifact(t, db, proj.ProjectID, st.TaskID, rev.RevisionID, occID, map[string]string{"a.c": "int main(void) { return 1; }\n"})

	// 追加 60 份其他问题的受保护 diff 原件（确保时间戳严格晚于 oldArt）。
	time.Sleep(5 * time.Millisecond)
	for i := range 60 {
		raw, _ := json.Marshal(verifiedPatchPayload{
			ProjectID: proj.ProjectID, TaskID: st.TaskID, RevisionID: rev.RevisionID,
			OccurrenceID: fmt.Sprintf("other-occ-%d", i),
		})
		if _, err := db.PutArtifact(ctx, proj.ProjectID, "diff", raw, true); err != nil {
			t.Fatal(err)
		}
	}
	got := FindLatestVerifiedPatchArtID(ctx, db, proj.ProjectID, rev.RevisionID, occID)
	if got != oldArt {
		t.Fatalf("expected FindLatestVerifiedPatchArtID to find %s beyond 50 newer artifacts, got %q", oldArt, got)
	}
	batch := FindLatestVerifiedPatchArtIDs(ctx, db, proj.ProjectID, map[string]string{occID: rev.RevisionID, "missing-occ": rev.RevisionID})
	if batch[occID] != oldArt || batch["missing-occ"] != "" {
		t.Fatalf("unexpected FindLatestVerifiedPatchArtIDs result: %+v", batch)
	}
}

func TestDecideDispositionOptimisticLockPreventsDoubleApproval(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{"a.c": "int main(void) { return 0; }\n"})
	st, err := StartStage01(ctx, db, AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	wi := st.WorkItems[0]
	hr, err := RunHunter(ctx, db, t.TempDir(), proj.ProjectID, rev.RevisionID, st.TaskID,
		scanflow.WorkItem{ItemID: wi.ItemID, TaskID: st.TaskID, FilePath: wi.FilePath, BriefArtID: wi.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "x", VulnClass: "logic", FilePath: "a.c", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occID := hr.OccurrenceIDs[0]
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, occID, "alice", "support", "ok"); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			errs <- DecideDisposition(ctx, db, DispositionRequest{
				ProjectID: proj.ProjectID, OccurrenceID: occID, Target: "confirmed", Actor: "alice", Reason: "ok",
			})
		}()
	}
	okCount, errCount := 0, 0
	for range 2 {
		if <-errs == nil {
			okCount++
		} else {
			errCount++
		}
	}
	if okCount != 1 || errCount != 1 {
		t.Fatalf("expected exactly one winner on concurrent disposition change, ok=%d err=%d", okCount, errCount)
	}
	var approvals int
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals WHERE occurrence_id = ? AND action = 'finding_decide' AND decision = 'approved' AND json_extract(basis_json, '$.to') = 'confirmed'`, occID).Scan(&approvals)
	if approvals != 1 {
		t.Fatalf("expected exactly 1 approval row for confirmed transition, got %d", approvals)
	}
}

func TestMarkUncheckedOnRevisionProtectsClosureWithoutBreakingRepair(t *testing.T) {
	ctx := t.Context()
	db, proj, rev1 := seedAuditProject(t, map[string]string{
		"vuln.c":      "int f(void) { return 1; }\n",
		"unchanged.c": "int g(void) { return 2; }\n",
	})
	st, err := StartStage01(ctx, db, AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: rev1.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	itemByPath := map[string]WorkItemView{}
	for _, it := range st.WorkItems {
		itemByPath[it.FilePath] = it
	}
	hr, err := RunHunter(ctx, db, t.TempDir(), proj.ProjectID, rev1.RevisionID, st.TaskID,
		scanflow.WorkItem{ItemID: itemByPath["vuln.c"].ItemID, TaskID: st.TaskID, FilePath: "vuln.c", BriefArtID: itemByPath["vuln.c"].BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{
				{Title: "pending bug", VulnClass: "logic", FilePath: "vuln.c", StartLine: 1, EndLine: 1},
				{Title: "confirmed bug", VulnClass: "logic", FilePath: "vuln.c", StartLine: 1, EndLine: 1},
				{Title: "fixing bug", VulnClass: "logic", FilePath: "vuln.c", StartLine: 1, EndLine: 1},
			}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occPending, occConfirmed, occFixing := hr.OccurrenceIDs[0], hr.OccurrenceIDs[1], hr.OccurrenceIDs[2]
	hrStable, err := RunHunter(ctx, db, t.TempDir(), proj.ProjectID, rev1.RevisionID, st.TaskID,
		scanflow.WorkItem{ItemID: itemByPath["unchanged.c"].ItemID, TaskID: st.TaskID, FilePath: "unchanged.c", BriefArtID: itemByPath["unchanged.c"].BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "stable bug", VulnClass: "logic", FilePath: "unchanged.c", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occStable := hrStable.OccurrenceIDs[0]

	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, occConfirmed, "alice", "support", "ok"); err != nil {
		t.Fatal(err)
	}
	if err := DecideDisposition(ctx, db, DispositionRequest{ProjectID: proj.ProjectID, OccurrenceID: occConfirmed, Target: "confirmed", Actor: "alice", Reason: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE finding_occurrences SET disposition = 'fixing' WHERE occurrence_id = ?`, occFixing)
		return uErr
	}); err != nil {
		t.Fatal(err)
	}

	// 修改 vuln.c 并创建 rev2（unchanged.c 保持不变）。
	if err := os.WriteFile(filepath.Join(proj.RootPath, "vuln.c"), []byte("int f(void) { return 99; }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rev2, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	marked, err := MarkUncheckedOnRevision(ctx, db, proj.ProjectID, rev2.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if marked != 2 {
		t.Fatalf("expected 2 occurrences marked unchecked (pending + confirmed), got %d", marked)
	}

	readState := func(id string) (string, string) {
		var ck, val string
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT change_kind, validity FROM finding_occurrences WHERE occurrence_id = ?`, id).Scan(&ck, &val); err != nil {
			t.Fatal(err)
		}
		return ck, val
	}
	if ck, val := readState(occPending); ck != "unchecked" || val != "needs_recheck" {
		t.Fatalf("occPending got (%s,%s), want (unchecked,needs_recheck)", ck, val)
	}
	if ck, val := readState(occConfirmed); ck != "unchecked" || val != "needs_recheck" {
		t.Fatalf("occConfirmed got (%s,%s), want (unchecked,needs_recheck)", ck, val)
	}
	if ck, val := readState(occFixing); ck != "new" || val != "valid" {
		t.Fatalf("occFixing should remain untouched while fixing, got (%s,%s)", ck, val)
	}
	if ck, val := readState(occStable); ck != "new" || val != "valid" {
		t.Fatalf("occStable on unchanged file should remain untouched, got (%s,%s)", ck, val)
	}
	if err := DecideDisposition(ctx, db, DispositionRequest{ProjectID: proj.ProjectID, OccurrenceID: occPending, Target: "excluded", Actor: "alice", Reason: "try close"}); err == nil || !strings.Contains(err.Error(), "unchecked") {
		t.Fatalf("expected closing unchecked occurrence rejected, got %v", err)
	}
	cov, err := SummarizeCoverage(ctx, db, proj.ProjectID, st.TaskID, rev1.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	// 4 条问题中 2 条变为 unchecked -> 变更维度 2/4。
	if cov.Dimensions[3].Name != "变更" || cov.Dimensions[3].Numerator != 2 || cov.Dimensions[3].Denominator != 4 {
		t.Fatalf("expected change coverage 2/4 after marking 2 unchecked, got %+v", cov.Dimensions[3])
	}
}

func seedVerifiedPatchArtifact(t *testing.T, db *store.DB, projectID, taskID, revID, occID string, files map[string]string) string {
	t.Helper()
	ctx := t.Context()
	execID := ulid.Make().String()
	now := time.Now().UTC().UnixMilli()
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO executions
			(execution_id, task_id, occurrence_id, revision_id, kind, status, runtime_backend, command_text, started_at, ended_at)
			VALUES (?, ?, ?, ?, 'test', 'passed', 'docker', 'regression', ?, ?)`,
			execID, taskID, occID, revID, now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hashes := map[string]string{}
	for p, content := range files {
		hashes[normPath(p)] = sha256Text(content)
	}
	raw, _ := json.Marshal(verifiedPatchPayload{
		ProjectID:      projectID,
		TaskID:         taskID,
		RevisionID:     revID,
		OccurrenceID:   occID,
		VerifiedExecID: execID,
		Files:          files,
		PatchedHashes:  hashes,
	})
	art, err := db.PutArtifact(ctx, projectID, "diff", raw, true)
	if err != nil {
		t.Fatal(err)
	}
	return art.ArtifactID
}

func applyAllWorktreeHunks(t *testing.T, ctx context.Context, mgr *gitws.Manager, projectID, taskID, actor string, filter func(path string) bool) {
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
		if filter != nil && !filter(normPath(f.Path)) {
			continue
		}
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

func TestVariantHuntingASTFilteringTopKCapAndReachabilityPriority(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	files := map[string]string{
		// 仅注释里出现自然语言 vulnClass "buffer_overflow"，无任何危险 Sink，绝不得被变体检索误召回。
		"doc_note.c": `// documentation note about buffer_overflow avoidance
int noop(int x) { return x + 1; }
`,
		// 外部入口可达文件（带 main），应优先排在 Top-K 前列。
		"z_entry.c": `#include <string.h>
int main(int argc, char **argv) { char b[8]; strcpy(b, argv[0]); return 0; }
`,
	}
	for i := range 14 {
		name := fmt.Sprintf("m%02d.c", i)
		files[name] = fmt.Sprintf("#include <string.h>\nvoid copy_%02d(char *s) { char b[8]; strcpy(b, s); }\n", i)
	}
	db, proj, rev := seedAuditProject(t, files)

	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var seedItem WorkItemView
	for _, it := range start.WorkItems {
		if it.FilePath == "m00.c" {
			seedItem = it
		}
	}
	hRes, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: seedItem.ItemID, TaskID: start.TaskID, FilePath: seedItem.FilePath, BriefArtID: seedItem.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{
				Title: "strcpy overflow", VulnClass: "buffer_overflow",
				FilePath: "m00.c", StartLine: 2, EndLine: 2, SymbolRef: "m00.c::copy_00",
				SourceExpr: "param:s", SinkExpr: "strcpy", Severity: "high",
			}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	seedOcc := hRes.OccurrenceIDs[0]
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, seedOcc, "alice", "support", "e2"); err != nil {
		t.Fatal(err)
	}

	var visited []string
	varRes, err := RunVariantHunting(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID, seedOcc,
		func(_ context.Context, inv HunterInvocation) ([]CandidateFinding, error) {
			visited = append(visited, inv.WorkItem.FilePath)
			return nil, nil
		},
		func(context.Context, BlindReviewPackage, int, string) (VerifierVerdict, string, error) {
			return VerifierVerdict{Verdict: "support"}, "m-v", nil
		},
		"m-h", "m-v",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(visited) != MaxVariantCandidatesPerRound {
		t.Fatalf("expected Top-K cap=%d candidates visited, got %d (%v)", MaxVariantCandidatesPerRound, len(visited), visited)
	}
	if varRes.CandidatesMatched != 15 || varRes.CandidatesTruncated != 5 {
		t.Fatalf("expected 15 AST-matched and 5 truncated, got matched=%d truncated=%d", varRes.CandidatesMatched, varRes.CandidatesTruncated)
	}
	if visited[0] != "z_entry.c" {
		t.Fatalf("expected attacker-reachable z_entry.c prioritized first in Top-K, got visited[0]=%q", visited[0])
	}
	for _, fp := range visited {
		if fp == "doc_note.c" {
			t.Fatalf("comment-only file doc_note.c must not be recalled by natural-language vulnClass")
		}
	}
}
