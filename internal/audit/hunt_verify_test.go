package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/knowledge"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/workspace"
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
					// 编造不存在行号，必须被 Go 拦在 E0 且 validity=needs_recheck。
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
	goodOcc, fakeOcc := hRes.OccurrenceIDs[0], hRes.OccurrenceIDs[1]
	if hRes.EvidenceMap[goodOcc] != "E1" || hRes.EvidenceMap[fakeOcc] != "E0" {
		t.Fatalf("unexpected evidence map: %+v", hRes.EvidenceMap)
	}

	// E0 条目既禁止盲复核，也禁止通过人工裁决支持直升 E2，且必须保持 needs_recheck。
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, fakeOcc, "alice", "support", "override"); err == nil {
		t.Fatalf("expected E0 direct promotion to E2 rejected")
	}
	var fakeValidity, fakeLevel string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT validity, evidence_level FROM finding_occurrences WHERE occurrence_id = ?`, fakeOcc).Scan(&fakeValidity, &fakeLevel); err != nil || fakeValidity != "needs_recheck" || fakeLevel != "E0" {
		t.Fatalf("expected fakeOcc stuck at needs_recheck/E0, got %s/%s err=%v", fakeValidity, fakeLevel, err)
	}
	if _, err := RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: fakeOcc, DataDir: dataDir,
		RunVerifier: func(context.Context, BlindReviewPackage, int, string) (VerifierVerdict, string, error) {
			return VerifierVerdict{Verdict: "support"}, "model-v", nil
		},
	}); err == nil {
		t.Fatalf("expected blind review rejected on E0 occurrence")
	}

	// 跨项目人工裁决与详情读取均必须被拒绝。
	if err := RecordHumanBlindDecision(ctx, db, "other-project", goodOcc, "alice", "support", "cross"); err == nil {
		t.Fatalf("expected cross-project RecordHumanBlindDecision rejected")
	}
	if _, err := GetBlindReviewDetail(ctx, db, "other-project", goodOcc); err == nil {
		t.Fatalf("expected cross-project GetBlindReviewDetail rejected")
	}

	// 模拟第 1 轮成功、第 2 轮失败后重试续跑：只跑第 2 轮，不重调第 1 轮且不撞 UNIQUE 约束。
	roundCalls := map[int]int{}
	_, err = RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: goodOcc, DataDir: dataDir, HunterModel: "model-h", VerifierModel: "model-v", MaxRounds: 2,
		RunVerifier: func(_ context.Context, _ BlindReviewPackage, round int, _ string) (VerifierVerdict, string, error) {
			roundCalls[round]++
			if round == 1 {
				return VerifierVerdict{Verdict: "support", SupportingRefs: []string{"vuln.c:6"}}, "model-v", nil
			}
			return VerifierVerdict{}, "model-v", errors.New("transient round 2 failure")
		},
	})
	if err == nil {
		t.Fatalf("expected round 2 failure surfaced")
	}
	var sessions []string
	brDisagree, err := RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: goodOcc, DataDir: dataDir, HunterModel: "model-h", VerifierModel: "model-v", MaxRounds: 2,
		RunVerifier: func(_ context.Context, _ BlindReviewPackage, round int, sid string) (VerifierVerdict, string, error) {
			roundCalls[round]++
			sessions = append(sessions, sid)
			return VerifierVerdict{Verdict: "reject", CounterEvid: []string{"needs length check proof"}}, "model-v", nil
		},
	})
	if err != nil {
		t.Fatalf("expected round 2 resume succeed without UNIQUE conflict, got %v", err)
	}
	if roundCalls[1] != 1 || roundCalls[2] != 2 || len(sessions) != 1 || sessions[0] == hRes.SessionID {
		t.Fatalf("expected round 1 called once and only round 2 retried, calls=%v sessions=%v", roundCalls, sessions)
	}
	if !brDisagree.NeedsHuman || brDisagree.Disposition != "pending" || brDisagree.EvidenceLevel != "E1" {
		t.Fatalf("expected disagreement kept pending at E1, got %+v", brDisagree)
	}

	// 两轮分歧（support vs reject）不得沉淀为误报 L4 记忆。
	if _, err := ExtractMechanismMemory(ctx, db, dataDir, proj.ProjectID, goodOcc); err == nil {
		t.Fatalf("expected split blind review rejected from false_positive_pattern L4 memory")
	}

	// 验证真实 BlindReviewDetail 返回源码切片与两轮复核记录。
	det, err := GetBlindReviewDetail(ctx, db, proj.ProjectID, goodOcc)
	if err != nil || !strings.Contains(det.CodeSlice, "memcpy") || len(det.Reviews) != 2 {
		t.Fatalf("unexpected BlindReviewDetail: %+v err=%v", det, err)
	}

	// 哨兵隔离审计：逐字节检查落盘的 package_art_id 原件。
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

	// 人工裁决支持后晋升 E2；非 pending 状态下再次裁决必须被拒绝。
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, goodOcc, "alice", "support", "confirmed manually"); err != nil {
		t.Fatal(err)
	}
	if err := DecideDisposition(ctx, db, DispositionRequest{ProjectID: proj.ProjectID, OccurrenceID: goodOcc, Target: "confirmed", Actor: "alice", Reason: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, goodOcc, "alice", "reject", "too late"); err == nil {
		t.Fatalf("expected human blind decision rejected on non-pending occurrence")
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

func TestBlindReviewBlocksResumeOnPendingUnknownCall(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"app.py": "def run(): return 1\n",
	})
	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	wi := start.WorkItems[0]
	hr, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: wi.ItemID, TaskID: start.TaskID, FilePath: wi.FilePath, BriefArtID: wi.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "x", VulnClass: "logic", FilePath: "app.py", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	occID := hr.OccurrenceIDs[0]

	// 模拟请求已发至上游但写入 finding_reviews 前崩溃：留下 pending_reviews + model_calls(state='unknown')。
	calls := 0
	_, err = RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: occID, DataDir: dataDir, HunterModel: "m1", VerifierModel: "m2",
		RunVerifier: func(_ context.Context, _ BlindReviewPackage, _ int, sid string) (VerifierVerdict, string, error) {
			calls++
			_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
				_, iErr := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, task_id, session_id, provider, model, state, created_at)
					VALUES ('unknown-pending-1', ?, ?, 'mock', 'm2', 'unknown', ?)`, start.TaskID, sid, time.Now().UTC().UnixMilli())
				return iErr
			})
			return VerifierVerdict{}, "m2", errors.New("simulated crash before saving review row")
		},
	})
	if err == nil || calls != 1 {
		t.Fatalf("expected crash on first attempt, calls=%d err=%v", calls, err)
	}

	// 再次恢复：绝不得重发请求（calls 必须保持 1）并提示人工核实。
	_, err = RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: occID, DataDir: dataDir, HunterModel: "m1", VerifierModel: "m2",
		RunVerifier: func(context.Context, BlindReviewPackage, int, string) (VerifierVerdict, string, error) {
			calls++
			return VerifierVerdict{Verdict: "support"}, "m2", nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "unknown model call") || calls != 1 {
		t.Fatalf("expected resume blocked on unknown pending review without resend, calls=%d err=%v", calls, err)
	}
}

func TestVariantHuntingBlocksResumeOnUnknownModelCall(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"a.c": "void f1(char *s) { char b[8]; strcpy(b, s); }\n",
		"b.c": "void f2(char *s) { char b[8]; strcpy(b, s); }\n",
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
	hr, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: itemA.ItemID, TaskID: start.TaskID, FilePath: itemA.FilePath, BriefArtID: itemA.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{
				Title: "strcpy seed", VulnClass: "buffer_overflow",
				FilePath: "a.c", StartLine: 1, EndLine: 1, SinkExpr: "strcpy", Severity: "high",
			}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	seedOcc := hr.OccurrenceIDs[0]
	if err := RecordHumanBlindDecision(ctx, db, proj.ProjectID, seedOcc, "alice", "support", "e2"); err != nil {
		t.Fatal(err)
	}

	calls := 0
	_, err = RunVariantHunting(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID, seedOcc,
		func(_ context.Context, inv HunterInvocation) ([]CandidateFinding, error) {
			calls++
			// 模拟变体 Hunter 请求已发但状态未知时崩溃中断。
			_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
				_, iErr := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, task_id, session_id, provider, model, state, created_at)
					VALUES ('var-unknown-1', ?, ?, 'mock', 'm1', 'unknown', ?)`, start.TaskID, inv.SessionID, time.Now().UTC().UnixMilli())
				return iErr
			})
			return nil, errors.New("simulated crash during variant hunting")
		},
		func(context.Context, BlindReviewPackage, int, string) (VerifierVerdict, string, error) {
			return VerifierVerdict{Verdict: "support"}, "m2", nil
		}, "m1", "m2")
	if err == nil || calls != 1 {
		t.Fatalf("expected crash on first variant hunter attempt, calls=%d err=%v", calls, err)
	}

	wantItemID := "variant:" + seedOcc + ":1:a.c"
	var state, reason string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT state, COALESCE(skip_reason,'') FROM work_items WHERE item_id = ?`, wantItemID).Scan(&state, &reason); err != nil {
		t.Fatalf("expected variant work_item persisted in DB, err=%v", err)
	}
	if state != "failed" || reason != "unknown_model_call_requires_human" {
		t.Fatalf("expected failed/unknown_model_call_requires_human, got %s/%q", state, reason)
	}

	// 恢复再次调用 RunVariantHunting：必须拒绝并保持 calls == 1（严禁重发）。
	_, err = RunVariantHunting(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID, seedOcc,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			calls++
			return nil, nil
		},
		func(context.Context, BlindReviewPackage, int, string) (VerifierVerdict, string, error) {
			return VerifierVerdict{Verdict: "support"}, "m2", nil
		}, "m1", "m2")
	if err == nil || !strings.Contains(err.Error(), "unknown model call") || calls != 1 {
		t.Fatalf("expected variant resume blocked without resend, calls=%d err=%v", calls, err)
	}
}

func TestMatchRecheckTargetPrecisionAndSymbolIsolation(t *testing.T) {
	brief := WorkItemBrief{
		RecheckTargets: []RecheckTarget{
			{FindingID: "F10", FilePath: "x.py", StartLine: 10, EndLine: 10, VulnClass: "logic"},
			{FindingID: "F14", FilePath: "x.py", StartLine: 14, EndLine: 14, VulnClass: "logic"},
			{FindingID: "FSYM1", FilePath: "y.py", StartLine: 10, EndLine: 12, VulnClass: "logic", SymbolRef: "y.py::fn_a"},
		},
	}
	// 无符号同文件近距：候选第 14 行必须优先精确匹配 F14 而非抢占 F10。
	got := matchRecheckTarget(CandidateFinding{FilePath: "x.py", StartLine: 14, EndLine: 14, VulnClass: "logic"}, brief, map[string]bool{})
	if got != "F14" {
		t.Fatalf("expected exact line match F14, got %q", got)
	}
	// 无符号第 12 行距 F10 和 F14 均 2 行（平局歧义），必须保持新问题（返回空）。
	gotTie := matchRecheckTarget(CandidateFinding{FilePath: "x.py", StartLine: 12, EndLine: 12, VulnClass: "logic"}, brief, map[string]bool{})
	if gotTie != "" {
		t.Fatalf("expected ambiguous tie to stay new, got %q", gotTie)
	}
	// 双方均有明确符号且不同，即使行距 <= 5 行也禁止误认领。
	gotDiffSym := matchRecheckTarget(CandidateFinding{FilePath: "y.py", StartLine: 11, EndLine: 12, VulnClass: "logic", SymbolRef: "y.py::fn_b"}, brief, map[string]bool{})
	if gotDiffSym != "" {
		t.Fatalf("expected different symbol never matched by proximity, got %q", gotDiffSym)
	}
	// 整批候选顺序为 [line 11, line 10] 时，精确第 10 行必须优先拿走 F10，绝不被第 11 行近距抢占。
	assigned := assignRecheckTargets([]CandidateFinding{
		{FilePath: "x.py", StartLine: 11, EndLine: 11, VulnClass: "logic"},
		{FilePath: "x.py", StartLine: 10, EndLine: 10, VulnClass: "logic"},
	}, brief)
	if assigned[1] != "F10" {
		t.Fatalf("expected exact line 10 candidate assigned F10 even when line 11 appears first, got %v", assigned)
	}
}

func TestVariantWorkItemNotClaimedByStage2AfterRestart(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"main.c": "int main(void) { return 0; }\n",
	})
	st, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	s := scanflow.New(db, nil, 8)
	if err := s.RunWorkItems(ctx, st.TaskID, func(ctx context.Context, _ string, it scanflow.WorkItem) error {
		_, _, rErr := db.ReadArtifact(ctx, it.BriefArtID)
		return rErr
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStage(ctx, st.TaskID, "stage5"); err != nil {
		t.Fatal(err)
	}
	const varID = "variant:seed:1:main.c"
	if _, err := ensureVariantWorkItem(ctx, db, varID, st.TaskID, "main.c"); err != nil {
		t.Fatal(err)
	}

	restarted := scanflow.New(db, nil, 8)
	rep, err := restarted.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.RequeuedItems != 0 {
		t.Fatalf("expected stage 5 variant work item excluded from stage 2 requeue, got requeued=%d", rep.RequeuedItems)
	}
	var state, reason string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT state, COALESCE(skip_reason,'') FROM work_items WHERE item_id = ?`, varID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || reason != "interrupted_stage5_variant" {
		t.Fatalf("expected failed/interrupted_stage5_variant, got %s/%q", state, reason)
	}
	if err := restarted.RunWorkItems(ctx, st.TaskID, func(_ context.Context, _ string, it scanflow.WorkItem) error {
		t.Fatalf("stage 2 must not claim stage 5 variant work item %s", it.ItemID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// 无未知模型调用的中断变体项在阶段 5 可安全置回 running 续跑。
	skip, err := ensureVariantWorkItem(ctx, db, varID, st.TaskID, "main.c")
	if err != nil || skip {
		t.Fatalf("expected interrupted variant item resumable without skip, skip=%v err=%v", skip, err)
	}
}

func TestExtractVariantKeywordsFromModelExpressions(t *testing.T) {
	kws := buildVariantKeywords("command_injection", `subprocess.run(f"printf %s {value}", shell=True, capture_output=True)`, `param:value`)
	want := []string{"subprocess.run", "command_injection"}
	if strings.Join(kws, ",") != strings.Join(want, ",") {
		t.Fatalf("expected %v, got %v", want, kws)
	}
	kws2 := buildVariantKeywords("buffer_overflow", "strcpy(buf, s)", "sys.argv[1]")
	if strings.Join(kws2, ",") != "strcpy,sys.argv,buffer_overflow" {
		t.Fatalf("unexpected keywords for strcpy/sys.argv: %v", kws2)
	}
}

func TestCheckPendingReviewSessionUnknownFailsClosed(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{"a.c": "int main(void) { return 0; }\n"})
	// 1) 任务不存在时必须返回错误（禁止放行）。
	if err := checkPendingReviewSessionUnknown(ctx, db, "missing-task-id", "occ-1"); err == nil {
		t.Fatalf("expected fail-closed error when task does not exist")
	}
	// 2) config_json 损坏时必须返回错误（禁止放行或覆盖）。
	st, err := StartStage01(ctx, db, AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE tasks SET config_json = '{corrupt' WHERE task_id = ?`, st.TaskID)
		return uErr
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkPendingReviewSessionUnknown(ctx, db, st.TaskID, "occ-1"); err == nil {
		t.Fatalf("expected fail-closed error when task config_json is corrupt")
	}
}

func TestVerifierToolsProofObligationsL3ContextAndEarlyStopHonesty(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"auth.py": `def verify_admin(user):
    return user.role == "admin"
`,
		"orders.py": `from flask import request
from auth import verify_admin

def delete_order():
    oid = request.args.get("id")
    # missing verify_admin check
    return execute_delete(oid)

def execute_delete(oid):
    return oid
`,
	})
	// 注入一条本项目已激活的 L3 业务知识，验证阶段 0-1 自动合并并在盲复核中提供中性业务背景。
	if _, err := knowledge.SaveEntry(ctx, db, filepath.Join(dataDir, "knowledge", proj.ProjectID), &proj.ProjectID, &knowledge.Document{
		ID: "l3_orders_auth", Layer: "L3", Scope: "project", Title: "订单删除权限边界",
		Body: "仅 admin 角色允许调用 orders.py::delete_order 删除任意租户订单。",
	}, "active"); err != nil {
		t.Fatal(err)
	}

	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var orderItem WorkItemView
	for _, it := range start.WorkItems {
		if it.FilePath == "orders.py" {
			orderItem = it
		}
	}
	if orderItem.ItemID == "" || orderItem.Brief == nil || !strings.Contains(orderItem.Brief.BusinessDoc, "订单删除权限边界") {
		t.Fatalf("expected active L3 business context auto-merged into WorkItemBrief, got %+v", orderItem.Brief)
	}

	const sentinel = "HUNTER_PRIVATE_REASONING_SENTINEL"
	wi := scanflow.WorkItem{
		ItemID: orderItem.ItemID, TaskID: start.TaskID, FilePath: orderItem.FilePath,
		Tier: orderItem.Tier, RiskScore: orderItem.RiskScore, BriefArtID: orderItem.BriefArtID,
	}
	hRes, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, start.TaskID, wi, nil,
		func(hctx context.Context, inv HunterInvocation) ([]CandidateFinding, error) {
			// 连续 4 次空搜索不得重置空转计数器，必须触发 stale_no_new_evidence 并落盘到 work_items.skip_reason。
			for i := range 4 {
				_, _ = inv.CallTool(hctx, "search_code", json.RawMessage(`{"query":"never_exists_token_`+string(rune('a'+i))+`"}`))
			}
			return []CandidateFinding{{
				Title:           "未授权删除任意订单",
				VulnClass:       "broken_access_control",
				FilePath:        "orders.py",
				StartLine:       4,
				EndLine:         7,
				SymbolRef:       "orders.py::delete_order",
				Trace:           []string{"request.args.get", "delete_order", "execute_delete"},
				BusinessContext: "仅 admin 角色可删除订单",
				Reachability:    "经 Flask 路由直接调用 delete_order，无前置中间件拦截",
				BusinessImpact:  "普通登录用户可越权删除任意租户历史订单，造成不可逆业务数据丢失",
				AnalysisSteps:   []string{"1. 定位入口 delete_order", "2. 追踪 oid 到 execute_delete", "3. 核对未调用 auth.verify_admin"},
				Preconditions:   "攻击者可访问 delete_order 接口",
				Reasoning:       sentinel,
				Severity:        "medium",
			}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if hRes.StopReason != "stale_no_new_evidence" {
		t.Fatalf("expected empty search_code queries to trigger stale_no_new_evidence, got %q", hRes.StopReason)
	}
	// 标为 completed 后，SummarizeCoverage 必须诚实揭露提前停止项，不粉饰为充分完成。
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE work_items SET state = 'completed' WHERE item_id = ?`, orderItem.ItemID)
		return uErr
	}); err != nil {
		t.Fatal(err)
	}
	cov, err := SummarizeCoverage(ctx, db, proj.ProjectID, start.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	foundStopGap := false
	for _, d := range cov.Dimensions {
		if d.Name == "A/B/C 工作项" && strings.Contains(strings.Join(d.GapReasons, ";"), "提前停止") {
			foundStopGap = true
		}
	}
	if !foundStopGap {
		t.Fatalf("expected early-stop gap reported in coverage summary, got %+v", cov.Dimensions)
	}

	occID := hRes.OccurrenceIDs[0]
	// 1) 第 1 轮 Verifier 用只读工具跨文件读取 auth.py 与 L3 业务文档；故意在 reachability 编造越界行号 orders.py:999 并自填 support，
	// Go 必须将其降级为 unknown 并将最终裁决强制判为 insufficient（并触发第 2 轮）。
	// 2) 第 2 轮全部 5 项证明义务有效代码引用 proven -> Go 裁决为 support，但因两轮分歧(insufficient vs support)保持待人工裁决。
	var toolReadAuth, toolReadBiz bool
	br, err := RunBlindReview(ctx, db, BlindReviewRequest{
		OccurrenceID: occID, DataDir: dataDir, HunterModel: "m1", VerifierModel: "m2", MaxRounds: 1,
		RunVerifierWithTools: func(vctx context.Context, pkg BlindReviewPackage, round int, _ string, callTool HunterToolExec) (VerifierVerdict, string, error) {
			if !strings.Contains(pkg.BusinessContext, "订单删除权限边界") {
				t.Fatalf("expected neutral L3 business_context in BlindReviewPackage, got %q", pkg.BusinessContext)
			}
			if strings.Contains(pkg.BusinessContext, sentinel) || strings.Contains(pkg.CodeSlice, sentinel) {
				t.Fatalf("hunter sentinel leaked into BlindReviewPackage")
			}
			if round == 1 {
				outAuth, err := callTool(vctx, "read_code_slice", json.RawMessage(`{"path":"auth.py","start_line":1,"end_line":2}`))
				if err == nil && strings.Contains(outAuth, "verify_admin") {
					toolReadAuth = true
				}
				outBiz, err := callTool(vctx, "read_business_doc", json.RawMessage(`{}`))
				if err == nil && strings.Contains(outBiz, "订单删除权限边界") {
					toolReadBiz = true
				}
				return VerifierVerdict{
					Verdict: "support",
					Obligations: []ProofObligation{
						{ID: "reachability", Status: "proven", CodeRefs: []string{"orders.py:999"}, Note: "越界伪造行号"},
						{ID: "input_control", Status: "proven", CodeRefs: []string{"orders.py:5"}},
						{ID: "guard_absence", Status: "proven", CodeRefs: []string{"auth.py:1-2"}},
						{ID: "flaw_trigger", Status: "proven", CodeRefs: []string{"orders.py:7"}},
						{ID: "business_impact", Status: "proven", CodeRefs: []string{"orders.py:4-7"}},
					},
				}, "m2", nil
			}
			return VerifierVerdict{
				Verdict:             "support",
				ReachabilityCheck:   "外部请求直接到达 orders.py:4 delete_order",
				BusinessImpactCheck: "可越权删除任意租户订单",
				AnalysisProcess:     "调用 read_code_slice 核对 auth.py:1-2，确认 delete_order 未执行 verify_admin",
				Obligations: []ProofObligation{
					{ID: "reachability", Status: "proven", CodeRefs: []string{"orders.py:4"}},
					{ID: "input_control", Status: "proven", CodeRefs: []string{"orders.py:5"}},
					{ID: "guard_absence", Status: "proven", CodeRefs: []string{"auth.py:1-2", "orders.py:6"}},
					{ID: "flaw_trigger", Status: "proven", CodeRefs: []string{"orders.py:7"}},
					{ID: "business_impact", Status: "proven", CodeRefs: []string{"orders.py:4-7"}, Note: "违反订单权限边界"},
				},
			}, "m2", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !toolReadAuth || !toolReadBiz {
		t.Fatalf("expected verifier to invoke read_code_slice & read_business_doc, auth=%v biz=%v", toolReadAuth, toolReadBiz)
	}
	if len(br.Verdicts) != 2 || br.Verdicts[0] != "insufficient" || br.Verdicts[1] != "support" || !br.NeedsHuman {
		t.Fatalf("expected round1=insufficient(forged line rejected), round2=support, needsHuman=true; got %+v", br)
	}

	// 验证 BlindReviewDetail 完整透出业务背景、可达性、业务影响、分析过程与逐轮证明义务。
	detail, err := GetBlindReviewDetail(ctx, db, proj.ProjectID, occID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.BusinessContext == "" || detail.Reachability == "" || detail.BusinessImpact == "" || len(detail.AnalysisSteps) != 3 {
		t.Fatalf("expected full business/reachability/impact/steps in BlindReviewDetail, got %+v", detail)
	}
	if len(detail.Reviews) != 2 || len(detail.Reviews[1].Obligations) != 5 || detail.Reviews[1].AnalysisProcess == "" {
		t.Fatalf("expected obligations and analysis_process in BlindReviewDetail reviews, got %+v", detail.Reviews)
	}
}

func TestHunterToolGuardConcurrentCalls(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"a.py": "def f():\n    return 1\n\ndef g():\n    return 2\n",
	})
	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{EnableSemgrep: false})
	if err != nil {
		t.Fatal(err)
	}
	wi := scanflow.WorkItem{
		ItemID: start.WorkItems[0].ItemID, TaskID: start.TaskID, FilePath: start.WorkItems[0].FilePath,
		Tier: start.WorkItems[0].Tier, RiskScore: start.WorkItems[0].RiskScore, BriefArtID: start.WorkItems[0].BriefArtID,
	}
	res, err := RunHunter(ctx, db, t.TempDir(), proj.ProjectID, rev.RevisionID, start.TaskID, wi, nil,
		func(hctx context.Context, inv HunterInvocation) ([]CandidateFinding, error) {
			var wg sync.WaitGroup
			for i := range 12 {
				wg.Go(func() {
					switch i % 3 {
					case 0:
						_, _ = inv.CallTool(hctx, "read_code_slice", json.RawMessage(`{"path":"a.py","start_line":1,"end_line":3}`))
					case 1:
						_, _ = inv.CallTool(hctx, "read_code_slice", json.RawMessage(`{"path":"a.py","start_line":4,"end_line":5}`))
					default:
						_, _ = inv.CallTool(hctx, "find_symbol", json.RawMessage(`{"query":"f","limit":5}`))
					}
				})
			}
			wg.Wait()
			return nil, nil
		})
	if err != nil {
		t.Fatalf("concurrent RunHunter failed: %v", err)
	}
	if res.StepsUsed == 0 || res.StepsUsed > MaxHunterSteps {
		t.Fatalf("unexpected concurrent StepsUsed=%d (max=%d)", res.StepsUsed, MaxHunterSteps)
	}
}

func TestVerifyCandidateSourceUniqueNestedScope(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"routes.py": "def init(app):\n    @app.route('/x')\n    def handler_post():\n        return 'ok'\n",
		"dup.py":    "def a():\n    def shared():\n        return 1\n\ndef b():\n    def shared():\n        return 2\n",
	})
	if _, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{EnableSemgrep: false}); err != nil {
		t.Fatal(err)
	}
	scope, err := workspace.ScopeOf(proj)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := workspace.ReadManifest(ctx, db, rev)
	if err != nil {
		t.Fatal(err)
	}
	manifestMap := map[string]string{}
	for _, f := range manifest {
		manifestMap[f.Path] = f.SHA256
	}
	lockedScope := scope.WithRevisionFiles(manifestMap)

	lv, _, note := verifyCandidateSource(ctx, db, lockedScope, rev.RevisionID, manifestMap, CandidateFinding{
		FilePath: "routes.py", StartLine: 3, EndLine: 4, SymbolRef: "routes.py::handler_post",
	})
	if lv != "E1" || note != "verified_e1_nested_scope" {
		t.Fatalf("expected unique nested scope promoted to E1, got %s (%s)", lv, note)
	}
	lv, _, note = verifyCandidateSource(ctx, db, lockedScope, rev.RevisionID, manifestMap, CandidateFinding{
		FilePath: "dup.py", StartLine: 2, EndLine: 3, SymbolRef: "dup.py::shared",
	})
	if lv != "E0" || !strings.HasPrefix(note, "symbol_not_found:") {
		t.Fatalf("expected ambiguous nested scope rejected to E0, got %s (%s)", lv, note)
	}
}
