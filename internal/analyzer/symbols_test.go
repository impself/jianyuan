package analyzer

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

type workspaceFixture struct {
	root, data string
	project    *store.Project
	db         *store.DB
}

func openFixtureDB(t *testing.T, data string) *store.DB {
	t.Helper()
	db, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func newWorkspaceFixture(t *testing.T) *workspaceFixture {
	t.Helper()
	scope, err := workspace.NewScope(t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &workspaceFixture{root: scope.RootPath(), data: t.TempDir()}
	fixture.db = openFixtureDB(t, fixture.data)
	fixture.project = &store.Project{RootPath: fixture.root, Name: "symbol-fixture"}
	if err := fixture.db.WriteTx(t.Context(), func(tx *sql.Tx) error {
		return fixture.db.CreateProject(t.Context(), tx, fixture.project)
	}); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func (f *workspaceFixture) write(t *testing.T, name, text string) {
	t.Helper()
	file := filepath.Join(f.root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *workspaceFixture) revision(t *testing.T) *store.Revision {
	t.Helper()
	rev, err := workspace.CreateRevision(t.Context(), f.db, f.project)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func (f *workspaceFixture) extract(t *testing.T, rev *store.Revision) ExtractStats {
	t.Helper()
	stats, err := ExtractRevisionSymbols(t.Context(), f.db, f.project.ProjectID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	return *stats
}

func (f *workspaceFixture) symbols(t *testing.T, rev *store.Revision) map[string]ExtractedSymbol {
	t.Helper()
	rows, err := f.db.ReadDB().QueryContext(t.Context(), `SELECT path, symbol_ref, kind, language, start_line, end_line,
		file_hash, is_entry, is_deprecated, parse_error, reachability FROM symbols WHERE revision_id = ?`, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	symbols := make(map[string]ExtractedSymbol)
	for rows.Next() {
		var symbol ExtractedSymbol
		var reachability string
		if err := rows.Scan(&symbol.Path, &symbol.SymbolRef, &symbol.Kind, &symbol.Language, &symbol.StartLine,
			&symbol.EndLine, &symbol.FileHash, &symbol.IsEntry, &symbol.IsDeprecated, &symbol.ParseError, &reachability); err != nil {
			t.Fatal(err)
		}
		if reachability != "unknown" || symbol.EndLine < symbol.StartLine || !strings.HasPrefix(symbol.FileHash, "sha256:") {
			t.Fatalf("invalid symbol row: %+v, reachability=%q", symbol, reachability)
		}
		symbols[symbol.SymbolRef] = symbol
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return symbols
}

func TestExtractRevisionSymbols(t *testing.T) {
	f := newWorkspaceFixture(t)
	for _, file := range []string{"service.c", "service.cpp", "routes.py", "partial.cpp", "empty.py"} {
		data, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		f.write(t, file, string(data))
	}
	for _, dir := range []string{"vendor", "node_modules", "build", "secrets"} {
		f.write(t, dir+"/ignore.py", "def excluded(): pass\n")
	}
	f.write(t, "binary.py", "\x00def binary(): pass\n")
	f.write(t, "large.c", strings.Repeat(" ", maxSourceBytes+1)+"int large(void) { return 0; }\n")
	f.write(t, "readme.txt", "def ignored(): pass\n")
	rev := f.revision(t)
	type wantSymbol struct {
		ref, kind                 string
		entry, deprecated, broken bool
	}
	want := []wantSymbol{
		{"service.c::Record", "struct", false, false, false},
		{"service.c::old_read", "function", false, true, false},
		{"service.c::old_format", "function", false, true, false},
		{"service.c::receive", "function", true, false, false},
		{"service.c::on_request", "function", true, false, false},
		{"service.c::public_api", "function", true, false, false},
		{"service.c::label", "function", false, false, false},
		{"service.c::main", "function", true, false, false},
		{"service.cpp::example::Worker", "class", false, false, false},
		{"service.cpp::example::Worker::old", "method", false, true, false},
		{"service.cpp::example::Worker::work", "method", false, false, false},
		{"service.cpp::example::Worker::work@6:5", "method", false, false, false},
		{"service.cpp::example::Worker::outside", "method", false, false, false},
		{"service.cpp::example::Frame", "struct", false, false, false},
		{"service.cpp::example::main", "function", false, false, false},
		{"service.cpp::exported", "function", true, false, false},
		{"service.cpp::keep", "function", false, false, false},
		{"routes.py::hello", "route", true, false, false},
		{"routes.py::post_job", "route", true, false, false},
		{"routes.py::ping", "route", true, false, false},
		{"routes.py::index", "route", true, false, false},
		{"routes.py::Service", "class", false, false, false},
		{"routes.py::Service.old", "method", false, true, false},
		{"routes.py::Service.send", "method", false, false, false},
		{"routes.py::Service.send.normalize", "function", false, false, false},
		{"routes.py::warned", "function", false, true, false},
		{"routes.py::by_instance", "function", false, true, false},
		{"routes.py::literal", "function", false, false, false},
		{"routes.py::documented", "function", false, true, false},
		{"routes.py::cached", "function", false, false, false},
		{"routes.py::remote_method", "function", true, false, false},
		{"routes.py::cli_args", "function", true, false, false},
		{"routes.py::launch", "function", true, false, false},
		{"partial.cpp::intact", "function", false, false, false},
		{"partial.cpp::unfinished", "function", false, false, true},
		{"partial.cpp::Remaining", "struct", false, false, false},
	}
	if stats := f.extract(t, rev); stats != (ExtractStats{ParsedFiles: 5, SkippedFiles: 6, PartialFiles: 1, Symbols: len(want)}) {
		t.Errorf("first extraction = %+v", stats)
	}
	symbols := f.symbols(t, rev)
	if receive := symbols["service.c::receive"]; receive.StartLine != 12 || receive.EndLine != 15 || receive.Language != "c" {
		t.Errorf("C receive range and language: %+v", receive)
	}
	t.Logf("核对 %d 个写入 SQLite 的符号，包括入口、废弃声明和局部语法错误", len(want))
	for _, expected := range want {
		symbol, ok := symbols[expected.ref]
		if !ok || symbol.Kind != expected.kind || symbol.IsEntry != expected.entry || symbol.IsDeprecated != expected.deprecated || symbol.ParseError != expected.broken {
			t.Errorf("%+v: got %+v", expected, symbol)
		}
		delete(symbols, expected.ref)
	}
	if len(symbols) != 0 {
		t.Errorf("unexpected symbols: %+v", symbols)
	}
}

func TestRevisionCacheSurvivesReopenAndTracksVersion(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.write(t, "main.c", "int main(void) { return 0; }\n")
	f.write(t, "lib.cpp", "class Counter { public: int count() { return 2; } };\n")
	f.write(t, "empty.py", "# deliberately contains no symbols\n")
	first := f.revision(t)
	if got := f.extract(t, first); got.ParsedFiles != 3 || got.CacheHits != 0 {
		t.Fatalf("initial extraction: %+v", got)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.db = openFixtureDB(t, f.data)
	f.write(t, "main.c", "int main(void) { return 1; }\n")
	second := f.revision(t)
	if got := f.extract(t, second); got.ParsedFiles != 1 || got.CacheHits != 2 || got.Symbols != 3 {
		t.Fatalf("one modified file: %+v", got)
	}
	t.Log("修改一个文件后，两个未修改文件全部命中缓存（含零符号文件）")
	if err := os.Rename(filepath.Join(f.root, "lib.cpp"), filepath.Join(f.root, "moved.cpp")); err != nil {
		t.Fatal(err)
	}
	third := f.revision(t)
	if got := f.extract(t, third); got.ParsedFiles != 0 || got.CacheHits != 3 {
		t.Fatalf("rename reuses bytes: %+v", got)
	}
	if symbol := f.symbols(t, third)["moved.cpp::Counter::count"]; symbol.Path != "moved.cpp" {
		t.Fatalf("cached symbol has an outdated path: %+v", symbol)
	}
	if err := f.db.WriteTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE revisions SET symbol_analyzer_version = 'earlier-version' WHERE project_id = ?`, f.project.ProjectID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.extract(t, third); got.ParsedFiles != 3 || got.CacheHits != 0 {
		t.Fatalf("cache was reused across analyzer versions: %+v", got)
	}
}

func TestExtractionRejectsStaleSnapshotAndForeignProject(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.write(t, "main.c", "int main(void) { return 0; }\n")
	rev := f.revision(t)
	f.extract(t, rev)
	if _, err := ExtractRevisionSymbols(t.Context(), f.db, "other-project", rev.RevisionID); !errors.Is(err, workspace.ErrPathDenied) {
		t.Fatalf("foreign project: %v", err)
	}
	f.write(t, "main.c", "int main(void) { return 1; }\n")
	if _, err := ExtractRevisionSymbols(t.Context(), f.db, f.project.ProjectID, rev.RevisionID); !errors.Is(err, workspace.ErrRevisionMismatch) {
		t.Fatalf("expected revision mismatch even with a cache hit: %v", err)
	}
	if symbols := f.symbols(t, rev); len(symbols) != 1 {
		t.Fatalf("failed extraction changed the existing snapshot: %+v", symbols)
	}
}

func TestRepeatingExtractionPreservesDerivedSymbolState(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.write(t, "main.c", "int main(void) { return 0; }\n")
	rev := f.revision(t)
	f.extract(t, rev)
	if err := f.db.WriteTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE symbols SET reachability = 'entry', attacker_reachable = 1, entry_distance = 0 WHERE revision_id = ?`, rev.RevisionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.extract(t, rev); got != (ExtractStats{CacheHits: 1, Symbols: 1}) {
		t.Fatalf("repeat extraction: %+v", got)
	}
	var reachability string
	var reachable bool
	var distance int
	err := f.db.ReadDB().QueryRowContext(t.Context(), `SELECT reachability, attacker_reachable, entry_distance
		FROM symbols WHERE revision_id = ? AND symbol_ref = 'main.c::main'`, rev.RevisionID).Scan(&reachability, &reachable, &distance)
	if err != nil || reachability != "entry" || !reachable || distance != 0 {
		t.Fatalf("derived state after repeat = (%q, %t, %d), err=%v", reachability, reachable, distance, err)
	}
	f.project.DeniedPaths = []string{"main.c"}
	if err := f.db.WriteTx(t.Context(), func(tx *sql.Tx) error { return f.db.UpdateProject(t.Context(), tx, f.project) }); err != nil {
		t.Fatal(err)
	}
	if got := f.extract(t, rev); got != (ExtractStats{SkippedFiles: 1}) {
		t.Fatalf("extraction after a scope change: %+v", got)
	}
	if got := f.symbols(t, rev); len(got) != 0 {
		t.Fatalf("out-of-scope symbols retained: %+v", got)
	}
}
