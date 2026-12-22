package app

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestFirstImportReadsWorkspaceOnDemand(t *testing.T) {
	ctx := t.Context()
	db, _ := openAppDB(t)
	projects, project := projectFixture(t, db)
	path := filepath.Join(project.RootPath, "src")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := projects.ListDirectory(ctx, project.ProjectID, ".")
	if err != nil || !slices.Equal(root, []workspace.Entry{{Name: "hello.txt"}, {Name: "src", IsDir: true}}) {
		t.Fatalf("root listing = %+v (%v)", root, err)
	}
	file := filepath.Join(path, "late.go")
	if err := os.WriteFile(file, []byte("package source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	child, err := projects.ListDirectory(ctx, project.ProjectID, "src")
	if err != nil || !slices.Equal(child, []workspace.Entry{{Name: "late.go"}}) {
		t.Fatalf("child listing = %+v (%v)", child, err)
	}
	live, err := projects.ReadFile(ctx, project.ProjectID, "src/late.go")
	if err != nil || live == nil || live.Content != "package source\n" || live.Code != "" {
		t.Fatalf("first preview = %+v (%v)", live, err)
	}
	for _, denied := range []string{".env", "../outside"} {
		if entries, err := projects.ListDirectory(ctx, project.ProjectID, denied); entries != nil || !refusedWith(err, "path_denied") {
			t.Errorf("listing %q: %+v (%v)", denied, entries, err)
		}
		if content, err := projects.ReadFile(ctx, project.ProjectID, denied); err != nil ||
			content == nil || content.Code != "path_denied" || content.Content != "" {
			t.Errorf("preview %q: %+v (%v)", denied, content, err)
		}
	}
	if rev, err := projects.CurrentRevision(ctx, project.ProjectID); err != nil || rev != nil {
		t.Fatalf("unlocked project = %+v (%v)", rev, err)
	}
	if n := dbCount(t, db, `SELECT (SELECT COUNT(*) FROM revisions) + (SELECT COUNT(*) FROM artifacts)
		+ (SELECT COUNT(*) FROM symbols) + (SELECT COUNT(*) FROM tasks) + (SELECT COUNT(*) FROM model_calls)`); n != 0 {
		t.Fatalf("import and browsing performed %d snapshot, analysis or task writes", n)
	}
	rev, err := projects.RefreshRevision(ctx, project.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	digests, err := revisionFiles(ctx, db, rev.RevisionID)
	if err != nil || len(digests) != 2 || digests["src/late.go"] == "" {
		t.Fatalf("locked revision = %+v (%v)", digests, err)
	}
	reopened, err := projects.OpenProject(ctx, project.RootPath)
	if err != nil || reopened.ProjectID != project.ProjectID ||
		dbCount(t, db, "SELECT COUNT(*) FROM revisions") != 1 {
		t.Fatalf("reopen must keep the snapshot: %+v (%v)", reopened, err)
	}
	if err := os.WriteFile(file, []byte("package changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	live, err = projects.ReadFile(ctx, project.ProjectID, "src/late.go")
	if err != nil || live == nil || live.Content != "package changed\n" {
		t.Fatalf("live preview after snapshot = %+v (%v)", live, err)
	}
	chat := NewChatService(db, nil, nil, ChatRuntime{})
	tools := chat.workspaceTools(project.ProjectID, digests, "")
	if content, err := tools(ctx, "read_file", []byte(`{"path":"src/late.go"}`)); content != "" || !errors.Is(err, workspace.ErrRevisionMismatch) {
		t.Fatalf("locked model read = %q (%v)", content, err)
	}
	if _, err := projects.CurrentRevision(ctx, "missing-project"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown project = %v", err)
	}
	t.Log("first import and live browsing: 0 revisions, artifacts, symbols, tasks and model calls; explicit lock: 1 revision")
}
