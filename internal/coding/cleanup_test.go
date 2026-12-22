package coding

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestScanTechnicalDebtReadOnlyAndProtection(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	dupBody := "def dup_a(x):\n    a = x + 1\n    b = a * 2\n    c = b - 3\n    d = c + 4\n    return d\n"
	dupBody2 := "def dup_b(x):\n    a = x + 1\n    b = a * 2\n    c = b - 3\n    d = c + 4\n    return d\n"
	files := map[string]string{
		"main.py":      "def main():\n    pass\n",
		"orphan.py":    "def cycle_a():\n    return cycle_b()\n\ndef cycle_b():\n    return cycle_a()\n",
		"dup_one.py":   dupBody,
		"dup_two.py":   dupBody2,
		"dynamic.py":   "def plugin():\n    pass\n",
		"test_demo.py": "def test_it():\n    pass\n",
		"setup.py":     "def setup():\n    pass\n",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(rootDir, rel), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	project := &store.Project{RootPath: rootDir, Name: "debt"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, project)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		rows := []struct {
			path, ref, reach string
			start, end       int
		}{
			{"main.py", "main.py::main", "entry", 1, 2},
			{"orphan.py", "orphan.py::cycle_a", "unreachable", 1, 2},
			{"orphan.py", "orphan.py::cycle_b", "unreachable", 4, 5},
			{"dup_one.py", "dup_one.py::dup_a", "reachable", 1, 6},
			{"dup_two.py", "dup_two.py::dup_b", "reachable", 1, 6},
			{"dynamic.py", "dynamic.py::plugin", "unknown", 1, 2},
			{"test_demo.py", "test_demo.py::test_it", "unreferenced", 1, 2},
			{"setup.py", "setup.py::setup", "unreferenced", 1, 2},
		}
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx, `INSERT INTO symbols
				(revision_id, path, symbol_ref, kind, language, start_line, end_line, file_hash, reachability)
				VALUES (?, ?, ?, 'function', 'python', ?, ?, 'sha256:x', ?)`,
				rev.RevisionID, r.path, r.ref, r.start, r.end, r.reach); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	report, err := ScanTechnicalDebt(ctx, db, project.ProjectID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if !report.ReadOnly {
		t.Fatal("cleanup scan must be read-only")
	}
	if !slices.Contains(report.Protected, "test_demo.py") || !slices.Contains(report.Protected, "setup.py") {
		t.Fatalf("expected test and build scripts protected: %+v", report.Protected)
	}
	hasCat := func(cat, p string) bool {
		return slices.ContainsFunc(report.Clues, func(c CleanupClue) bool { return c.Category == cat && c.Path == p })
	}
	if !hasCat("orphan_file", "orphan.py") || !hasCat("unreachable_island", "orphan.py") {
		t.Fatalf("missing orphan/island clues: %+v", report.Clues)
	}
	if !hasCat("duplicate_cluster", "dup_two.py") {
		t.Fatalf("missing duplicate cluster clue: %+v", report.Clues)
	}
	// dynamic.py 的 orphan_file 不得标为 high 置信。
	for _, c := range report.Clues {
		if c.Path == "dynamic.py" && c.Confidence == "high" {
			t.Fatalf("dynamic module must not be high-confidence debt: %+v", c)
		}
		if c.Path == "test_demo.py" || c.Path == "setup.py" {
			t.Fatalf("protected file leaked into clues: %+v", c)
		}
	}
	// 确保原文件一个未删。
	if _, err := os.Stat(filepath.Join(rootDir, "orphan.py")); err != nil {
		t.Fatalf("ScanTechnicalDebt must never delete files: %v", err)
	}
}
