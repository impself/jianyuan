package coding

import (
	"database/sql"
	"slices"
	"testing"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/gitws"
)

func TestFindReusableSymbolsSuppressesDeprecatedAndDenied(t *testing.T) {
	ctx := t.Context()
	db, project, rev := setupCodingFixture(t)
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		rows := []struct {
			path, ref, reach string
			deprecated       int
		}{
			{"orders/pricing.py", "orders/pricing.py::apply_tax", "reachable", 0},
			{"orders/pricing.py", "orders/pricing.py::legacy_apply_tax_v1", "reachable", 1},
			{"orders/formatting.py", "orders/formatting.py::format_cents", "reachable", 0},
			{".env", ".env::apply_tax_secret", "entry", 0},
		}
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx, `INSERT INTO symbols
				(revision_id, path, symbol_ref, kind, language, start_line, end_line, file_hash, reachability, is_deprecated)
				VALUES (?, ?, ?, 'function', 'python', 1, 10, 'sha256:x', ?, ?)`,
				rev.RevisionID, r.path, r.ref, r.reach, r.deprecated); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	got, err := FindReusableSymbols(ctx, db, project.ProjectID, rev.RevisionID, "apply_tax", "orders", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SymbolRef != "orders/pricing.py::apply_tax" {
		t.Fatalf("expected only non-deprecated non-denied apply_tax, got %+v", got)
	}
	if _, err := FindReusableSymbols(ctx, db, "wrong-project", rev.RevisionID, "apply_tax", "", 10); err == nil {
		t.Fatal("expected cross-project revision mismatch to fail")
	}
}

func TestDetectNewlyOrphanedAndTagCleanupHunks(t *testing.T) {
	baseSyms := []SymbolSnapshot{
		{Path: "main.go", SymbolRef: "main.go::main", Kind: "function", StartLine: 1, EndLine: 10, Reachability: "entry", IsEntry: true},
		{Path: "old.go", SymbolRef: "old.go::replacedHelper", Kind: "function", StartLine: 20, EndLine: 30, Reachability: "reachable"},
		{Path: "old.go", SymbolRef: "old.go::legacyZeroIn", Kind: "function", StartLine: 40, EndLine: 50, Reachability: "unreferenced"},
		{Path: "island.go", SymbolRef: "island.go::cycleA", Kind: "function", StartLine: 1, EndLine: 10, Reachability: "reachable"},
		{Path: "island.go", SymbolRef: "island.go::cycleB", Kind: "function", StartLine: 12, EndLine: 20, Reachability: "reachable"},
	}
	currSyms := []SymbolSnapshot{
		{Path: "main.go", SymbolRef: "main.go::main", Kind: "function", StartLine: 1, EndLine: 10, Reachability: "entry", IsEntry: true},
		{Path: "old.go", SymbolRef: "old.go::replacedHelper", Kind: "function", StartLine: 20, EndLine: 30, Reachability: "unreferenced"},
		{Path: "old.go", SymbolRef: "old.go::legacyZeroIn", Kind: "function", StartLine: 40, EndLine: 50, Reachability: "unreferenced"},
		{Path: "island.go", SymbolRef: "island.go::cycleA", Kind: "function", StartLine: 1, EndLine: 10, Reachability: "unreachable"},
		{Path: "island.go", SymbolRef: "island.go::cycleB", Kind: "function", StartLine: 12, EndLine: 20, Reachability: "unreachable"},
	}
	baseEdges := []analyzer.SymbolEdge{
		{CallerRef: "main.go::main", CalleeRef: "old.go::replacedHelper"},
		{CallerRef: "main.go::main", CalleeRef: "island.go::cycleA"},
		{CallerRef: "island.go::cycleA", CalleeRef: "island.go::cycleB"},
		{CallerRef: "island.go::cycleB", CalleeRef: "island.go::cycleA"},
	}
	currEdges := []analyzer.SymbolEdge{
		{CallerRef: "old.go::replacedHelper", CalleeRef: "old.go::replacedHelper"}, // 自环不应掩盖入度归零
		{CallerRef: "island.go::cycleA", CalleeRef: "island.go::cycleB"},
		{CallerRef: "island.go::cycleB", CalleeRef: "island.go::cycleA"},
	}

	orphans := DetectNewlyOrphaned(baseSyms, currSyms, baseEdges, currEdges)
	var refs []string
	for _, o := range orphans {
		refs = append(refs, o.SymbolRef+":"+o.Reason)
	}
	want := []string{
		"island.go::cycleA:newly_unreachable",
		"island.go::cycleB:newly_unreachable",
		"old.go::replacedHelper:newly_unreferenced",
	}
	if !slices.Equal(refs, want) {
		t.Fatalf("orphans = %v, want %v", refs, want)
	}

	files, err := gitws.ParseGroupedDiff([]byte("diff --git a/old.go b/old.go\n--- a/old.go\n+++ b/old.go\n@@ -1 +1 @@\n-package a\n+package b\n@@ -20 +19,0 @@\n-func replacedHelper() {}\n"), gitws.GroupFeature)
	if err != nil {
		t.Fatal(err)
	}
	if _, ids := TagCleanupHunks(files, orphans); len(ids) != 0 {
		t.Fatalf("surviving symbols marked for cleanup: %v", ids)
	}
	baseSyms[1].EndLine = 20
	orphans = DetectNewlyOrphaned(baseSyms, slices.Delete(currSyms, 1, 2), baseEdges, currEdges)
	tagged, cleanupIDs := TagCleanupHunks(files, orphans)
	if !slices.Equal(cleanupIDs, []string{"feature:old.go:2.1"}) {
		t.Fatalf("unexpected cleanupIDs: %v", cleanupIDs)
	}
	if tagged[0].Hunks[0].Group != gitws.GroupFeature || tagged[0].Hunks[1].Group != gitws.GroupCleanup {
		t.Fatalf("unexpected hunk groups: %+v", tagged[0].Hunks)
	}
}

func TestDetectUnusedImportsOnlyReportsNewlyUnused(t *testing.T) {
	basePy := "import os\nimport legacy_unused\n\ndef run():\n    return os.getcwd()\n"
	currPy := "import os\nimport legacy_unused\nimport json\n\ndef run():\n    return 'ok'\n"
	pyGot := DetectUnusedImports("app/run.py", basePy, currPy)
	var pyRefs []string
	for _, item := range pyGot {
		pyRefs = append(pyRefs, item.SymbolRef)
	}
	wantPy := []string{"app/run.py::import:os", "app/run.py::import:json"}
	if !slices.Equal(pyRefs, wantPy) {
		t.Fatalf("python unused imports = %v, want %v", pyRefs, wantPy)
	}

	baseGo := "package demo\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc f() string { return fmt.Sprint(strings.TrimSpace(\"a\")) }\n"
	currGo := "package demo\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc f() string { return strings.TrimSpace(\"a\") }\n"
	goGot := DetectUnusedImports("demo.go", baseGo, currGo)
	if len(goGot) != 1 || goGot[0].SymbolRef != "demo.go::import:fmt" || goGot[0].Reason != "unused_import" {
		t.Fatalf("go unused imports = %+v", goGot)
	}
}
