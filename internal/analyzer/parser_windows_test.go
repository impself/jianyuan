package analyzer

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestParserFiveHundredFiles(t *testing.T) {
	const functions = 120
	var c, cpp, py, java, golang strings.Builder
	java.WriteString("class Many {\n")
	golang.WriteString("package many\n")
	for i := range functions {
		fmt.Fprintf(&c, "int c%d(int x) { if (x > 0) { return x + %d; } return x; }\n", i, i)
		fmt.Fprintf(&cpp, "int cpp%d(int x) { if (x > 0) { return x + %d; } return x; }\n", i, i)
		fmt.Fprintf(&py, "def py%d(x):\n    if x > 0:\n        return x + %d\n    return x\n", i, i)
		if i < functions-1 {
			fmt.Fprintf(&java, "int java%d(int x) { if (x > 0) { return x + %d; } return x; }\n", i, i)
		}
		fmt.Fprintf(&golang, "func go%d(x int) int { if x > 0 { return x + %d }; return x }\n", i, i)
	}
	java.WriteString("}\n")
	extensions := []string{".c", ".cpp", ".py", ".java", ".go"}
	sources := [][]byte{[]byte(c.String()), []byte(cpp.String()), []byte(py.String()), []byte(java.String()), []byte(golang.String())}
	root := t.TempDir()
	var files [530]string
	for i := range files {
		language := i % len(sources)
		files[i] = filepath.Join(root, fmt.Sprintf("file-%03d%s", i, extensions[language]))
		if err := os.WriteFile(files[i], sources[language], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	parse := func(first, last int) {
		for _, file := range files[first:last] {
			source, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			name := filepath.Base(file)
			symbols, err := ExtractFileSymbols(t.Context(), name, source)
			if err != nil || len(symbols) != functions {
				t.Fatalf("%s: got %d symbols: %v", name, len(symbols), err)
			}
			if slices.ContainsFunc(symbols, func(symbol ExtractedSymbol) bool { return symbol.ParseError }) {
				t.Fatalf("%s: syntax error in the parser stress fixture", name)
			}
		}
	}
	parse(0, 30)
	before := privateBytes(t)
	parse(30, 280)
	middle := privateBytes(t)
	parse(280, 530)
	after := privateBytes(t)
	t.Logf("500 files, 60000 symbols; private bytes before=%d after250=%d after500=%d", before, middle, after)
	if after-middle > 16<<20 || after-before > 32<<20 {
		t.Error("native parser memory did not stabilize")
	}
}

func privateBytes(t *testing.T) int64 {
	t.Helper()
	debug.FreeOSMemory()
	var counters struct {
		Size, Faults uint32
		Other        [8]uintptr
		PrivateUsage uintptr
	}
	size := unsafe.Sizeof(counters)
	counters.Size = uint32(size)
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")
	ok, _, err := proc.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&counters)), size)
	if ok == 0 {
		t.Fatalf("K32GetProcessMemoryInfo: %v", err)
	}
	return int64(counters.PrivateUsage)
}
