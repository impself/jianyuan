package coding

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestFlagsForGroupTruthTable(t *testing.T) {
	cases := []struct {
		group string
		want  FeatureFlags
	}{
		{"G0", FeatureFlags{}},
		{"G1", FeatureFlags{EnableKnowledge: true}},
		{"G2", FeatureFlags{EnableContextRanking: true}},
		{"G2R", FeatureFlags{EnableContextRanking: true, EnableReuseGuide: true}},
		{"G3-R", FeatureFlags{EnableContextRanking: true, EnableKnowledge: true, EnableReuseGuide: true}},
		{"G3", FeatureFlags{EnableContextRanking: true, EnableKnowledge: true, EnableReuseGuide: true, EnableAIReview: true}},
		{" g3-r ", FeatureFlags{EnableContextRanking: true, EnableKnowledge: true, EnableReuseGuide: true}},
	}
	if got := DefaultFlags(); got != (FeatureFlags{}) {
		t.Fatalf("DefaultFlags() = %+v, want G0 (all false) until rerun proves net benefit", got)
	}
	for _, tc := range cases {
		got, err := FlagsForGroup(tc.group)
		if err != nil {
			t.Fatalf("FlagsForGroup(%q): %v", tc.group, err)
		}
		if got != tc.want {
			t.Fatalf("FlagsForGroup(%q) = %+v, want %+v", tc.group, got, tc.want)
		}
	}
	if _, err := FlagsForGroup("G99"); err == nil {
		t.Fatal("expected unknown experiment group to fail closed")
	}
}

func TestParseAndImportCoverageSignals(t *testing.T) {
	t.Run("json and pytest-cov", func(t *testing.T) {
		sig, err := ParseCoverageSignals("json", []byte(`{"files":{"pkg/a.go":12,"pkg/zero.go":0},"symbols":{"pkg/a.go::Foo":4}}`))
		if err != nil {
			t.Fatal(err)
		}
		if sig.Boost("pkg/a.go", "pkg/a.go::Foo") <= 0 {
			t.Fatal("expected positive boost for covered file")
		}
		if sig.Boost("pkg/zero.go", "") != 0 || sig.Boost("pkg/missing.go", "") != 0 {
			t.Fatal("zero or missing coverage must never produce negative or positive boost")
		}

		py, err := ParseCoverageSignals("pytest-cov", []byte(`{"files":{"app/mod.py":{"summary":{"covered_lines":9}}}}`))
		if err != nil {
			t.Fatal(err)
		}
		if py.Source != "pytest-cov" || py.Boost("app/mod.py", "") <= 0 {
			t.Fatalf("unexpected pytest-cov signals: %+v", py)
		}
	})

	t.Run("gocover and lcov", func(t *testing.T) {
		goCov, err := ParseCoverageSignals("gocover", []byte("mode: set\npkg/svc.go:10.2,14.3 2 5\npkg/dead.go:1.1,2.1 1 0\n"))
		if err != nil {
			t.Fatal(err)
		}
		if goCov.Boost("pkg/svc.go", "") <= 0 || goCov.Boost("pkg/dead.go", "") != 0 {
			t.Fatalf("unexpected gocover signals: %+v", goCov)
		}

		dir := t.TempDir()
		lcovPath := filepath.Join(dir, "lcov.info")
		content := "TN:\nSF:src\\plugin.cpp\nFNDA:3,dispatch\nDA:12,7\nend_of_record\n"
		if err := os.WriteFile(lcovPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		lcov, err := ImportCoverageSignals(lcovPath)
		if err != nil {
			t.Fatal(err)
		}
		if lcov.Source != "lcov" || lcov.Boost("src/plugin.cpp", "src/plugin.cpp::dispatch") <= 0 {
			t.Fatalf("unexpected lcov signals: %+v", lcov)
		}
	})

	t.Run("reject negative weight", func(t *testing.T) {
		if _, err := ParseCoverageSignals("json", []byte(`{"files":{"a.go":-1}}`)); err == nil {
			t.Fatal("expected negative coverage weight error")
		}
	})
}

func TestBuildContextOrthogonalRankingAndZeroFalseKills(t *testing.T) {
	ctx := t.Context()
	db, project, rev := setupCodingFixture(t)
	seedSymbolsAndEdges(t, db, rev.RevisionID)

	// G0 开关关闭：仅执行安全禁区拦截，完全旁路排序降权与符号读取。
	g0Flags, err := FlagsForGroup("G0")
	if err != nil {
		t.Fatal(err)
	}
	g0, err := BuildContext(ctx, ContextRequest{
		DB:             db,
		ProjectID:      project.ProjectID,
		RevisionID:     rev.RevisionID,
		MentionedPaths: []string{"main.go", ".env", "ignored/noise.py"},
		Flags:          g0Flags,
		L2Rules:        []KnowledgeSnippet{{EntryID: "k1", Layer: "L2", Title: "rule", Content: "no raw sql"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !g0.Bypassed || len(g0.DeprioritizedItems) != 0 || len(g0.L2Rules) != 0 {
		t.Fatalf("expected G0 bypass with no deprioritization or knowledge, got %+v", g0)
	}
	if !slices.Equal(g0.FilteredDenied, []string{".env"}) {
		t.Fatalf("G0 must still block denied_paths, got %+v", g0.FilteredDenied)
	}
	if len(g0.ActiveFiles) != 2 {
		t.Fatalf("G0 should keep non-denied mentioned files including user-ignored @override, got %+v", g0.ActiveFiles)
	}

	// 自动 RepoMap（无显式检索）：按 entry > reachable > unknown > unreferenced > unreachable 排序。
	// @deprecated 正常保留阅读且不进 DeprioritizedItems；denied_paths 与未 @ 的 context_ignore_paths 被排除。
	g2Flags, err := FlagsForGroup("G2")
	if err != nil {
		t.Fatal(err)
	}
	autoBundle, err := BuildContext(ctx, ContextRequest{
		DB:         db,
		ProjectID:  project.ProjectID,
		RevisionID: rev.RevisionID,
		Flags:      g2Flags,
	})
	if err != nil {
		t.Fatal(err)
	}
	if autoBundle.Bypassed {
		t.Fatal("G2 must not be bypassed")
	}
	gotOrder := slicePaths(autoBundle.ActiveFiles)
	wantOrder := []string{"main.go", "legacy_api.go", "svc.go", "dynamic_plugin.py", "unreferenced_helper.py", "island.cpp"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("auto ranking order = %v, want %v", gotOrder, wantOrder)
	}
	if !slices.Equal(autoBundle.FilteredDenied, []string{".env"}) {
		t.Fatalf("FilteredDenied = %v, want [.env]", autoBundle.FilteredDenied)
	}
	if !slices.Equal(autoBundle.IgnoredByUser, []string{"ignored/noise.py"}) {
		t.Fatalf("IgnoredByUser = %v, want [ignored/noise.py]", autoBundle.IgnoredByUser)
	}
	if len(autoBundle.DeprioritizedItems) != 2 {
		t.Fatalf("DeprioritizedItems = %+v, want exactly unreferenced + unreachable (never deprecated/unknown)", autoBundle.DeprioritizedItems)
	}

	// 显式检索：循环孤岛、getattr 插件、C++ 回调与 @deprecated 均必须 100% 排到首位且不被硬屏蔽。
	g3Flags, err := FlagsForGroup("G3")
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"LegacyIslandA", "dynamic_plugin", "legacy_deprecated_fn"} {
		found, err := BuildContext(ctx, ContextRequest{
			DB:          db,
			ProjectID:   project.ProjectID,
			RevisionID:  rev.RevisionID,
			Query:       query,
			Flags:       g3Flags,
			TokenBudget: 40, // 极紧预算下仍须命中显式查询目标
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(found.ActiveFiles) == 0 || !containsSymbol(found.ActiveFiles[0].Symbols, query) {
			t.Fatalf("query %q failed to hit top slice under tight budget: %+v", query, found.ActiveFiles)
		}
	}

	// 覆盖率正向加权：让原本垫底的 island.cpp 获得正向提升，排到未覆盖的 unreferenced_helper.py 之前。
	sig, err := ParseCoverageSignals("json", []byte(`{"files":{"island.cpp":500}}`))
	if err != nil {
		t.Fatal(err)
	}
	boosted, err := BuildContext(ctx, ContextRequest{
		DB:         db,
		ProjectID:  project.ProjectID,
		RevisionID: rev.RevisionID,
		Flags:      g2Flags,
		Signals:    sig,
	})
	if err != nil {
		t.Fatal(err)
	}
	islandIdx := slices.Index(slicePaths(boosted.ActiveFiles), "island.cpp")
	unrefIdx := slices.Index(slicePaths(boosted.ActiveFiles), "unreferenced_helper.py")
	if islandIdx == -1 || unrefIdx == -1 || islandIdx >= unrefIdx {
		t.Fatalf("coverage boost should promote island.cpp above unreferenced_helper.py: %v", slicePaths(boosted.ActiveFiles))
	}

	// 用户 @ 显式点名可临时覆盖 context_ignore_paths，但绝不能绕过 denied_paths。
	overridden, err := BuildContext(ctx, ContextRequest{
		DB:             db,
		ProjectID:      project.ProjectID,
		RevisionID:     rev.RevisionID,
		MentionedPaths: []string{"ignored/noise.py", ".env"},
		Flags:          g2Flags,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(slicePaths(overridden.ActiveFiles), "ignored/noise.py") {
		t.Fatalf("@ mention should override context_ignore_paths: %+v", overridden.ActiveFiles)
	}
	if slices.Contains(slicePaths(overridden.ActiveFiles), ".env") || !slices.Equal(overridden.FilteredDenied, []string{".env"}) {
		t.Fatalf("@ mention must never bypass denied_paths: %+v", overridden)
	}

	// @main.go 的一跳调用邻居 svc.go 应排在同为 reachable 的 legacy_api.go 之前。
	neighborBundle, err := BuildContext(ctx, ContextRequest{
		DB:             db,
		ProjectID:      project.ProjectID,
		RevisionID:     rev.RevisionID,
		MentionedPaths: []string{"main.go"},
		Flags:          g2Flags,
	})
	if err != nil {
		t.Fatal(err)
	}
	neighborPaths := slicePaths(neighborBundle.ActiveFiles)
	if slices.Index(neighborPaths, "svc.go") >= slices.Index(neighborPaths, "legacy_api.go") {
		t.Fatalf("expected 1-hop neighbor svc.go before legacy_api.go, got %v", neighborPaths)
	}

	// 跨项目 revision_id 必须拒绝。
	if _, err := BuildContext(ctx, ContextRequest{
		DB:         db,
		ProjectID:  "other-project",
		RevisionID: rev.RevisionID,
		Flags:      g2Flags,
	}); err == nil {
		t.Fatal("expected cross-project revision mismatch to fail")
	}

	// P0-P3 预算隔离：超长 L2/L3 知识不得挤光代码切片（知识总量上限 <= 45%）。
	bigRule := strings.Repeat("rule ", 4000)
	capped, err := BuildContext(ctx, ContextRequest{
		DB:           db,
		ProjectID:    project.ProjectID,
		RevisionID:   rev.RevisionID,
		Query:        "Handle",
		Flags:        g3Flags,
		TokenBudget:  800,
		L2Rules:      []KnowledgeSnippet{{EntryID: "k_big", Layer: "L2", Title: "big-l2", Content: bigRule}},
		L3L4Snippets: []KnowledgeSnippet{{EntryID: "k_l3", Layer: "L3", Title: "big-l3", Content: bigRule}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(capped.ActiveFiles) == 0 || capped.ActiveFiles[0].Path != "svc.go" {
		t.Fatalf("oversized knowledge starved code context: %+v", capped.ActiveFiles)
	}
	if capped.TotalEstTokens > 800 {
		t.Fatalf("total est tokens %d exceeded budget 800", capped.TotalEstTokens)
	}
}

func setupCodingFixture(t *testing.T) (*store.DB, *store.Project, *store.Revision) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	for _, rel := range []string{"main.go", "svc.go", "legacy_api.go", "dynamic_plugin.py", "unreferenced_helper.py", "island.cpp", "ignored/noise.py", ".env"} {
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	project := &store.Project{
		RootPath:           rootDir,
		Name:               "demo",
		AllowedPaths:       []string{"."},
		DeniedPaths:        []string{".env", ".git", "secrets"},
		ContextIgnorePaths: []string{"ignored"},
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, project)
	if err != nil {
		t.Fatal(err)
	}
	return db, project, rev
}

func seedSymbolsAndEdges(t *testing.T, db *store.DB, revID string) {
	t.Helper()
	ctx := t.Context()
	syms := []struct {
		path, ref, kind, lang, reach string
		deprecated                   int
	}{
		{"main.go", "main.go::main", "function", "go", "entry", 0},
		{"svc.go", "svc.go::Handle", "function", "go", "reachable", 0},
		{"legacy_api.go", "legacy_api.go::legacy_deprecated_fn", "function", "go", "reachable", 1},
		{"dynamic_plugin.py", "dynamic_plugin.py::getattr_dispatch", "function", "python", "unknown", 0},
		{"unreferenced_helper.py", "unreferenced_helper.py::helper", "function", "python", "unreferenced", 0},
		{"island.cpp", "island.cpp::LegacyIslandA", "function", "cpp", "unreachable", 0},
		{"ignored/noise.py", "ignored/noise.py::noise", "function", "python", "entry", 0},
		{".env", ".env::secret", "variable", "text", "entry", 0},
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, s := range syms {
			if _, err := tx.ExecContext(ctx, `INSERT INTO symbols
				(revision_id, path, symbol_ref, kind, language, start_line, end_line, file_hash, reachability, is_deprecated)
				VALUES (?, ?, ?, ?, ?, 1, 10, 'sha256:test', ?, ?)`,
				revID, s.path, s.ref, s.kind, s.lang, s.reach, s.deprecated); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO symbol_edges
			(revision_id, caller_path, caller_ref, callee_path, callee_ref, confidence)
			VALUES (?, 'main.go', 'main.go::main', 'svc.go', 'svc.go::Handle', 'exact')`, revID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func slicePaths(items []FileSlice) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.Path
	}
	return out
}

func containsSymbol(syms []SymbolSummary, needle string) bool {
	lower := strings.ToLower(needle)
	for _, s := range syms {
		if strings.Contains(strings.ToLower(s.SymbolRef), lower) || strings.Contains(strings.ToLower(s.Path), lower) {
			return true
		}
	}
	return false
}
