package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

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
