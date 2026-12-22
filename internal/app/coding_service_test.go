package app

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"yuanjian/internal/coding"
	"yuanjian/internal/gitws"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestCodingServicePreviewAutoBuildsGraphAndCoverageSignals(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	files := map[string]string{
		"main.go":          "package main\n\nfunc main() { usedHelper() }\nfunc usedHelper() {}\nfunc unusedDead() {}\n",
		"ignored/noise.go": "package ignored\n\nfunc noise() {}\n",
		".env":             "SECRET=1\n",
		"coverage.json":    `{"files":{"main.go":10}}`,
	}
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
	project := &store.Project{RootPath: rootDir, Name: "demo", AllowedPaths: []string{"."}, DeniedPaths: []string{".env", ".git", "secrets"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	g3, err := coding.FlagsForGroup("G3")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewCodingService(db, g3)

	// 尚未扫描版本快照时仍返回默认禁读配置，不报错。
	emptyPreview, err := svc.PreviewContextFilter(ctx, project.ProjectID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if emptyPreview.RevisionID != "" || len(emptyPreview.DeniedPaths) != 3 || len(emptyPreview.ContextIgnorePaths) != 0 {
		t.Fatalf("unexpected empty preview: %+v", emptyPreview)
	}

	// 校验 context_ignore_paths 与 coverage 路径安全边界。
	if _, err := svc.UpdateContextIgnorePaths(ctx, project.ProjectID, []string{"../escape"}); err == nil {
		t.Fatal("expected path traversal in context_ignore_paths to be rejected")
	}
	updated, err := svc.UpdateContextIgnorePaths(ctx, project.ProjectID, []string{` ignored\noise.go `, "ignored/noise.go", ""})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(updated, []string{"ignored/noise.go"}) {
		t.Fatalf("updated ignore paths = %v, want [ignored/noise.go]", updated)
	}
	if _, err := svc.ImportCoverageSignals(ctx, project.ProjectID, ".env"); err == nil {
		t.Fatal("expected denied path .env coverage import to fail")
	}
	sigSummary, err := svc.ImportCoverageSignals(ctx, project.ProjectID, "coverage.json")
	if err != nil || sigSummary.FileCount != 1 {
		t.Fatalf("ImportCoverageSignals = %+v err=%v", sigSummary, err)
	}

	// 不手工插入 symbols：仅创建 revision，验证 PreviewContextFilter 会自动建立并复用符号与调用图索引。
	if _, err := workspace.CreateRevision(ctx, db, project); err != nil {
		t.Fatal(err)
	}
	preview, err := svc.PreviewContextFilter(ctx, project.ProjectID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Bypassed || !slices.Equal(preview.IgnoredByUser, []string{"ignored/noise.go"}) {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	if len(preview.DeprioritizedItems) != 1 || !strings.Contains(preview.DeprioritizedItems[0].SymbolRef, "unusedDead") {
		t.Fatalf("expected auto-built graph to deprioritize unusedDead, got %+v", preview.DeprioritizedItems)
	}
	if got := extractMentions("看 @main.go，再看 @ignored/noise.go。@main.go"); !slices.Equal(got, []string{"main.go", "ignored/noise.go"}) {
		t.Fatalf("extractMentions = %v", got)
	}
	if formatted := formatContextMap(&coding.ContextBundle{ActiveFiles: preview.ActiveFiles}); !strings.Contains(formatted, "main.go [ranked]: main") {
		t.Fatalf("unexpected formatted context map: %q", formatted)
	}
	svc.ClearCoverageSignals(project.ProjectID)
	if svc.GetCoverageSignalSummary(project.ProjectID) != nil {
		t.Fatal("expected cleared coverage signals")
	}
}

func TestAttachCompanionCleanupTagsOrphanHunk(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	orig := "package demo\n\nfunc main() {\n\toldHelper()\n}\n\nfunc oldHelper() {}\n\nfunc legacyDead() {}\n"
	if err := os.WriteFile(filepath.Join(rootDir, "main.go"), []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	project := &store.Project{RootPath: rootDir, Name: "comp", AllowedPaths: []string{"."}, DeniedPaths: []string{".env", ".git", "secrets"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, project)
	if err != nil {
		t.Fatal(err)
	}
	task := &store.Task{ProjectID: project.ProjectID, RevisionID: rev.RevisionID, Kind: kindCodingChat, State: "waiting_approval"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateTask(ctx, tx, task) }); err != nil {
		t.Fatal(err)
	}
	gitMgr, err := gitws.NewManager(db, dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := gitMgr.AcquireLease(ctx, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	// 替换 main() 不再调用 oldHelper()，同时删掉 oldHelper()，保留历史 legacyDead()。
	updated := "package demo\n\nfunc main() {\n\tprintln(1)\n}\n\n\nfunc legacyDead() {}\n"
	if err := os.WriteFile(filepath.Join(lease.WorktreePath, "main.go"), []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	cands, cleanupIDs, err := attachCompanionCleanup(ctx, db, gitMgr, project.ProjectID, task.TaskID, rev.RevisionID)
	if err != nil {
		t.Fatalf("attachCompanionCleanup: %v", err)
	}
	if len(cands) == 0 || !strings.Contains(cands[0].SymbolRef, "oldHelper") {
		t.Fatalf("expected oldHelper orphan candidate, got %+v", cands)
	}
	for _, c := range cands {
		if strings.Contains(c.SymbolRef, "legacyDead") {
			t.Fatalf("must not report pre-existing legacyDead: %+v", cands)
		}
	}
	if len(cleanupIDs) == 0 {
		t.Fatalf("expected cleanup hunk tagged, got %+v", cleanupIDs)
	}
	editSvc := NewEditService(db, gitMgr)
	view, err := editSvc.GetWorktreeDiff(ctx, project.ProjectID, task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	foundCleanup := false
	var features []string
	for _, f := range view.Files {
		for _, hk := range f.Hunks {
			if hk.Group == gitws.GroupCleanup {
				foundCleanup = true
			} else {
				features = append(features, hk.ID)
			}
		}
	}
	if !foundCleanup {
		t.Fatalf("expected GetWorktreeDiff to surface auto-tagged cleanup hunk: %+v", view.Files)
	}
	hash, err := editSvc.ComputeSelectionHash(ctx, project.ProjectID, task.TaskID, view.PreviewHash, features)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editSvc.ApplySelectedHunks(ctx, ApplyHunksInput{
		ProjectID: project.ProjectID, TaskID: task.TaskID, Actor: "reviewer", SelectedIDs: features,
		ExpectedPreviewHash: view.PreviewHash, ExpectedSelectionHash: hash,
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(rootDir, "main.go"))
	if err != nil || string(data) != strings.Replace(orig, "\toldHelper()", "\tprintln(1)", 1) {
		t.Fatalf("feature-only approval: %q, %v", data, err)
	}
}

func TestCleanupSelectedSymbolProducesReviewableDiff(t *testing.T) {
	ctx := t.Context()
	root, data := t.TempDir(), t.TempDir()
	if err := os.CopyFS(root, os.DirFS("../../eval/dev-bench/fixtures/legacy-orders")); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ps := NewProjectService(db)
	project, err := ps.OpenProject(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	id := project.ProjectID
	if _, err := ps.RefreshRevision(ctx, id); err != nil {
		t.Fatal(err)
	}
	manager, err := gitws.NewManager(db, data, "")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewCodingService(db, coding.DefaultFlags())
	svc.SetWorktreeManager(manager)
	report, err := svc.ScanTechnicalDebt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(report.Clues, func(c coding.CleanupClue) bool { return c.Category == "unreachable_island" })
	if i < 0 {
		t.Fatal("expected unreachable_island")
	}
	clue := report.Clues[i]
	path := filepath.Join(root, clue.Path)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := svc.CreateCleanupTask(ctx, id, []coding.CleanupClue{clue})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewEditService(db, manager).GetWorktreeDiff(ctx, id, taskID)
	if err != nil || len(view.Files) != 1 || len(view.Files[0].Hunks) == 0 || view.Files[0].Hunks[0].Group != gitws.GroupCleanup {
		t.Fatalf("cleanup diff: %+v %v", view, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !slices.Equal(before, after) {
		t.Fatalf("original file changed: %v", err)
	}
	if err := manager.ReleaseLease(ctx, id, taskID); err != nil {
		t.Fatal(err)
	}
	clue.Path = "tests/test_orders.py"
	if _, err := svc.CreateCleanupTask(ctx, id, []coding.CleanupClue{clue}); err == nil {
		t.Fatal("unrecognized cleanup target accepted")
	}
	if err := os.WriteFile(path, append(before, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateCleanupTask(ctx, id, report.Clues[i:i+1]); err == nil {
		t.Fatal("cleanup accepted changed source")
	}
	if n := dbCount(t, db, "SELECT count(*) FROM worktree_leases"); n != 0 {
		t.Fatalf("failed cleanup retained %d leases", n)
	}
}
