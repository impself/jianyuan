package audit

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"yuanjian/internal/analyzer"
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

	// 验证简报 Artifact 落盘且全程零 LLM 调用。
	if _, _, err := db.ReadArtifact(ctx, byPath["net.c"].BriefArtID); err != nil {
		t.Fatalf("brief artifact missing: %v", err)
	}
	var calls int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls`).Scan(&calls); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("stage 0-1 must make 0 LLM calls, got %d", calls)
	}

	// 核对任务列表与工作项读取。
	tasks, err := ListAuditTasks(ctx, db, proj.ProjectID)
	if err != nil || len(tasks) != 1 || tasks[0].TotalItems != 3 {
		t.Fatalf("ListAuditTasks mismatch: %+v err=%v", tasks, err)
	}
	listed, err := ListWorkItems(ctx, db, start.TaskID)
	if err != nil || len(listed) != 3 || listed[0].Tier != "A" {
		t.Fatalf("ListWorkItems mismatch: %+v err=%v", listed, err)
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

	// 变更审计指定单个文件。
	p, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneChange, TargetPaths: []string{"a.py"},
	}, analyzer.AnalyzeOpts{})
	if err != nil || p.FileCount != 1 || p.Items[0].FilePath != "a.py" || p.Items[0].Tier != "B" {
		t.Fatalf("unexpected change scene preview: %+v err=%v", p, err)
	}

	// 空范围或仅禁读目录必须返回 ErrEmptyAuditScope。
	if _, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneChange, TargetPaths: []string{".env"},
	}, analyzer.AnalyzeOpts{}); !errors.Is(err, ErrEmptyAuditScope) {
		t.Fatalf("expected ErrEmptyAuditScope for denied path, got %v", err)
	}

	// 历史问题复查无有效 finding 时返回 ErrEmptyAuditScope。
	if _, err := PreviewAudit(ctx, db, AuditPlanRequest{
		ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneRecheck, FindingIDs: []string{"missing"},
	}, analyzer.AnalyzeOpts{}); !errors.Is(err, ErrEmptyAuditScope) {
		t.Fatalf("expected ErrEmptyAuditScope for missing recheck finding, got %v", err)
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
