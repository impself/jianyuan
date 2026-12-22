package main

import (
	"strings"
	"testing"
)

func TestSummarizeJointPassUsesStrictLogicalAND(t *testing.T) {
	doc := resultDoc{
		Group: "G0",
		Model: "m",
		Tasks: []taskEntry{
			{TaskID: "t1", FirstPass: true, TotalTokens: 100, WallMs: 1000, ModelCallStates: []string{"settled"}, HygieneReview: &hygieneReview{
				Reviewed: true, NoRedundancy: false, NoUnrelatedChanges: true, ReusedExisting: true,
			}},
			{TaskID: "t2", FirstPass: false, TotalTokens: 100, WallMs: 1000, ModelCallStates: []string{"settled"}, HygieneReview: &hygieneReview{
				Reviewed: true, NoRedundancy: true, NoUnrelatedChanges: true, ReusedExisting: true,
			}},
		},
	}
	doc.Summary.AllModelCallsSettled = true
	s := summarize(doc)
	if s.FirstPass != 1 || s.NoRedundancy != 1 || s.JointPass != 0 || !s.AllSettled {
		t.Fatalf("joint pass must be strict AND per task: %+v", s)
	}
	// 任一任务含 sending 调用时，独立复算必须判为未全结算。
	doc.Tasks[0].ModelCallStates = []string{"settled", "sending"}
	if summarize(doc).AllSettled {
		t.Fatal("expected sending call state to mark group unsettled")
	}
}

func TestReworkNeedsIndependentFirstExecution(t *testing.T) {
	old := summarize(resultDoc{Tasks: []taskEntry{{FirstPass: true, ReworkCount: 1}}})
	if !old.MissingFirst || old.FirstPass != 0 || !strings.Contains(comparePair("review", groupStats{}, old).Verdict, "首次候选") {
		t.Fatalf("missing first evidence was counted: %+v", old)
	}
}

func TestComparePairEvidenceAndRetentionGates(t *testing.T) {
	base := groupStats{Group: "G3-R", Total: 4, JointPass: 3, HygienePresent: true, AllSettled: true, AvgTokens: 10000, AvgWallMs: 20000}
	flatBurn := groupStats{Group: "G3", Total: 4, JointPass: 3, HygienePresent: true, AllSettled: true, ReviewExecuted: 2, ReviewFailures: 0, AvgTokens: 12000, AvgWallMs: 25000}
	if c := comparePair("分级 AI 评审增量", base, flatBurn); !strings.Contains(c.Verdict, "未满足保留条件") {
		t.Fatalf("flat quality +20%% tokens must not pass keep rule: %+v", c)
	}

	unsettled := groupStats{Group: "G3", Total: 4, JointPass: 4, HygienePresent: true, AllSettled: false, ReviewExecuted: 2, AvgTokens: 10000, AvgWallMs: 20000}
	if c := comparePair("分级 AI 评审增量", base, unsettled); !strings.Contains(c.Verdict, "未结算") {
		t.Fatalf("unsettled calls must yield insufficient evidence: %+v", c)
	}

	badReview := groupStats{Group: "G3", Total: 4, JointPass: 4, HygienePresent: true, AllSettled: true, ReviewExecuted: 1, ReviewFailures: 2, AvgTokens: 10000, AvgWallMs: 20000}
	if c := comparePair("分级 AI 评审增量", base, badReview); !strings.Contains(c.Verdict, "评审失败") {
		t.Fatalf("review failures must yield insufficient evidence: %+v", c)
	}

	badReuse := groupStats{Group: "G2R", Total: 4, JointPass: 4, HygienePresent: true, AllSettled: true, ReuseToolCalls: 4, ReuseToolSuccess: 1, AvgTokens: 10000, AvgWallMs: 20000}
	if c := comparePair("复用引导增量", base, badReuse); !strings.Contains(c.Verdict, "复用工具") {
		t.Fatalf("low reuse tool success rate must yield insufficient evidence: %+v", c)
	}

	validGain := groupStats{Group: "G2R", Total: 4, JointPass: 4, HygienePresent: true, AllSettled: true, ReuseToolCalls: 5, ReuseToolSuccess: 5, AvgTokens: 12500, AvgWallMs: 24000}
	if c := comparePair("复用引导增量", base, validGain); !strings.HasPrefix(c.Verdict, "保留") {
		t.Fatalf("expected keep verdict for valid +1 joint pass within cost cap: %+v", c)
	}
}
