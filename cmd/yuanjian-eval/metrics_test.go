package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeTempArt(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestJointPassRejectsDisjointFailures(t *testing.T) {
	dir := t.TempDir()
	art := makeTempArt(t, dir, "evidence.log")

	makeTasks := func(disjoint bool) []codingTaskEntry {
		out := make([]codingTaskEntry, 12)
		for i := range 12 {
			tier := "legacy"
			if i < 4 {
				tier = "regular"
			}
			first, noRed := true, true
			if disjoint {
				// 11/12 首次过（第 0 题失败），11/12 无冗余（第 1 题失败） -> 交集 10/12 = 83.33%！
				if i == 0 {
					first = false
				}
				if i == 1 {
					noRed = false
				}
			}
			out[i] = codingTaskEntry{
				TaskID: fmt.Sprintf("T-%02d", i), Tier: tier,
				FirstPass: first, NoRedundancy: noRed,
				TotalTokens: 1000, WallMs: 5000, ReworkCount: 0,
				AllCallsSettled: true, HygieneReviewed: true, HasFirstEvidence: true,
				RawArtifactPath: art,
			}
		}
		return out
	}

	g0 := codingGroupPayload{Group: "G0", Tasks: makeTasks(true)}
	g3Disjoint := codingGroupPayload{Group: "G3", Tasks: makeTasks(true)}
	mFail, _ := computeCodingM04("python", []codingGroupPayload{g0, g3Disjoint}, true)
	if mFail.Status != statusFail || mFail.Numerator != 10 || mFail.Denominator != 12 {
		t.Fatalf("expected disjoint 10/12 FAIL, got %+v", mFail)
	}

	// G3 全过 12/12 相对 G0 10/12：联合合格率 >= 90% 且 +2 题支配优势，Token/墙钟未超限 -> PASS！
	g3Pass := codingGroupPayload{Group: "G3", Tasks: makeTasks(false)}
	mPass, deltas := computeCodingM04("python", []codingGroupPayload{g0, g3Pass}, true)
	if mPass.Status != statusPass || mPass.Numerator != 12 || len(deltas) != 1 || deltas[0].Status != statusPass {
		t.Fatalf("expected 12/12 vs 10/12 PASS, got metric=%+v deltas=%+v", mPass, deltas)
	}
}

func TestInsufficientEvidenceAndZeroDenominatorRejected(t *testing.T) {
	// 空样本分母为 0 必须判 EVIDENCE_INSUFFICIENT，绝不判 PASS。
	secMetrics := computeSecurityMetrics("c", nil, map[string]evalObsRecord{}, true)
	for _, m := range secMetrics {
		if m.Status != statusInsufficient {
			t.Fatalf("expected %s EVIDENCE_INSUFFICIENT on empty input, got %+v", m.Code, m)
		}
	}
	m05 := computeSimpleRateMetric("M05", "cross", "interrupt", 10, 1.0, nil, map[string]evalObsRecord{}, true)
	if m05.Status != statusInsufficient {
		t.Fatalf("expected M05 EVIDENCE_INSUFFICIENT, got %+v", m05)
	}
	m04, _ := computeCodingM04("cpp", nil, true)
	if m04.Status != statusInsufficient {
		t.Fatalf("expected M04 EVIDENCE_INSUFFICIENT, got %+v", m04)
	}
}

func TestSecurityMetricsM01M02M03AndEvalDBRoundTrip(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	art := makeTempArt(t, dir, "raw.json")

	var cases []evalCaseRecord
	var obs []evalObsRecord
	// 20 support（19 support + 1 insufficient），20 reject（19 reject + 1 false positive），5 insufficient
	for i := range 20 {
		id := fmt.Sprintf("sup-%02d", i)
		verdict := "support"
		if i == 19 {
			verdict = "insufficient" // 计入 M01 分母！
		}
		cases = append(cases, evalCaseRecord{CaseID: id, Category: "security", GoldLabel: "support", InputSHA256: "sha256:a"})
		obs = append(obs, evalObsRecord{CaseID: id, TaskID: "t1", SystemVerdict: verdict, EvidenceLevel: "E2", RawArtifactPath: art})
	}
	for i := range 20 {
		id := fmt.Sprintf("rej-%02d", i)
		verdict := "reject"
		if i == 19 {
			verdict = "support" // 1/20 = 5.00% 恰好命中 <=5%
		}
		cases = append(cases, evalCaseRecord{CaseID: id, Category: "security", GoldLabel: "reject", InputSHA256: "sha256:b"})
		obs = append(obs, evalObsRecord{CaseID: id, TaskID: "t1", SystemVerdict: verdict, EvidenceLevel: "E2", RawArtifactPath: art})
	}
	for i := range 5 {
		id := fmt.Sprintf("ins-%02d", i)
		cases = append(cases, evalCaseRecord{CaseID: id, Category: "security", GoldLabel: "insufficient", InputSHA256: "sha256:c"})
		obs = append(obs, evalObsRecord{CaseID: id, TaskID: "t1", SystemVerdict: "insufficient", EvidenceLevel: "E1", RawArtifactPath: art})
	}
	// 30 去重引用全部核实
	var refs []string
	for i := range 30 {
		refs = append(refs, fmt.Sprintf("src/f.c:%d", i+1))
	}
	cases = append(cases, evalCaseRecord{CaseID: "ref-all", Category: "ref", GoldLabel: "verified", InputSHA256: "sha256:d", RequiredRefs: refs})
	obs = append(obs, evalObsRecord{CaseID: "ref-all", TaskID: "t1", SystemVerdict: "verified", EvidenceLevel: "E2", RawArtifactPath: art})

	db, err := openEvalDB(filepath.Join(dir, "isolated"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()

	evalID, err := db.importBundle(ctx, evalBundle{
		Run:          evalRunRecord{AppSHA256: "deadbeef", Language: "python", ProjectRef: "demo", RevisionID: "r1"},
		Cases:        cases,
		Observations: obs,
	})
	if err != nil {
		t.Fatal(err)
	}
	loadedCases, loadedObs, err := db.loadCasesAndObs(ctx, evalID)
	if err != nil {
		t.Fatal(err)
	}
	res := computeSecurityMetrics("python", loadedCases, loadedObs, true)
	if res[0].Status != statusPass || res[0].Numerator != 38 || res[0].Denominator != 40 {
		t.Fatalf("unexpected M01: %+v", res[0])
	}
	if res[1].Status != statusPass || res[1].Numerator != 1 || res[1].Denominator != 20 {
		t.Fatalf("unexpected M02: %+v", res[1])
	}
	if res[2].Status != statusPass || res[2].Numerator != 30 || res[2].Denominator != 30 {
		t.Fatalf("unexpected M03: %+v", res[2])
	}
	if err := db.saveMetrics(ctx, evalID, res, "tester"); err != nil {
		t.Fatal(err)
	}
	md := renderEvalMarkdown(evalReport{AppSHA256: "deadbeef", EvalDir: dir, OverallPass: true, Metrics: res})
	if !strings.Contains(md, "M01") || !strings.Contains(md, "M03") {
		t.Fatalf("unexpected markdown output:\n%s", md)
	}
}
