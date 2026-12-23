package analyzer

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestCTaintUnboundedAndBoundedGuards(t *testing.T) {
	ctx := t.Context()

	vulnSrc := []byte(`
#include <string.h>
#include <sys/socket.h>
void handle_packet(int fd) {
    char buf[64];
    int n = recv(fd, buf, 256, 0);
    memcpy(buf, buf, n);
}
`)
	entry, err := analyzeFileStage0(ctx, "net.c", "c", vulnSrc, map[string]bool{"net.c::handle_packet": true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasTaint(entry.taints, "buffer_copy", false) {
		t.Fatalf("expected unsanitized buffer_copy taint for recv->memcpy, got %+v", entry.taints)
	}

	guardReturnSrc := []byte(`
#include <string.h>
#include <sys/socket.h>
int handle_packet(int fd) {
    char buf[64];
    int n = recv(fd, buf, 256, 0);
    if (n >= sizeof(buf)) {
        return -1;
    }
    memcpy(buf, buf, n);
    return 0;
}
`)
	entry, err = analyzeFileStage0(ctx, "net_safe.c", "c", guardReturnSrc, map[string]bool{"net_safe.c::handle_packet": true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasTaint(entry.taints, "buffer_copy", true) || hasTaint(entry.taints, "buffer_copy", false) {
		t.Fatalf("expected sanitized=true buffer_copy taint after bounds guard, got %+v", entry.taints)
	}

	wrappedGuardSrc := []byte(`
#include <string.h>
#include <sys/socket.h>
void handle_packet(int fd) {
    char buf[64];
    int n = recv(fd, buf, 256, 0);
    if (n < sizeof(buf)) {
        memcpy(buf, buf, n);
    }
}
`)
	entry, err = analyzeFileStage0(ctx, "net_wrap.c", "c", wrappedGuardSrc, map[string]bool{"net_wrap.c::handle_packet": true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasTaint(entry.taints, "buffer_copy", true) || hasTaint(entry.taints, "buffer_copy", false) {
		t.Fatalf("expected sanitized=true inside wrapped bounds check, got %+v", entry.taints)
	}
}

func TestCppTaintArgvToSystem(t *testing.T) {
	src := []byte(`
#include <cstdlib>
#include <cstdio>
int main(int argc, char** argv) {
    char cmd[128];
    std::snprintf(cmd, sizeof(cmd), "echo %s", argv[1]);
    std::system(cmd);
    return 0;
}
`)
	entry, err := analyzeFileStage0(t.Context(), "cli.cpp", "cpp", src, map[string]bool{"cli.cpp::main": true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasTaint(entry.taints, "cmd_exec", false) {
		t.Fatalf("expected unsanitized cmd_exec taint for argv->system, got %+v", entry.taints)
	}
}

func TestPythonTaintAndSanitizers(t *testing.T) {
	vulnSrc := []byte(`
import subprocess
from flask import request

def run_cmd():
    target = request.args.get("host")
    subprocess.run(f"ping {target}", shell=True)

def query_bad(cursor):
    uid = request.args.get("id")
    cursor.execute(f"SELECT * FROM users WHERE id = {uid}")
`)
	entry, err := analyzeFileStage0(t.Context(), "app.py", "python", vulnSrc, map[string]bool{"app.py::run_cmd": true, "app.py::query_bad": true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasTaint(entry.taints, "cmd_exec", false) {
		t.Fatalf("expected unsanitized cmd_exec taint, got %+v", entry.taints)
	}
	if !hasTaint(entry.taints, "sql_concat", false) {
		t.Fatalf("expected unsanitized sql_concat taint, got %+v", entry.taints)
	}

	safeSrc := []byte(`
import shlex
import subprocess
import yaml
from flask import request

ALLOWED = {"a", "b"}

def run_safe():
    target = shlex.quote(request.args.get("host"))
    subprocess.run(f"ping {target}", shell=True)

def query_safe(cursor):
    uid = request.args.get("id")
    cursor.execute("SELECT * FROM users WHERE id = ?", (uid,))

def query_allow(cursor):
    uid = request.args.get("id")
    if uid not in ALLOWED:
        raise ValueError("blocked")
    cursor.execute(f"SELECT * FROM users WHERE id = {uid}")

def load_cfg(raw):
    return yaml.load(raw, Loader=yaml.SafeLoader)
`)
	safe, err := analyzeFileStage0(t.Context(), "safe.py", "python", safeSrc, map[string]bool{
		"safe.py::run_safe": true, "safe.py::query_safe": true, "safe.py::query_allow": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if hasTaint(safe.taints, "cmd_exec", false) {
		t.Fatalf("expected shlex.quote to sanitize cmd_exec, got %+v", safe.taints)
	}
	if hasTaint(safe.taints, "sql_concat", false) {
		t.Fatalf("expected parameterized SQL and allowlist to suppress unsanitized sql_concat, got %+v", safe.taints)
	}
	for _, s := range safe.sinks {
		if s.Kind == "deserialization" {
			t.Fatalf("expected SafeLoader yaml.load not to trigger deserialization sink, got %+v", safe.sinks)
		}
	}
}

func TestAnalyzeRevisionZeroLLMAndCacheAndRegex(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()

	writeFile(t, filepath.Join(rootDir, "vuln.c"), `
#include <string.h>
#include <sys/socket.h>
const char *api_key = "SUPER_SECRET_TOKEN_VALUE_12345";
int main(int fd) {
    char buf[16];
    int n = recv(fd, buf, 128, 0);
    memcpy(buf, buf, n);
    return 0;
}
`)
	writeFile(t, filepath.Join(rootDir, "web.py"), `
import requests
def fetch(url):
    return requests.get(url, verify=False)
`)

	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	proj := &store.Project{RootPath: rootDir, Name: "stage0-test", AllowedPaths: []string{"."}, DeniedPaths: []string{".env", ".git", "secrets"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, proj) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}

	b1, err := AnalyzeRevision(ctx, db, proj.ProjectID, rev.RevisionID, AnalyzeOpts{EnableSemgrep: false})
	if err != nil {
		t.Fatal(err)
	}
	if b1.SemgrepSkippedReason != "semgrep_disabled" {
		t.Fatalf("expected semgrep_disabled, got %q", b1.SemgrepSkippedReason)
	}
	if b1.TotalUnsanitized == 0 || b1.TotalSinks == 0 || len(b1.Files) != 2 {
		t.Fatalf("unexpected stage0 bundle: %+v", b1)
	}
	var sawSecret, sawTLS bool
	for _, f := range b1.Files {
		for _, sig := range f.RegexHits {
			if sig.RuleID == "hardcoded_secret" {
				sawSecret = true
			}
			if sig.RuleID == "disabled_tls_verify" {
				sawTLS = true
			}
		}
	}
	if !sawSecret || !sawTLS {
		t.Fatalf("expected regex signals for secret and TLS disable, got secret=%v tls=%v", sawSecret, sawTLS)
	}

	// 第二次调用应命中 file_hash 缓存，且全程零 LLM 调用。
	b2, err := AnalyzeRevision(ctx, db, proj.ProjectID, rev.RevisionID, AnalyzeOpts{EnableSemgrep: false})
	if err != nil {
		t.Fatal(err)
	}
	if b2.CacheHits != 2 {
		t.Fatalf("expected 2 stage0 cache hits, got %d", b2.CacheHits)
	}
	var modelCalls int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls`).Scan(&modelCalls); err != nil {
		t.Fatal(err)
	}
	if modelCalls != 0 {
		t.Fatalf("stage0 must execute zero LLM calls, got %d", modelCalls)
	}
}

func TestAnalyzeRevisionCacheIsolatesIdenticalContentAcrossPaths(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	sameBody := "int main(void) { return 0; }\n"
	writeFile(t, filepath.Join(rootDir, "pay", "copy.c"), sameBody)
	writeFile(t, filepath.Join(rootDir, "payment", "copy.c"), sameBody)

	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	proj := &store.Project{RootPath: rootDir, Name: "cache-iso", AllowedPaths: []string{"."}, DeniedPaths: []string{".git"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, proj) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := AnalyzeRevision(ctx, db, proj.ProjectID, rev.RevisionID, AnalyzeOpts{EnableSemgrep: false})
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]FileProfile{}
	for _, f := range bundle.Files {
		byPath[f.Path] = f
	}
	if len(byPath["pay/copy.c"].Entrypoints) != 1 || byPath["pay/copy.c"].Entrypoints[0].SymbolRef != "pay/copy.c::main" {
		t.Fatalf("pay/copy.c symbol corrupted by cache: %+v", byPath["pay/copy.c"].Entrypoints)
	}
	if len(byPath["payment/copy.c"].Entrypoints) != 1 || byPath["payment/copy.c"].Entrypoints[0].SymbolRef != "payment/copy.c::main" {
		t.Fatalf("payment/copy.c symbol corrupted by cache: %+v", byPath["payment/copy.c"].Entrypoints)
	}
	if !byPath["pay/copy.c"].AttackerReachable || !byPath["payment/copy.c"].AttackerReachable {
		t.Fatalf("expected standalone main() marked attacker_reachable=true: %+v", bundle.Files)
	}
}

func TestCMacroAliasAndFlaskParamRouteAndSubprocessShell(t *testing.T) {
	ctx := t.Context()
	cSrc := []byte(`
#define EXECL _execl
void run_cmd(char *data) {
    EXECL("/bin/sh", "/bin/sh", "-c", data, 0);
}
`)
	cEntry, err := analyzeFileStage0(ctx, "macro.c", "c", cSrc, map[string]bool{"macro.c::run_cmd": true})
	if err != nil {
		t.Fatal(err)
	}
	foundExec := false
	for _, s := range cEntry.sinks {
		if s.Kind == "cmd_exec" && s.Callee == "_execl" {
			foundExec = true
		}
	}
	if !foundExec {
		t.Fatalf("expected macro EXECL->_execl detected as cmd_exec sink, got %+v", cEntry.sinks)
	}

	pySrc := []byte(`
import subprocess
def init(app):
    @app.route('/api/item', methods=['POST'])
    def handler_post():
        return subprocess.run(["sh", "-c", "echo hi"], capture_output=True)
`)
	syms, err := ExtractFileSymbols(ctx, "handler.py", pySrc)
	if err != nil {
		t.Fatal(err)
	}
	foundRoute := false
	for _, sym := range syms {
		if sym.SymbolRef == "handler.py::init.handler_post" && sym.Kind == "route" && sym.IsEntry {
			foundRoute = true
		}
	}
	if !foundRoute {
		t.Fatalf("expected @app.route inside def init(app) recognized as route entrypoint")
	}
	pyEntry, err := analyzeFileStage0(ctx, "handler.py", "python", pySrc, map[string]bool{"handler.py::init.handler_post": true})
	if err != nil {
		t.Fatal(err)
	}
	foundSub := false
	for _, s := range pyEntry.sinks {
		if s.Kind == "cmd_exec" && s.Callee == "subprocess.run" {
			foundSub = true
		}
	}
	if !foundSub {
		t.Fatalf("expected subprocess.run(['sh','-c',...]) detected as cmd_exec sink, got %+v", pyEntry.sinks)
	}
}

func hasTaint(paths []TaintPath, sinkKind string, sanitized bool) bool {
	for _, p := range paths {
		if p.SinkKind == sinkKind && p.Sanitized == sanitized {
			return true
		}
	}
	return false
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
