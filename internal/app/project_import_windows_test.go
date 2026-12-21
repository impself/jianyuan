package app

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"yuanjian/internal/workspace"
)

func TestWorkspaceImportRefusesJunctionEscape(t *testing.T) {
	ctx := t.Context()
	db, _ := openAppDB(t)
	projects, project := projectFixture(t, db)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "outside.txt"), []byte("outside fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	makeLink := func(link string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			`$ErrorActionPreference='Stop'; New-Item -ItemType Junction -Path $env:YUANJIAN_TEST_LINK -Target $env:YUANJIAN_TEST_TARGET | Out-Null`)
		cmd.Env = append(os.Environ(), "YUANJIAN_TEST_LINK="+link, "YUANJIAN_TEST_TARGET="+outside)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create junction: %v\n%s", err, output)
		}
		t.Cleanup(func() {
			if err := os.Remove(link); err != nil {
				t.Error(err)
			}
		})
	}
	makeLink(filepath.Join(project.RootPath, "escape"))
	if entries, err := projects.ListDirectory(ctx, project.ProjectID, "."); err != nil || len(entries) != 1 || entries[0].Name != "hello.txt" {
		t.Fatalf("browse root with junction: %+v (%v)", entries, err)
	}
	if entries, err := projects.ListDirectory(ctx, project.ProjectID, "escape"); entries != nil || !refusedWith(err, "path_denied") {
		t.Fatalf("browse escaping junction: %+v (%v)", entries, err)
	}
	if file, err := projects.ReadFile(ctx, project.ProjectID, "escape/outside.txt"); err != nil || file == nil || file.Code != "path_denied" || file.Content != "" {
		t.Fatalf("preview escaping junction: %+v (%v)", file, err)
	}

	registered := filepath.Join(t.TempDir(), "registered")
	if err := os.Mkdir(registered, 0o700); err != nil {
		t.Fatal(err)
	}
	old, err := projects.OpenProject(ctx, registered)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(registered); err != nil {
		t.Fatal(err)
	}
	makeLink(registered)
	if reloaded, err := projects.OpenProject(ctx, registered); reloaded != nil || !errors.Is(err, workspace.ErrRootChanged) {
		t.Fatalf("reopen changed root: %+v (%v)", reloaded, err)
	}
	if entries, err := projects.ListDirectory(ctx, old.ProjectID, "."); entries != nil || !refusedWith(err, "root_changed") {
		t.Fatalf("list changed root: %+v (%v)", entries, err)
	}
	if file, err := projects.ReadFile(ctx, old.ProjectID, "outside.txt"); err != nil || file == nil || file.Code != "root_changed" || file.Content != "" {
		t.Fatalf("preview changed root: %+v (%v)", file, err)
	}
	if rev, err := projects.RefreshRevision(ctx, old.ProjectID); rev != nil || !errors.Is(err, workspace.ErrRootChanged) {
		t.Fatalf("lock changed root: %+v (%v)", rev, err)
	}
}
