package coding

import (
	"context"
	"strings"
	"testing"

	"yuanjian/internal/gitws"
)

func TestClassifyReviewTierDecisionTable(t *testing.T) {
	green := CheckSummary{Executed: true, Passed: true}
	noContainer := CheckSummary{NoContainer: true}
	failed := CheckSummary{Executed: true, Passed: false}

	smallFile := []gitws.FileDiff{{
		Path:  "internal/order/math.go",
		Hunks: []gitws.Hunk{{NewStart: 1, Body: "+x := a + b\n+return x\n"}},
	}}
	// 单文件 2 行 + 检查全绿 → Tier1
	tier, _, _ := ClassifyReviewTier(smallFile, green, "coding_edit", RiskPathPolicy{})
	if tier != Tier1 {
		t.Fatalf("small verified diff = %s, want tier1", tier)
	}
	// 无容器 / 检查失败 → 禁入 Tier1，至少 Tier2
	for _, ch := range []CheckSummary{noContainer, failed} {
		tier, _, _ := ClassifyReviewTier(smallFile, ch, "coding_edit", RiskPathPolicy{})
		if tier != Tier2 {
			t.Fatalf("unchecked/failed diff = %s, want tier2", tier)
		}
	}
	// 改公共导出函数签名（即使 ≤ 30 行）→ Tier2
	exported := []gitws.FileDiff{{
		Path:  "internal/order/math.go",
		Hunks: []gitws.Hunk{{NewStart: 1, Body: "+func CalcTotal(cents int) int {\n+return cents\n+}\n"}},
	}}
	tier, _, _ = ClassifyReviewTier(exported, green, "coding_edit", RiskPathPolicy{})
	if tier != Tier2 {
		t.Fatalf("public signature change = %s, want tier2", tier)
	}
	// 500 行空白/注释与 go.sum 锁文件不虚增有效行数 → Tier1
	noise := []gitws.FileDiff{
		{Path: "go.sum", Hunks: []gitws.Hunk{{NewStart: 1, Body: strings.Repeat("+mod v1.0.0 h1:abc\n", 100)}}},
		{Path: "internal/order/comment.go", Hunks: []gitws.Hunk{{NewStart: 1, Body: strings.Repeat("+   \n+// pure comment\n", 250)}}},
	}
	tier, _, stats := ClassifyReviewTier(noise, green, "coding_edit", RiskPathPolicy{})
	if tier != Tier1 || stats.EffectiveLines != 0 {
		t.Fatalf("noise/lock diff = %s (lines=%d), want tier1 (0 lines)", tier, stats.EffectiveLines)
	}
	// 命中高风险 auth/sql/memory → Tier3
	authDiff := []gitws.FileDiff{{
		Path:  "pkg/auth/jwt.go",
		Hunks: []gitws.Hunk{{NewStart: 10, Body: "+verifyToken(tok)\n"}},
	}}
	tier, _, stats = ClassifyReviewTier(authDiff, green, "coding_edit", RiskPathPolicy{})
	if tier != Tier3 || len(stats.HighRiskTriggers) == 0 {
		t.Fatalf("auth diff = %s triggers=%+v, want tier3", tier, stats.HighRiskTriggers)
	}
	// repair 任务 → Tier3
	tier, _, _ = ClassifyReviewTier(smallFile, green, "repair", RiskPathPolicy{})
	if tier != Tier3 {
		t.Fatalf("repair task = %s, want tier3", tier)
	}
	// ≥4 个源码文件 → Tier3
	var fourFiles []gitws.FileDiff
	for _, p := range []string{"a.go", "b.go", "c.go", "d.go"} {
		fourFiles = append(fourFiles, gitws.FileDiff{Path: p, Hunks: []gitws.Hunk{{NewStart: 1, Body: "+x := 1\n"}}})
	}
	tier, _, _ = ClassifyReviewTier(fourFiles, green, "coding_edit", RiskPathPolicy{})
	if tier != Tier3 {
		t.Fatalf("4 files diff = %s, want tier3", tier)
	}
}

func TestRunGradedReviewIsolationAndReworkCap(t *testing.T) {
	ctx := t.Context()
	db, project, rev := setupCodingFixture(t)
	green := CheckSummary{Executed: true, Passed: true}
	small := []gitws.FileDiff{{Path: "main.go", Hunks: []gitws.Hunk{{NewStart: 1, Body: "+x := 1\n"}}}}

	g3, err := FlagsForGroup("G3")
	if err != nil {
		t.Fatal(err)
	}
	// Tier1 默认零模型调用
	calls := 0
	r1, err := RunGradedReview(ctx, ReviewRequest{
		DB: db, DataDir: t.TempDir(), ProjectID: project.ProjectID, RevisionID: rev.RevisionID,
		TaskKind: "coding_edit", CodingSessionID: "coding-s1", Flags: g3,
		Files: small, Checks: green,
		RunModel: func(context.Context, ReviewPromptRequest) (string, string, bool, error) {
			calls++
			return "", "", false, nil
		},
	})
	if err != nil || calls != 0 || r1.Tier != "none" {
		t.Fatalf("tier1 must skip AI review: %+v calls=%d err=%v", r1, calls, err)
	}

	// Tier3 创建全新独立 session，且连续 2 轮返工后触发 ShouldStopRework
	authDiff := []gitws.FileDiff{{Path: "pkg/auth/jwt.go", Hunks: []gitws.Hunk{{NewStart: 1, Body: "+verify(tok)\n"}}}}
	var seenReq ReviewPromptRequest
	r3, err := RunGradedReview(ctx, ReviewRequest{
		DB: db, DataDir: t.TempDir(), ProjectID: project.ProjectID, RevisionID: rev.RevisionID,
		TaskKind: "coding_edit", CodingSessionID: "coding-s1", CurrentRetryCount: MaxReworkRounds,
		Flags: g3, Files: authDiff, Checks: green,
		RunModel: func(_ context.Context, req ReviewPromptRequest) (string, string, bool, error) {
			seenReq = req
			return `{"verdict":"request_changes","duplication_findings":[],"architecture_violations":[],"leftover_dead_code":[],"security_risk_triggers":[]}`, "reviewer-model", true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if seenReq.SessionID == "" || seenReq.SessionID == "coding-s1" || !seenReq.PreferHeterogeneous {
		t.Fatalf("expected isolated heterogeneous reviewer session, got %+v", seenReq)
	}
	if r3.Tier != "full" || !r3.ShouldStopRework || r3.ArtifactID == "" {
		t.Fatalf("unexpected tier3 report: %+v", r3)
	}
}
