package analyzer

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func (f *workspaceFixture) graph(t *testing.T, rev *store.Revision) *GraphStats {
	t.Helper()
	stats, err := BuildCallGraphAndReachability(t.Context(), f.db, f.project.ProjectID, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	return stats
}

func (f *workspaceFixture) checkReach(t *testing.T, rev *store.Revision, ref, state string, distance int) {
	t.Helper()
	var got reachability
	var attacker bool
	err := f.db.ReadDB().QueryRowContext(t.Context(), `SELECT reachability, entry_distance, attacker_reachable
		FROM symbols WHERE revision_id = ? AND symbol_ref = ?`, rev.RevisionID, ref).Scan(&got.state, &got.distance, &attacker)
	// 入口函数本身（state=entry, distance=0）即攻击者可达，因此 entry 与 reachable 的 attacker_reachable 均为 true。
	if err != nil || got != (reachability{state, distance}) || attacker != (state == "entry" || state == "reachable") {
		t.Errorf("%s: reachability=%+v attacker=%t err=%v; want %s at %d", ref, got, attacker, err, state, distance)
	}
}

func TestCallGraphStatesAndQueries(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.write(t, "main.c", "#include \"api/chain.h\"\nint main(void) { return first(); }\nint unused(void) { return 0; }\n")
	f.write(t, "api/chain.h", "int first(void);\n")
	f.write(t, "api/chain.c", "int first(void) { return leaf(); }\n")
	f.write(t, "other/chain.c", "int first(void) { return 10; }\n")
	f.write(t, "ambiguous.c", "int ambiguous(void) { return first(); }\n")
	f.write(t, "leaf.c", `int leaf(void) { return leaf(); }
int a(void) { return b(); }
int b(void) { return a(); }
int through(int (*fn)(void)) { return fn(); }
int (*table[])(void) = {leaf};
int indirect(void) { return table[0](); }
void register_callback(void) { table[0] = leaf; }
`)
	f.write(t, "late.py", "def broken():\n    return )\n")
	f.write(t, "reflect.py", "import importlib as lib\ndef reflect(obj, name):\n    return getattr(obj, name)()\ndef load(name):\n    return lib.import_module(name)\n")
	rev := f.revision(t)
	stats := f.graph(t, rev)
	if *stats != (GraphStats{Symbols: 14, Edges: 5, Entry: 1, Reachable: 2, Unreferenced: 2, Unreachable: 2, Unknown: 7}) {
		t.Errorf("graph stats = %+v", stats)
	}
	f.checkReach(t, rev, "main.c::main", "entry", 0)
	f.checkReach(t, rev, "api/chain.c::first", "reachable", 1)
	f.checkReach(t, rev, "leaf.c::leaf", "reachable", 2)
	f.checkReach(t, rev, "main.c::unused", "unreferenced", -1)
	f.checkReach(t, rev, "other/chain.c::first", "unreferenced", -1)
	f.checkReach(t, rev, "ambiguous.c::ambiguous", "unknown", -1)
	f.checkReach(t, rev, "leaf.c::a", "unreachable", -1)
	f.checkReach(t, rev, "leaf.c::b", "unreachable", -1)
	f.checkReach(t, rev, "leaf.c::through", "unknown", -1)
	f.checkReach(t, rev, "leaf.c::indirect", "unknown", -1)
	f.checkReach(t, rev, "leaf.c::register_callback", "unknown", -1)
	f.checkReach(t, rev, "late.py::broken", "unknown", -1)
	f.checkReach(t, rev, "reflect.py::reflect", "unknown", -1)
	f.checkReach(t, rev, "reflect.py::load", "unknown", -1)

	start := time.Now()
	callees, err := GetCallees(t.Context(), f.db, rev.RevisionID, "main.c::main", 2)
	t.Logf("GetCallees(2): %s", time.Since(start))
	if err != nil || len(callees) != 2 || callees[0].CalleeRef != "api/chain.c::first" ||
		callees[0].Confidence != "heuristic" || callees[1].CalleeRef != "leaf.c::leaf" {
		t.Fatalf("callees: %+v (%v)", callees, err)
	}
	start = time.Now()
	callers, err := GetCallers(t.Context(), f.db, rev.RevisionID, "leaf.c::leaf", 2)
	t.Logf("GetCallers(2): %s", time.Since(start))
	if err != nil || len(callers) != 3 || callers[0].CallerRef != "api/chain.c::first" ||
		callers[1].CallerRef != "leaf.c::leaf" || callers[2].CallerRef != "main.c::main" {
		t.Fatalf("callers: %+v (%v)", callers, err)
	}
	info, err := FindSymbols(t.Context(), f.db, rev.RevisionID, "LEAF.C::LEAF", 1)
	if err != nil || len(info) != 1 || info[0].EntryDistance != 2 || !info[0].AttackerReachable {
		t.Fatalf("find_symbol: %+v (%v)", info, err)
	}
	if rebuilt := f.graph(t, rev); *rebuilt != *stats {
		t.Fatalf("rebuild: %+v; first build: %+v", rebuilt, stats)
	}
}

func TestCallGraphAcrossLanguages(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		from    string
		to      string
		unknown string
	}{
		{"cpp", map[string]string{
			"main.cpp": "#include \"core.hpp\"\nint main() { return core::work(); }\n",
			"core.hpp": "namespace core { int work(); }\n",
			"core.cpp": "namespace core { int work() { return 5; } }\nstruct Source { virtual int read(); };\nint unknown(Source &s) { return s.read(); }\n",
		}, "main.cpp::main", "core.cpp::core::work", "core.cpp::unknown"},
		{"python", map[string]string{
			"pkg/main.py": "from .lib import work as run\ndef main():\n    return run()\nif __name__ == '__main__':\n    main()\n",
			"pkg/lib.py":  "def work():\n    return 5\n",
			"decoy.py":    "def work():\n    return 0\n",
		}, "pkg/main.py::main", "pkg/lib.py::work", ""},
		{"java", map[string]string{
			"launch/Main.java": "package launch; import util.Work; class Main { public static void main(String[] args) { Work.run(); } void reflect(Class<?> c) throws Exception { c.getDeclaredMethod(\"work\"); } }",
			"util/Work.java":   "package util; public class Work { public static void run() {} }",
			"decoy/Work.java":  "package decoy; public class Work { public static void run() {} }",
		}, "launch/Main.java::Main.main", "util/Work.java::Work.run", "launch/Main.java::Main.reflect"},
		{"go", map[string]string{
			"go.mod":         "module example.test/fixture\n\ngo 1.27\n",
			"cmd/main.go":    "package main\nimport \"example.test/fixture/work\"\nfunc main() { service.Run(); invoke() }\n",
			"cmd/alias.go":   "package main\nimport task \"example.test/fixture/work\"\nfunc invoke() { task.Run() }\n",
			"work/work.go":   "package service\nfunc Run() { helper() }\n",
			"work/helper.go": "package service\nfunc helper() {}\nfunc invoke(fn func()) { fn() }\n",
			"decoy/decoy.go": "package service\nfunc Run() {}\n",
		}, "cmd/main.go::main", "work/work.go::Run", "work/helper.go::invoke"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			for name, src := range tc.files {
				f.write(t, name, src)
			}
			rev := f.revision(t)
			f.graph(t, rev)
			edges, err := GetCallees(t.Context(), f.db, rev.RevisionID, tc.from, 1)
			wantEdges := 1
			if tc.name == "go" {
				wantEdges = 2
			}
			if err != nil || len(edges) != wantEdges || edges[len(edges)-1].CalleeRef != tc.to ||
				edges[len(edges)-1].Confidence != "exact" {
				t.Fatalf("want exact %s -> %s; got %+v (%v)", tc.from, tc.to, edges, err)
			}
			f.checkReach(t, rev, tc.from, "entry", 0)
			f.checkReach(t, rev, tc.to, "reachable", 1)
			if tc.unknown != "" {
				f.checkReach(t, rev, tc.unknown, "unknown", -1)
			}
			if tc.name == "go" {
				f.checkReach(t, rev, "work/helper.go::helper", "reachable", 2)
				edges, err := GetCallees(t.Context(), f.db, rev.RevisionID, "cmd/alias.go::invoke", 1)
				if err != nil || len(edges) != 1 || edges[0].CalleeRef != tc.to || edges[0].Confidence != "exact" {
					t.Fatalf("Go import alias: %+v (%v)", edges, err)
				}
			}
		})
	}
}

func TestCallGraphLargeCycleAndRevisionIsolation(t *testing.T) {
	f := newWorkspaceFixture(t)
	var src strings.Builder
	src.WriteString("package main\nfunc main() { step0() }\n")
	const size = 1100
	for i := range size {
		fmt.Fprintf(&src, "func step%d() { step%d() }\n", i, (i+1)%size)
	}
	f.write(t, "large.go", src.String())
	rev := f.revision(t)
	start := time.Now()
	stats := f.graph(t, rev)
	t.Logf("Build %d symbols and %d edges: %s", stats.Symbols, stats.Edges, time.Since(start))
	if stats.Symbols != size+1 || stats.Edges != size+1 || stats.Entry != 1 ||
		stats.Reachable != GraphDepth || stats.Unknown != size-GraphDepth {
		t.Fatalf("large graph: %+v", stats)
	}
	f.checkReach(t, rev, "large.go::step7", "reachable", 8)
	f.checkReach(t, rev, "large.go::step8", "unknown", -1)
	start = time.Now()
	edges, err := GetCallees(t.Context(), f.db, rev.RevisionID, "large.go::main", 100)
	t.Logf("GetCallees(8) on large graph: %s", time.Since(start))
	if err != nil || len(edges) != GraphDepth || edges[len(edges)-1].CalleeRef != "large.go::step7" {
		t.Fatalf("bounded edges: %+v (%v)", edges, err)
	}
	f.write(t, "large.go", "package main\nfunc main() {}\n")
	if _, err := BuildCallGraphAndReachability(t.Context(), f.db, f.project.ProjectID, rev.RevisionID); !errors.Is(err, workspace.ErrRevisionMismatch) {
		t.Fatalf("changed source accepted: %v", err)
	}
	next := f.revision(t)
	if stats := f.graph(t, next); stats.Symbols != 1 || stats.Edges != 0 {
		t.Fatalf("new revision: %+v", stats)
	}
	old, err := GetCallees(t.Context(), f.db, rev.RevisionID, "large.go::main", 1)
	if err != nil || len(old) != 1 {
		t.Fatalf("previous revision lost its graph: %+v (%v)", old, err)
	}
	if _, err := BuildCallGraphAndReachability(t.Context(), f.db, "different-project", rev.RevisionID); !errors.Is(err, workspace.ErrPathDenied) {
		t.Fatalf("revision accepted for different project: %v", err)
	}
}
