package sandbox

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

type sandboxEnv struct {
	db      *store.DB
	dataDir string
	workDir string
	project *store.Project
	rev     *store.Revision
}

func newSandboxEnv(t *testing.T) *sandboxEnv {
	t.Helper()
	ctx := t.Context()
	dataDir := filepath.Join(t.TempDir(), "data")
	workDir := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, workDir, ".env", "SECRET_CANARY_999\n")
	writeFile(t, workDir, "sub/.env", "NESTED_CANARY_888\n")
	writeFile(t, workDir, "secrets/key.pem", "PRIVATE_KEY\n")
	writeFile(t, workDir, ".git/config", "[core]\n")
	writeFile(t, workDir, "main.txt", "hello-sandbox\n")

	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	p := &store.Project{RootPath: workDir, Name: "sandbox-demo"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, p) }); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	rev, err := workspace.CreateRevision(ctx, db, p)
	if err != nil {
		t.Fatalf("CreateRevision: %v", err)
	}
	return &sandboxEnv{db: db, dataDir: dataDir, workDir: workDir, project: p, rev: rev}
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunIsolatedBlockedWithoutContainer(t *testing.T) {
	env := newSandboxEnv(t)
	runner, err := NewRunner(env.db, env.dataDir, BackendNone)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	sentinel := filepath.Join(t.TempDir(), "must-not-exist.txt")
	res, err := runner.RunIsolated(t.Context(), ExecSpec{
		ProjectID:    env.project.ProjectID,
		RevisionID:   env.rev.RevisionID,
		Kind:         "terminal",
		WorkDir:      env.workDir,
		ReadOnlyWork: true,
		DeniedPaths:  []string{".env", "secrets"},
		Image:        "alpine:3.20",
		Command:      []string{"cmd", "/c", "echo pwned > " + sentinel},
	})
	if !errors.Is(err, ErrContainerUnavailable) {
		t.Fatalf("expected ErrContainerUnavailable, got %v", err)
	}
	if res == nil || res.Status != "blocked" || res.Runtime != BackendNone || res.Reason != ReasonRuntimeUnavailable {
		t.Fatalf("unexpected blocked result: %+v", res)
	}
	if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("command must NEVER execute on host when container is unavailable")
	}
	var status, backend, reason string
	if err := env.db.ReadDB().QueryRowContext(t.Context(),
		`SELECT status, runtime_backend, reason FROM executions WHERE execution_id = ?`, res.ExecutionID).
		Scan(&status, &backend, &reason); err != nil {
		t.Fatalf("query execution row: %v", err)
	}
	if status != "blocked" || backend != BackendNone || reason != ReasonRuntimeUnavailable {
		t.Fatalf("unexpected execution row: status=%q backend=%q reason=%q", status, backend, reason)
	}
}

func TestBuildContainerArgsFiveLayerIsolation(t *testing.T) {
	env := newSandboxEnv(t)
	runner, err := NewRunner(env.db, env.dataDir, BackendNone)
	if err != nil {
		t.Fatal(err)
	}
	maskDir, maskFile, err := runner.ensureEmptyMasks()
	if err != nil {
		t.Fatalf("ensureEmptyMasks: %v", err)
	}
	// 第二次调用直接复用已存在的 0 字节只读遮罩文件。
	if d2, f2, err := runner.ensureEmptyMasks(); err != nil || d2 != maskDir || f2 != maskFile {
		t.Fatalf("ensureEmptyMasks not idempotent: %q %q %v", d2, f2, err)
	}
	masks, err := collectDeniedMasks(env.workDir, nil, []string{".env", "secrets"})
	if err != nil {
		t.Fatalf("collectDeniedMasks: %v", err)
	}
	wantMasks := []deniedMask{
		{Rel: ".env", IsDir: false},
		{Rel: ".git", IsDir: true},
		{Rel: "secrets", IsDir: true},
		{Rel: "sub/.env", IsDir: false},
	}
	if !slices.Equal(masks, wantMasks) {
		t.Fatalf("masks mismatch:\n got %+v\nwant %+v", masks, wantMasks)
	}

	args, iso := buildContainerArgs("yuanjian-t1", "T1", env.workDir, maskDir, maskFile, masks, ExecSpec{
		ReadOnlyWork: true,
		AllowNetwork: false,
		Image:        "alpine:3.20",
		Command:      []string{"cat", "/workspace/.env"},
	})
	joined := strings.Join(args, " ")
	for _, required := range []string{
		"--rm", "-i",
		"--name yuanjian-t1",
		"--label yuanjian.app=1",
		"--label yuanjian.run_id=T1",
		"--network=none",
		"--cpus=2",
		"--memory=2g",
		"--pids-limit=256",
		"--security-opt=no-new-privileges",
		"--cap-drop=ALL",
		env.workDir + ":/workspace:ro",
		maskFile + ":/workspace/.env:ro",
		maskFile + ":/workspace/sub/.env:ro",
		maskDir + ":/workspace/secrets:ro",
		maskDir + ":/workspace/.git:ro",
		"-w /workspace alpine:3.20 cat /workspace/.env",
	} {
		if !strings.Contains(joined, required) {
			t.Errorf("missing isolation arg %q in %q", required, joined)
		}
	}
	if iso.Network != "none" || !iso.ReadOnly || iso.CapDrop != "ALL" {
		t.Fatalf("unexpected isolation record: %+v", iso)
	}

	netArgs, netIso := buildContainerArgs("yuanjian-t2", "T2", env.workDir, maskDir, maskFile, masks, ExecSpec{
		ReadOnlyWork: false,
		AllowNetwork: true,
		Image:        "alpine:3.20",
		Command:      []string{"true"},
	})
	if slices.Contains(netArgs, "--network=none") || netIso.Network != "bridge" || !slices.Contains(netArgs, env.workDir+":/workspace:rw") {
		t.Fatalf("allow-network / rw args mismatch: %v %+v", netArgs, netIso)
	}
}

func TestRunIsolatedValidationAndMaskLimit(t *testing.T) {
	env := newSandboxEnv(t)
	runner, err := NewRunner(env.db, env.dataDir, BackendNone)
	if err != nil {
		t.Fatal(err)
	}
	badSpecs := []ExecSpec{
		{RevisionID: env.rev.RevisionID, Kind: "invalid", WorkDir: env.workDir, Image: "alpine", Command: []string{"true"}},
		{RevisionID: "", Kind: "test", WorkDir: env.workDir, Image: "alpine", Command: []string{"true"}},
		{RevisionID: env.rev.RevisionID, Kind: "test", WorkDir: "relative", Image: "alpine", Command: []string{"true"}},
		{RevisionID: env.rev.RevisionID, Kind: "test", WorkDir: env.workDir, Image: "", Command: []string{"true"}},
		{RevisionID: env.rev.RevisionID, Kind: "test", WorkDir: env.workDir, Image: "alpine", Command: nil},
	}
	for _, spec := range badSpecs {
		if _, err := runner.RunIsolated(t.Context(), spec); err == nil {
			t.Errorf("expected invalid spec rejected: %+v", spec)
		}
	}
	if _, err := collectDeniedMasks(env.workDir, nil, []string{"../escape"}); err == nil {
		t.Fatal("expected escaping denied_paths rejected")
	}

	manyDir := t.TempDir()
	for i := range maxDeniedMounts + 1 {
		writeFile(t, manyDir, fmt.Sprintf("d%d/.env", i), "x\n")
	}
	if _, err := collectDeniedMasks(manyDir, nil, []string{".env"}); err == nil {
		t.Fatal("expected mask count limit error")
	}
	if isContainerID("abc; rm -rf /") || !isContainerID("0123456789abcdef") {
		t.Fatal("container ID validation failed")
	}
	if _, err := hashBuildArtifact(env.workDir, []string{".env"}, ".env"); err == nil {
		t.Fatal("hashBuildArtifact must refuse denied path")
	}
	hash, err := hashBuildArtifact(env.workDir, []string{".env"}, "main.txt")
	if err != nil || !strings.HasPrefix(hash, "sha256:") {
		t.Fatalf("hashBuildArtifact main.txt: %q %v", hash, err)
	}
}

func TestRealContainerFiveLayerIsolation(t *testing.T) {
	ctx := t.Context()
	rt := DetectRuntime(ctx, "")
	if rt.Backend == BackendNone {
		t.Skipf("BLOCKED: no active container runtime on this machine (%s)", rt.Reason)
	}
	env := newSandboxEnv(t)
	runner, err := NewRunner(env.db, env.dataDir, rt.Backend)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CleanupOrphans(ctx, rt); err != nil {
		t.Fatalf("initial CleanupOrphans: %v", err)
	}

	// 1. 禁读 .env 哨兵不可读 & 实时日志回调 & Artifact 落库。
	var streamed bytes.Buffer
	res, err := runner.RunIsolated(ctx, ExecSpec{
		ProjectID:    env.project.ProjectID,
		RevisionID:   env.rev.RevisionID,
		Kind:         "terminal",
		WorkDir:      env.workDir,
		ReadOnlyWork: true,
		DeniedPaths:  []string{".env", "secrets"},
		Image:        "alpine:3.20",
		Command:      []string{"sh", "-c", "cat /workspace/.env; echo done"},
		OnLogChunk:   func(_ string, chunk []byte) { streamed.Write(chunk) },
	})
	if err != nil || res.Status != "passed" {
		t.Fatalf("mask test failed: %+v err=%v", res, err)
	}
	logBytes, _, err := env.db.ReadArtifact(ctx, res.OutputArtID)
	if err != nil {
		t.Fatalf("ReadArtifact: %v", err)
	}
	if strings.Contains(string(logBytes), "SECRET_CANARY_999") || strings.Contains(streamed.String(), "SECRET_CANARY_999") {
		t.Fatalf("denied .env canary leaked into container output: %q", string(logBytes))
	}

	// 2. 默认断网生效。
	netRes, err := runner.RunIsolated(ctx, ExecSpec{
		ProjectID:    env.project.ProjectID,
		RevisionID:   env.rev.RevisionID,
		Kind:         "terminal",
		WorkDir:      env.workDir,
		ReadOnlyWork: true,
		Image:        "alpine:3.20",
		Command:      []string{"sh", "-c", "wget -T 2 -qO- http://1.1.1.1/"},
		Timeout:      10 * time.Second,
	})
	if err != nil || netRes.Status != "failed" {
		t.Fatalf("expected network-isolated command to fail, got %+v err=%v", netRes, err)
	}

	// 3. 超时强杀且无残留容器。
	toRes, err := runner.RunIsolated(ctx, ExecSpec{
		ProjectID:    env.project.ProjectID,
		RevisionID:   env.rev.RevisionID,
		Kind:         "terminal",
		WorkDir:      env.workDir,
		ReadOnlyWork: true,
		Image:        "alpine:3.20",
		Command:      []string{"sleep", "60"},
		Timeout:      2 * time.Second,
	})
	if err != nil || toRes.Status != "timeout" {
		t.Fatalf("expected timeout status, got %+v err=%v", toRes, err)
	}
	out, err := runCLI(ctx, rt.Binary, "ps", "-a", "-q", "--filter", "label="+AppLabelKey+"="+AppLabelVal)
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("orphan container left behind: %q err=%v", string(out), err)
	}
}

func TestHeadTailBufferPreservesTail(t *testing.T) {
	small := newHeadTailBuffer(16, 16)
	small.Write([]byte("hello world"))
	if got := string(small.Bytes()); got != "hello world" {
		t.Fatalf("small buffer = %q", got)
	}

	exact := newHeadTailBuffer(4, 4)
	exact.Write([]byte("12345678"))
	if got := string(exact.Bytes()); got != "12345678" {
		t.Fatalf("exact buffer = %q", got)
	}

	big := newHeadTailBuffer(6, 8)
	big.Write([]byte("HEAD__"))
	big.Write([]byte(strings.Repeat("x", 100)))
	big.Write([]byte("TAIL_END"))
	got := string(big.Bytes())
	if !strings.HasPrefix(got, "HEAD__") || !strings.HasSuffix(got, "TAIL_END") || !strings.Contains(got, "[truncated 100 bytes]") {
		t.Fatalf("headTailBuffer lost head/tail/marker: %q", got)
	}
}

func TestContainerOutputTailAndStreamingChunks(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	rt := DetectRuntime(ctx, "")
	if rt.Backend == BackendNone {
		t.Skipf("BLOCKED: %s", rt.Reason)
	}
	env := newSandboxEnv(t)
	runner, err := NewRunner(env.db, env.dataDir, rt.Backend)
	if err != nil {
		t.Fatal(err)
	}
	var streamed strings.Builder
	res, err := runner.RunIsolated(ctx, ExecSpec{
		ProjectID:    env.project.ProjectID,
		RevisionID:   env.rev.RevisionID,
		Kind:         "terminal",
		WorkDir:      env.workDir,
		ReadOnlyWork: true,
		Image:        "alpine:3.20",
		Command:      []string{"sh", "-c", `printf 'HEAD_LINE\n'; printf 'TAIL_NO_NEWLINE'`},
		Timeout:      15 * time.Second,
		OnLogChunk: func(_ string, chunk []byte) {
			streamed.Write(chunk)
		},
	})
	if err != nil || res.Status != "passed" || res.OutputArtID == "" {
		t.Fatalf("unexpected result: %+v err=%v", res, err)
	}
	artBytes, _, err := env.db.ReadArtifact(ctx, res.OutputArtID)
	if err != nil {
		t.Fatal(err)
	}
	want := "HEAD_LINE\nTAIL_NO_NEWLINE"
	if string(artBytes) != want || streamed.String() != want {
		t.Fatalf("output tail mismatch: artifact=%q streamed=%q want=%q", string(artBytes), streamed.String(), want)
	}
}
