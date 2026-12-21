package analyzer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJavaAndGoRevisionSymbols(t *testing.T) {
	f := newWorkspaceFixture(t)
	fixtures := []string{"JavaFixture.java", "entry.go", "library.go"}
	for _, file := range fixtures {
		source, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		f.write(t, file, string(source))
	}
	type expectation struct {
		ref, kind         string
		entry, deprecated bool
	}
	want := []expectation{
		{"JavaFixture.java::JavaFixture", "class", false, false},
		{"JavaFixture.java::JavaFixture.JavaFixture", "method", false, false},
		{"JavaFixture.java::JavaFixture.main", "method", true, false},
		{"JavaFixture.java::JavaFixture.main@6:5", "method", false, false},
		{"JavaFixture.java::JavaFixture.old", "method", false, true},
		{"JavaFixture.java::JavaFixture.documented", "method", false, true},
		{"JavaFixture.java::JavaFixture.ordinary", "method", false, false},
		{"JavaFixture.java::JavaFixture.Nested", "class", false, false},
		{"JavaFixture.java::JavaFixture.Nested.main", "method", false, false},
		{"JavaFixture.java::Action", "interface", false, false},
		{"JavaFixture.java::Action.run", "method", false, false},
		{"JavaFixture.java::State", "enum", false, false},
		{"JavaFixture.java::Count", "record", false, false},
		{"JavaFixture.java::Count.Count", "method", false, false},
		{"JavaFixture.java::Variadic", "class", false, false},
		{"JavaFixture.java::Variadic.main", "method", true, false},
		{"JavaFixture.java::Postfix", "class", false, false},
		{"JavaFixture.java::Postfix.main", "method", true, false},
		{"JavaFixture.java::Matrix", "class", false, false},
		{"JavaFixture.java::Matrix.main", "method", false, false},
		{"JavaFixture.java::InstanceMain", "class", false, false},
		{"JavaFixture.java::InstanceMain.main", "method", false, false},
		{"entry.go::Box", "struct", false, false},
		{"entry.go::Box.Read", "method", false, true},
		{"entry.go::Box.main", "method", false, false},
		{"entry.go::Reader", "interface", false, false},
		{"entry.go::Reader.Read", "method", false, false},
		{"entry.go::Number", "type", false, false},
		{"entry.go::OldNumber", "type", false, true},
		{"entry.go::NewNumber", "type", false, false},
		{"entry.go::helper", "function", false, false},
		{"entry.go::first", "function", false, false},
		{"entry.go::next", "function", false, false},
		{"entry.go::main", "function", true, false},
		{"library.go::main", "function", false, false},
	}
	rev := f.revision(t)
	if stats := f.extract(t, rev); stats != (ExtractStats{ParsedFiles: 3, Symbols: len(want)}) {
		t.Fatalf("Java and Go extraction: %+v", stats)
	}
	symbols := f.symbols(t, rev)
	for _, expected := range want {
		symbol, ok := symbols[expected.ref]
		lang := "go"
		if strings.HasPrefix(expected.ref, "JavaFixture.java::") {
			lang = "java"
		}
		if !ok || symbol.Language != lang || symbol.Kind != expected.kind || symbol.IsEntry != expected.entry || symbol.IsDeprecated != expected.deprecated || symbol.ParseError {
			t.Errorf("%+v: got %+v", expected, symbol)
		}
		delete(symbols, expected.ref)
	}
	if len(symbols) != 0 {
		t.Errorf("unexpected Java or Go symbols: %+v", symbols)
	}
	t.Logf("核对 %d 个 Java/Go 符号及入口、废弃声明", len(want))
	f.write(t, "library.go", "package library\nfunc main() {}\nfunc updated() {}\n")
	changed := f.revision(t)
	if stats := f.extract(t, changed); stats != (ExtractStats{ParsedFiles: 1, CacheHits: 2, Symbols: len(want) + 1}) {
		t.Fatalf("Java and Go incremental extraction: %+v", stats)
	}
	if got := f.symbols(t, changed)["JavaFixture.java::JavaFixture.main"]; !got.IsEntry {
		t.Fatalf("Java entry flag missing after cache hit: %+v", got)
	}
	t.Log("修改一个 Go 文件后，未修改的 Java 和 Go 文件均命中缓存（2/2）")
}

func TestJavaAndGoPartialSyntax(t *testing.T) {
	for _, fixture := range []struct{ file, source, owner string }{
		{"partial.java", "class Partial { int intact() { return 1; } int broken() { return 1 + ; } }", "Partial."},
		{"partial.go", "package partial\nfunc intact() int { return 1 }\nfunc broken() int { return 1 + }\n", ""},
	} {
		t.Run(fixture.file, func(t *testing.T) {
			symbols, err := ExtractFileSymbols(t.Context(), fixture.file, []byte(fixture.source))
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, symbol := range symbols {
				seen[symbol.SymbolRef] = symbol.ParseError
			}
			intact, found := seen[fixture.file+"::"+fixture.owner+"intact"]
			if !found || intact || !seen[fixture.file+"::"+fixture.owner+"broken"] {
				t.Fatalf("partial syntax flags = %+v", seen)
			}
		})
	}
}
