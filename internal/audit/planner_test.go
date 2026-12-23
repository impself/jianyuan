package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestPlannerZeroLLMFormulaTiersAndBusinessWeight(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"net.c": `
#include <string.h>
#include <sys/socket.h>
int main(int fd) {
    char buf[16];
    int n = recv(fd, buf, 128, 0);
    memcpy(buf, buf, n);
    return 0;
}
`,
		"internal/payment/settle.py": `
def settle(amount):
    return amount + 1
`,
		"internal/util/math.py": `
def add(a, b):
    return a + b
`,
	})

	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID:     proj.ProjectID,
		RevisionID:    rev.RevisionID,
		Scene:         SceneBusiness,
		BusinessDoc:   "资金结算敏感目录：`internal/payment/` 必须严格校验金额。",
		EnableSemgrep: false,
	}, analyzer.AnalyzeOpts{EnableSemgrep: false})
	if err != nil {
		t.Fatal(err)
	}
	if start.Preview.TierACount < 1 {
		t.Fatalf("expected vuln net.c to enter tier A, preview=%+v", start.Preview)
	}
	byPath := map[string]WorkItemView{}
	for _, w := range start.WorkItems {
		byPath[w.FilePath] = w
	}
	if byPath["net.c"].Tier != "A" {
		t.Fatalf("expected net.c tier A, got %+v", byPath["net.c"])
	}
	pay := byPath["internal/payment/settle.py"]
	if pay.Brief == nil || pay.Brief.Risk.BusinessWeight != 1.0 || pay.Tier != "B" {
		t.Fatalf("expected payment file business_weight=1.0 and tier B, got %+v", pay)
	}
	if byPath["internal/util/math.py"].Tier != "C" {
		t.Fatalf("expected internal/util/math.py tier C, got %+v", byPath["internal/util/math.py"])
	}
	var calls int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls`).Scan(&calls); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("stage 0-1 must make 0 LLM calls, got %d", calls)
	}
	tasks, err := ListAuditTasks(ctx, db, proj.ProjectID)
	if err != nil || len(tasks) != 1 || tasks[0].TotalItems != 3 {
		t.Fatalf("ListAuditTasks mismatch: %+v err=%v", tasks, err)
	}
	listed, err := ListWorkItems(ctx, db, start.TaskID)
	if err != nil || len(listed) != 3 || listed[0].Tier != "A" {
		t.Fatalf("ListWorkItems mismatch: %+v err=%v", listed, err)
	}
}

func TestPlannerSingleEntryReachabilityBoundaryAndPreviewScope(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"main.c": `int main(int argc, char **argv) { return argc; }
`,
		"pay/fee.c": `int fee(int x) { return x; }
`,
		"payment/charge.c": `
#include <string.h>
void charge(char *s) { char b[8]; strcpy(b, s); }
`,
	})

	// 1) 单入口 main.c 必须识别为可达（30 分），至少入 B 档（绝不进可跳过 C 档）。
	pMain, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneChange, TargetPaths: []string{"main.c"},
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if pMain.FileCount != 1 || !pMain.Items[0].Risk.AttackerReachable || pMain.Items[0].Risk.ReachabilityScore != 30 || pMain.Items[0].Tier == "C" {
		t.Fatalf("expected main.c entry reachable with 30 score and non-C tier, got %+v", pMain.Items[0])
	}
	// 局部预览统计不得混入未选中的 payment/charge.c。
	if pMain.TotalSinks != 0 || pMain.TotalEntrypoints != 1 {
		t.Fatalf("expected scoped preview stats only for main.c, got %+v", pMain)
	}

	// 2) 选择目录 "pay" 不得误选前缀相似的 "payment/"。
	pPay, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneChange, TargetPaths: []string{"pay"},
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pPay.Items) != 1 || pPay.Items[0].FilePath != "pay/fee.c" {
		t.Fatalf("expected directory filter 'pay' to exclude 'payment/', got %+v", pPay.Items)
	}
}

func TestPlannerGitChangedFilesNoRevisionAndRecheckInheritance(t *testing.T) {
	ctx := t.Context()
	// 1) 无 Revision 项目返回 ErrNoRevision。
	emptyDB, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = emptyDB.Close() })
	noRevProj := &store.Project{RootPath: t.TempDir(), Name: "no-rev", AllowedPaths: []string{"."}, DeniedPaths: []string{".git"}}
	if err := emptyDB.WriteTx(ctx, func(tx *sql.Tx) error { return emptyDB.CreateProject(ctx, tx, noRevProj) }); err != nil {
		t.Fatal(err)
	}
	if _, err := PreviewAudit(ctx, emptyDB, AuditPlanRequest{ProjectID: noRevProj.ProjectID, Scene: SceneFull}, analyzer.AnalyzeOpts{}); !errors.Is(err, ErrNoRevision) {
		t.Fatalf("expected ErrNoRevision before revision locked, got %v", err)
	}

	// 2) 真实 Git 仓库未提交变更自动取范围。
	db, proj, _ := seedAuditProject(t, map[string]string{
		"a.py": "def f(): return 1\n",
		"b.py": "def g(): return 2\n",
	})
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", proj.RootPath, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %s (%v)", args, string(out), err)
		}
	}
	runGit("init")
	runGit("add", ".")
	runGit("commit", "-m", "init")
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE projects SET is_git_repo = 1 WHERE project_id = ?`, proj.ProjectID)
		return uErr
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj.RootPath, "b.py"), []byte("def g(): return 42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	revGit, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	chg, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: revGit.RevisionID, Scene: SceneChange,
	}, analyzer.AnalyzeOpts{})
	if err != nil || chg.FileCount != 1 || chg.Items[0].FilePath != "b.py" {
		t.Fatalf("expected git status auto-detect b.py, got %+v err=%v", chg, err)
	}

	// 3) 跨版本复查继承原 finding_id 并标记 persisted/regressed（且跨项目隔离）。
	start, err := StartStage01(ctx, db, AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: revGit.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	itemB := start.WorkItems[0]
	for _, it := range start.WorkItems {
		if it.FilePath == "b.py" {
			itemB = it
		}
	}
	dataDir := t.TempDir()
	hr1, err := RunHunter(ctx, db, dataDir, proj.ProjectID, revGit.RevisionID, start.TaskID,
		scanflow.WorkItem{ItemID: itemB.ItemID, TaskID: start.TaskID, FilePath: itemB.FilePath, BriefArtID: itemB.BriefArtID},
		nil,
		func(_ context.Context, _ HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "orig", VulnClass: "logic", FilePath: "b.py", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	var origFindingID string
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT finding_id FROM finding_occurrences WHERE occurrence_id = ?`, hr1.OccurrenceIDs[0]).Scan(&origFindingID)

	stRecheck, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: revGit.RevisionID, Scene: SceneRecheck, FindingIDs: []string{origFindingID},
	}, analyzer.AnalyzeOpts{})
	if err != nil || len(stRecheck.WorkItems) != 1 || stRecheck.WorkItems[0].Brief.RecheckFindingID != origFindingID {
		t.Fatalf("expected recheck brief carrying original finding_id, got %+v err=%v", stRecheck, err)
	}
	ri := stRecheck.WorkItems[0]
	hr2, err := RunHunter(ctx, db, dataDir, proj.ProjectID, revGit.RevisionID, stRecheck.TaskID,
		scanflow.WorkItem{ItemID: ri.ItemID, TaskID: stRecheck.TaskID, FilePath: ri.FilePath, BriefArtID: ri.BriefArtID},
		nil,
		func(_ context.Context, _ HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{{Title: "still here", VulnClass: "logic", FilePath: "b.py", StartLine: 1, EndLine: 1}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	var fid2, ck2 string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT finding_id, change_kind FROM finding_occurrences WHERE occurrence_id = ?`, hr2.OccurrenceIDs[0]).Scan(&fid2, &ck2); err != nil || fid2 != origFindingID || ck2 != "persisted" {
		t.Fatalf("expected inherited finding_id=%s persisted, got %s/%s err=%v", origFindingID, fid2, ck2, err)
	}
}

func TestPlannerSplitsLargeFileByEntrypoints(t *testing.T) {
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

	preview, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull,
	}, analyzer.AnalyzeOpts{EnableSemgrep: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Items) != 8 {
		t.Fatalf("expected 650+ line 8-entry file split into 8 sub work_items, got %d", len(preview.Items))
	}
	seen := map[string]bool{}
	for _, it := range preview.Items {
		if it.EntrySymbol == "" || !it.Brief.SplitFromLarge {
			t.Fatalf("sub work_item missing entry_symbol or split flag: %+v", it)
		}
		seen[it.EntrySymbol] = true
	}
	for i := range 8 {
		want := fmt.Sprintf("big.c::handle_%d", i)
		if !seen[want] {
			t.Fatalf("missing entry %s in split work_items: %v", want, seen)
		}
	}
}

func TestPlannerScenesAndEmptyScopeRejected(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"a.py": "def f(): return 1\n",
		"b.py": "def g(): return 2\n",
	})

	p, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneChange, TargetPaths: []string{"a.py"},
	}, analyzer.AnalyzeOpts{})
	if err != nil || p.FileCount != 1 || p.Items[0].FilePath != "a.py" || p.Items[0].Tier != "B" {
		t.Fatalf("unexpected change scene preview: %+v err=%v", p, err)
	}
	if _, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneChange, TargetPaths: []string{".env"},
	}, analyzer.AnalyzeOpts{}); !errors.Is(err, ErrEmptyAuditScope) {
		t.Fatalf("expected ErrEmptyAuditScope for denied path, got %v", err)
	}
	if _, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneRecheck, FindingIDs: []string{"missing"},
	}, analyzer.AnalyzeOpts{}); !errors.Is(err, ErrEmptyAuditScope) {
		t.Fatalf("expected ErrEmptyAuditScope for missing recheck finding, got %v", err)
	}
}

func TestPlannerRecheckMultipleFindingsSameFileNoOverwrite(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"b.py": "def f1():\n    return 1\n\n\ndef f2():\n    return 2\n\ndef f3():\n    return 3\n",
	})
	st, err := StartStage01(ctx, db, AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	wi := st.WorkItems[0]
	hr1, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, st.TaskID,
		scanflow.WorkItem{ItemID: wi.ItemID, TaskID: st.TaskID, FilePath: wi.FilePath, BriefArtID: wi.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{
				{Title: "old 1", VulnClass: "logic", FilePath: "b.py", StartLine: 1, EndLine: 2, SymbolRef: "b.py::f1"},
				{Title: "old 2", VulnClass: "cmd_injection", FilePath: "b.py", StartLine: 5, EndLine: 6, SymbolRef: "b.py::f2"},
			}, nil
		})
	if err != nil || len(hr1.OccurrenceIDs) != 2 {
		t.Fatalf("seed 2 findings failed: %+v err=%v", hr1, err)
	}
	var fid1, fid2 string
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT finding_id FROM finding_occurrences WHERE occurrence_id = ?`, hr1.OccurrenceIDs[0]).Scan(&fid1)
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT finding_id FROM finding_occurrences WHERE occurrence_id = ?`, hr1.OccurrenceIDs[1]).Scan(&fid2)
	// 将 fid2 标记为历史已排除，验证复查时准确标为 regressed。
	_ = DecideDisposition(ctx, db, DispositionRequest{ProjectID: proj.ProjectID, OccurrenceID: hr1.OccurrenceIDs[1], Target: "excluded", Actor: "alice", Reason: "old fp"})

	stRecheck, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneRecheck, FindingIDs: []string{fid1, fid2},
	}, analyzer.AnalyzeOpts{})
	if err != nil || len(stRecheck.WorkItems) != 1 || len(stRecheck.WorkItems[0].Brief.RecheckTargets) != 2 {
		t.Fatalf("expected 2 recheck targets preserved on same file, got %+v err=%v", stRecheck, err)
	}
	ri := stRecheck.WorkItems[0]
	hr2, err := RunHunter(ctx, db, dataDir, proj.ProjectID, rev.RevisionID, stRecheck.TaskID,
		scanflow.WorkItem{ItemID: ri.ItemID, TaskID: stRecheck.TaskID, FilePath: ri.FilePath, BriefArtID: ri.BriefArtID},
		nil,
		func(context.Context, HunterInvocation) ([]CandidateFinding, error) {
			return []CandidateFinding{
				{Title: "old 1 again", VulnClass: "logic", FilePath: "b.py", StartLine: 1, EndLine: 2, SymbolRef: "b.py::f1"},
				{Title: "old 2 back", VulnClass: "cmd_injection", FilePath: "b.py", StartLine: 5, EndLine: 6, SymbolRef: "b.py::f2"},
				{Title: "brand new", VulnClass: "sql_injection", FilePath: "b.py", StartLine: 8, EndLine: 9, SymbolRef: "b.py::f3"},
			}, nil
		})
	if err != nil || len(hr2.OccurrenceIDs) != 3 {
		t.Fatalf("recheck hunter failed: %+v err=%v", hr2, err)
	}
	check := func(occ, wantFID, wantKind string) {
		var f, k string
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT finding_id, change_kind FROM finding_occurrences WHERE occurrence_id = ?`, occ).Scan(&f, &k); err != nil {
			t.Fatal(err)
		}
		if wantFID != "" && f != wantFID {
			t.Fatalf("occ %s finding_id=%s, want %s", occ, f, wantFID)
		}
		if wantFID == "" && (f == fid1 || f == fid2) {
			t.Fatalf("new finding falsely reused old id %s", f)
		}
		if k != wantKind {
			t.Fatalf("occ %s change_kind=%s, want %s", occ, k, wantKind)
		}
	}
	check(hr2.OccurrenceIDs[0], fid1, "persisted")
	check(hr2.OccurrenceIDs[1], fid2, "regressed")
	check(hr2.OccurrenceIDs[2], "", "new")
}

func TestPlannerChangeCoverageTracksDeletedFilesAndHeadMismatch(t *testing.T) {
	ctx := t.Context()
	db, proj, _ := seedAuditProject(t, map[string]string{
		"a.py": "def f(): return 1\n",
		"b.py": "def g(): return 2\n",
	})
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", proj.RootPath, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %s (%v)", args, string(out), err)
		}
	}
	runGit("init")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE projects SET is_git_repo = 1 WHERE project_id = ?`, proj.ProjectID)
		return uErr
	}); err != nil {
		t.Fatal(err)
	}
	// 修改 a.py 并删除 b.py。
	if err := os.WriteFile(filepath.Join(proj.RootPath, "a.py"), []byte("def f(): return 99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(proj.RootPath, "b.py")); err != nil {
		t.Fatal(err)
	}
	revNew, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	st, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: revNew.RevisionID, Scene: SceneChange,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Preview.ChangedFiles) != 2 || len(st.Preview.UncheckableChangedFiles) != 1 || st.Preview.UncheckableChangedFiles[0] != "b.py" {
		t.Fatalf("expected raw changed=2 and uncheckable=[b.py], got %+v", st.Preview)
	}
	// 完成唯一存在的工作项 a.py，变更覆盖必须为 1/2（绝不是 1/1）。
	_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE work_items SET state = 'completed' WHERE item_id = ?`, st.WorkItems[0].ItemID)
		return uErr
	})
	cov, err := SummarizeCoverage(ctx, db, proj.ProjectID, st.TaskID, revNew.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	changeDim := cov.Dimensions[3]
	if changeDim.Name != "变更" || changeDim.Numerator != 1 || changeDim.Denominator != 2 || !strings.Contains(strings.Join(changeDim.GapReasons, " "), "b.py") {
		t.Fatalf("expected change coverage 1/2 naming deleted b.py, got %+v", changeDim)
	}
	// 指定 BaseRef=HEAD 对比未提交的 a.py，必须告警 revision_head_mismatch。
	pMismatch, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: revNew.RevisionID, Scene: SceneChange, BaseRef: "HEAD", TargetPaths: []string{"a.py"},
	}, analyzer.AnalyzeOpts{})
	if err != nil || !strings.Contains(pMismatch.HeadMismatch, "revision_head_mismatch") {
		t.Fatalf("expected head mismatch warning when revision differs from HEAD, got %+v err=%v", pMismatch, err)
	}
}

func TestPlannerDirectoryAndFileChangeCoverageConsistent(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"pay/copy.c": "int copy_amt(int x) { return x; }\n",
		"other.c":    "int noop(void) { return 0; }\n",
	})
	check := func(targets []string) CoverageDimension {
		st, err := StartStage01(ctx, db, AuditPlanRequest{
			ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneChange, TargetPaths: targets,
		}, analyzer.AnalyzeOpts{})
		if err != nil {
			t.Fatalf("targets=%v StartStage01 err=%v", targets, err)
		}
		for _, wi := range st.WorkItems {
			if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
				_, uErr := tx.ExecContext(ctx, `UPDATE work_items SET state = 'completed' WHERE item_id = ?`, wi.ItemID)
				return uErr
			}); err != nil {
				t.Fatal(err)
			}
		}
		cov, err := SummarizeCoverage(ctx, db, proj.ProjectID, st.TaskID, rev.RevisionID)
		if err != nil {
			t.Fatal(err)
		}
		return cov.Dimensions[3]
	}
	dirDim := check([]string{"pay"})
	fileDim := check([]string{"pay/copy.c"})
	if dirDim.Name != "变更" || dirDim.Numerator != 1 || dirDim.Denominator != 1 {
		t.Fatalf("expected directory target 'pay' change coverage 1/1, got %+v", dirDim)
	}
	if fileDim.Numerator != dirDim.Numerator || fileDim.Denominator != dirDim.Denominator {
		t.Fatalf("expected dir and file change coverage consistent, dir=%+v file=%+v", dirDim, fileDim)
	}
}

func TestVerifyRevisionMatchesHeadRefIgnoresCRLF(t *testing.T) {
	ctx := t.Context()
	db, proj, _ := seedAuditProject(t, map[string]string{"a.py": "def f():\n    return 1\n"})
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", proj.RootPath, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "core.autocrlf=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %s (%v)", args, string(out), err)
		}
	}
	runGit("init")
	runGit("add", ".")
	runGit("commit", "-m", "init")
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, uErr := tx.ExecContext(ctx, `UPDATE projects SET is_git_repo = 1 WHERE project_id = ?`, proj.ProjectID)
		return uErr
	}); err != nil {
		t.Fatal(err)
	}
	// 模拟 Windows CRLF 行尾变化（语义内容与 Git LF HEAD 一致），不应误报 revision_head_mismatch。
	if err := os.WriteFile(filepath.Join(proj.RootPath, "a.py"), []byte("def f():\r\n    return 1\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	revCRLF, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: revCRLF.RevisionID, Scene: SceneChange, BaseRef: "HEAD", TargetPaths: []string{"a.py"},
	}, analyzer.AnalyzeOpts{})
	if err != nil || p.HeadMismatch != "" {
		t.Fatalf("expected no head mismatch when only CRLF/LF differs, got headMismatch=%q err=%v", p.HeadMismatch, err)
	}
}

func TestPlannerCrossFileContextSharedSecurityHubsAndBusinessAggregation(t *testing.T) {
	ctx := t.Context()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"auth/guard.py": `def verify_jwt(token):
    if not token:
        raise PermissionError("missing")
    return {"role": "user"}
`,
		"orders/create.py": `from flask import request
from auth.guard import verify_jwt

def create_order():
    verify_jwt(request.headers.get("Authorization"))
    return "created"
`,
		"orders/refund.py": `from flask import request
from auth.guard import verify_jwt

def refund_order():
    verify_jwt(request.headers.get("Authorization"))
    return "refunded"
`,
		"utils/math.py": `def add(a, b):
    return a + b
`,
	})

	bizDoc := `# 订单核心业务规则
- orders/ 目录接口必须统一经由 auth/guard.py::verify_jwt 鉴权
- 退款操作不得突破订单实付金额上限`
	start, err := StartStage01(ctx, db, AuditPlanRequest{
		ProjectID:   proj.ProjectID,
		RevisionID:  rev.RevisionID,
		Scene:       SceneBusiness,
		BusinessDoc: bizDoc,
	}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]WorkItemView{}
	for _, it := range start.WorkItems {
		byPath[it.FilePath] = it
	}
	createItem := byPath["orders/create.py"]
	if createItem.Brief == nil {
		t.Fatalf("expected brief for orders/create.py")
	}
	// 1) SharedSecurityHubs 应自动识别高频公共安全组件 auth/guard.py::verify_jwt 且不含 utils/math.py。
	foundAuthHub := false
	for _, hub := range createItem.Brief.SharedSecurityHubs {
		if hub.FilePath == "auth/guard.py" && strings.Contains(hub.SymbolRef, "verify_jwt") {
			if hub.Category != "auth" || hub.InDegree < 2 || !strings.Contains(hub.Excerpt, "PermissionError") || hub.FileHash == "" {
				t.Fatalf("unexpected auth hub metadata: %+v", hub)
			}
			foundAuthHub = true
		}
		if hub.FilePath == "utils/math.py" {
			t.Fatalf("unrelated low-degree utility must not enter SharedSecurityHubs: %+v", hub)
		}
	}
	if !foundAuthHub {
		t.Fatalf("expected auth/guard.py::verify_jwt in SharedSecurityHubs, got %+v", createItem.Brief.SharedSecurityHubs)
	}

	// 2) CrossFileContext 应包含跨文件 1 跳 callee auth/guard.py::verify_jwt。
	foundCross := false
	for _, ref := range createItem.Brief.CrossFileContext {
		if ref.Direction == "callee" && ref.FilePath == "auth/guard.py" && strings.Contains(ref.SymbolRef, "verify_jwt") {
			foundCross = true
		}
	}
	if !foundCross {
		t.Fatalf("expected cross-file callee auth/guard.py::verify_jwt in CrossFileContext, got %+v", createItem.Brief.CrossFileContext)
	}

	// 3) SceneBusiness 下 RelatedFiles 应自动聚合跨文件鉴权模块与同业务面平行接口 orders/refund.py。
	if !slices.Contains(createItem.Brief.RelatedFiles, "auth/guard.py") || !slices.Contains(createItem.Brief.RelatedFiles, "orders/refund.py") {
		t.Fatalf("expected RelatedFiles to aggregate auth/guard.py and orders/refund.py, got %v", createItem.Brief.RelatedFiles)
	}

	// 4) AuditObjectives 应从业务文档结构化抽出业务检查目标。
	if len(createItem.Brief.AuditObjectives) < 2 {
		t.Fatalf("expected structured AuditObjectives extracted from business doc, got %v", createItem.Brief.AuditObjectives)
	}

	// 5) 核验修复后的 loadStaticReachabilityHint 能真实命中 symbols 表的 reachability/attacker_reachable/entry_distance 列。
	hint := loadStaticReachabilityHint(ctx, db, rev.RevisionID, "orders/create.py", "orders/create.py::create_order")
	if strings.Contains(hint, "静态可达性未知") {
		t.Fatalf("expected real static reachability from symbols table, got %q", hint)
	}
}

func seedAuditProject(t *testing.T, files map[string]string) (*store.DB, *store.Project, *store.Revision) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	proj := &store.Project{RootPath: rootDir, Name: "audit-test", AllowedPaths: []string{"."}, DeniedPaths: []string{".env", ".git", "secrets"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, proj) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	return db, proj, rev
}
