package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const (
	defaultExecTimeout = 60 * time.Second
	maxCapturedBytes   = 8 << 20
	headCapturedBytes  = 4 << 20
	tailCapturedBytes  = maxCapturedBytes - headCapturedBytes
	maxDeniedMounts    = 64

	containerWorkRoot = "/workspace"
	defaultCPUs       = "2"
	defaultMemory     = "2g"
	defaultPIDsLimit  = "256"
)

var validExecKinds = map[string]bool{
	"build": true, "test": true, "lint": true, "semgrep": true,
	"poc_repro": true, "patch_proof": true, "mcp": true, "skill_script": true, "terminal": true,
}

// ExecSpec 描述一次受控隔离容器执行请求。
type ExecSpec struct {
	ProjectID     string
	TaskID        string
	OccurrenceID  string
	RevisionID    string
	Kind          string
	WorkDir       string
	ReadOnlyWork  bool
	AllowedPaths  []string
	DeniedPaths   []string
	AllowNetwork  bool
	Image         string
	Command       []string
	Timeout       time.Duration
	BuildArtifact string
	OnLogChunk    func(stream string, chunk []byte)
	Observer      ExecutionObserver
}

type ExecutionObserver interface {
	Start(executionID string)
	Publish(executionID, stream string, chunk []byte)
	Finish(executionID, status string)
}

type outputWriter func([]byte)

func (write outputWriter) Write(p []byte) (int, error) {
	write(p)
	return len(p), nil
}

// ExecResult 返回本次容器执行的状态、退出码、日志原件与可选构建产物摘要。
type ExecResult struct {
	ExecutionID  string `json:"execution_id"`
	Status       string `json:"status"`
	Runtime      string `json:"runtime_backend"`
	ExitCode     *int   `json:"exit_code"`
	OutputArtID  string `json:"output_art_id"`
	BuildArtHash string `json:"build_art_hash"`
	Reason       string `json:"reason"`
	DurationMs   int64  `json:"duration_ms"`
}

type deniedMask struct {
	Rel   string `json:"rel"`
	IsDir bool   `json:"is_dir"`
}

type isolationRecord struct {
	Network     string       `json:"network"`
	ReadOnly    bool         `json:"read_only_work"`
	CPUs        string       `json:"cpus"`
	Memory      string       `json:"memory"`
	PIDsLimit   string       `json:"pids_limit"`
	SecurityOpt string       `json:"security_opt"`
	CapDrop     string       `json:"cap_drop"`
	DeniedMasks []deniedMask `json:"denied_masks"`
}

// Runner 负责执行五重硬隔离容器命令，并将日志与审计记录持久化到 SQLite。
type Runner struct {
	db      *store.DB
	dataDir string
	detect  func(ctx context.Context) RuntimeInfo
}

// NewRunner 创建 Runner。preferredRuntime 传 "" 自动按 docker -> podman 探测。
func NewRunner(db *store.DB, dataDir, preferredRuntime string) (*Runner, error) {
	if db == nil {
		return nil, errors.New("sandbox: db is required")
	}
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("sandbox: dataDir is required")
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("sandbox: resolve dataDir %q: %w", dataDir, err)
	}
	return &Runner{
		db:      db,
		dataDir: abs,
		detect:  func(ctx context.Context) RuntimeInfo { return DetectRuntime(ctx, preferredRuntime) },
	}, nil
}

// RunIsolated 校验请求并在隔离容器中运行命令。
// 若无可用容器运行时，记录 executions(status='blocked', reason='container_runtime_unavailable') 并返回 ErrContainerUnavailable，
// 绝不在宿主机直接执行。
func (r *Runner) RunIsolated(ctx context.Context, spec ExecSpec) (*ExecResult, error) {
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	workDir, err := filepath.Abs(spec.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("sandbox: resolve workdir: %w", err)
	}
	info, err := os.Stat(workDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("sandbox: workdir %q is not an accessible directory", workDir)
	}

	execID := ulid.Make().String()
	cmdText := strings.Join(spec.Command, " ")
	startedAt := time.Now().UTC().UnixMilli()
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = defaultExecTimeout
	}

	rt := r.detect(ctx)
	if rt.Backend == BackendNone || rt.Binary == "" {
		endedAt := time.Now().UTC().UnixMilli()
		isoRaw, _ := json.Marshal(isolationRecord{Network: "blocked"})
		if err := r.insertExecution(ctx, execID, spec, "blocked", BackendNone, isoRaw, cmdText, nil, "", "", ReasonRuntimeUnavailable, startedAt, &endedAt); err != nil {
			return nil, fmt.Errorf("sandbox: record blocked execution: %w", err)
		}
		return &ExecResult{
			ExecutionID: execID,
			Status:      "blocked",
			Runtime:     BackendNone,
			Reason:      ReasonRuntimeUnavailable,
			DurationMs:  endedAt - startedAt,
		}, ErrContainerUnavailable
	}

	maskDir, maskFile, err := r.ensureEmptyMasks()
	if err != nil {
		return nil, err
	}
	masks, err := collectDeniedMasks(workDir, spec.AllowedPaths, spec.DeniedPaths)
	if err != nil {
		return nil, err
	}
	containerName := "yuanjian-" + strings.ToLower(execID)
	args, iso := buildContainerArgs(containerName, execID, workDir, maskDir, maskFile, masks, spec)
	isoRaw, err := json.Marshal(iso)
	if err != nil {
		return nil, fmt.Errorf("sandbox: encode isolation record: %w", err)
	}

	// 事务外拉起容器：先记录 running，避免长耗时命令阻塞 SQLite 写通道。
	finalStatus := "failed"
	if spec.Observer != nil {
		spec.Observer.Start(execID)
		defer func() { spec.Observer.Finish(execID, finalStatus) }()
	}
	if err := r.insertExecution(ctx, execID, spec, "running", rt.Backend, isoRaw, cmdText, nil, "", "", "", startedAt, nil); err != nil {
		return nil, fmt.Errorf("sandbox: insert running execution: %w", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, rt.Binary, args...)
	cmd.Env = minimalContainerEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	var logMu sync.Mutex
	captured := newHeadTailBuffer(headCapturedBytes, tailCapturedBytes)
	recordChunk := func(stream string, chunk []byte) {
		if len(chunk) == 0 {
			return
		}
		logMu.Lock()
		defer logMu.Unlock()
		captured.Write(chunk)
		if spec.Observer != nil {
			spec.Observer.Publish(execID, stream, chunk)
		}
		if spec.OnLogChunk != nil {
			spec.OnLogChunk(stream, slices.Clone(chunk))
		}
	}

	cmd.Stdout = outputWriter(func(p []byte) { recordChunk("stdout", p) })
	cmd.Stderr = outputWriter(func(p []byte) { recordChunk("stderr", p) })
	// 让 os/exec 等待两路输出复制完成后再结束命令。
	waitErr := cmd.Run()
	if cmd.Process == nil && waitErr != nil {
		return r.finalizeFailedStart(ctx, execID, rt.Backend, startedAt, waitErr)
	}

	finalLog := captured.Bytes()
	endedAt := time.Now().UTC().UnixMilli()
	status, reason := "passed", ""
	var exitCode *int
	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		status, reason = "timeout", "execution_timeout"
		_ = forceRemoveContainer(rt, containerName)
	case errors.Is(ctx.Err(), context.Canceled):
		status, reason = "unknown", "context_cancelled"
		_ = forceRemoveContainer(rt, containerName)
	case waitErr != nil:
		status = "failed"
		if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
			code := exitErr.ExitCode()
			exitCode = &code
			reason = fmt.Sprintf("exit_code_%d", code)
		} else {
			status, reason = "unknown", waitErr.Error()
			_ = forceRemoveContainer(rt, containerName)
		}
	default:
		zero := 0
		exitCode = &zero
	}

	finalizeCtx, stopFinalize := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer stopFinalize()

	var outputArtID string
	if meta, artErr := r.db.PutArtifact(finalizeCtx, spec.ProjectID, "log", finalLog, false); artErr == nil {
		outputArtID = meta.ArtifactID
	} else {
		reason = strings.TrimSpace(reason + " log_artifact_failed")
	}

	var buildHash string
	if status == "passed" && spec.BuildArtifact != "" {
		hash, hashErr := hashBuildArtifact(workDir, spec.DeniedPaths, spec.BuildArtifact)
		if hashErr != nil {
			status, reason = "failed", fmt.Sprintf("build_artifact_error: %v", hashErr)
		} else {
			buildHash = hash
		}
	}

	if err := r.updateExecution(finalizeCtx, execID, status, exitCode, outputArtID, buildHash, reason, endedAt); err != nil {
		return nil, fmt.Errorf("sandbox: update execution %s: %w", execID, err)
	}
	finalStatus = status
	return &ExecResult{
		ExecutionID:  execID,
		Status:       status,
		Runtime:      rt.Backend,
		ExitCode:     exitCode,
		OutputArtID:  outputArtID,
		BuildArtHash: buildHash,
		Reason:       reason,
		DurationMs:   endedAt - startedAt,
	}, nil
}

func (r *Runner) finalizeFailedStart(ctx context.Context, execID, backend string, startedAt int64, startErr error) (*ExecResult, error) {
	endedAt := time.Now().UTC().UnixMilli()
	_ = r.updateExecution(ctx, execID, "failed", nil, "", "", startErr.Error(), endedAt)
	return &ExecResult{
		ExecutionID: execID,
		Status:      "failed",
		Runtime:     backend,
		Reason:      startErr.Error(),
		DurationMs:  endedAt - startedAt,
	}, fmt.Errorf("sandbox: start container: %w", startErr)
}

func buildContainerArgs(containerName, execID, workDir, maskDir, maskFile string, masks []deniedMask, spec ExecSpec) ([]string, isolationRecord) {
	network := "none"
	if spec.AllowNetwork {
		network = "bridge"
	}
	workMode := "rw"
	if spec.ReadOnlyWork {
		workMode = "ro"
	}
	args := []string{
		"run", "--rm", "-i",
		"--name", containerName,
		"--label", AppLabelKey + "=" + AppLabelVal,
		"--label", RunLabelKey + "=" + execID,
		"--network=" + network,
		"--cpus=" + defaultCPUs,
		"--memory=" + defaultMemory,
		"--pids-limit=" + defaultPIDsLimit,
		"--security-opt=no-new-privileges",
		"--cap-drop=ALL",
		"-v", workDir + ":" + containerWorkRoot + ":" + workMode,
	}
	for _, m := range masks {
		hostMask := maskFile
		if m.IsDir {
			hostMask = maskDir
		}
		args = append(args, "-v", hostMask+":"+containerWorkRoot+"/"+m.Rel+":ro")
	}
	if spec.Kind == "semgrep" {
		args = append(args, "--pull=never")
	}
	args = append(args, "-w", containerWorkRoot, spec.Image)
	args = append(args, spec.Command...)
	return args, isolationRecord{
		Network:     network,
		ReadOnly:    spec.ReadOnlyWork,
		CPUs:        defaultCPUs,
		Memory:      defaultMemory,
		PIDsLimit:   defaultPIDsLimit,
		SecurityOpt: "no-new-privileges",
		CapDrop:     "ALL",
		DeniedMasks: masks,
	}
}

func (r *Runner) ensureEmptyMasks() (maskDir, maskFile string, err error) {
	base := filepath.Join(r.dataDir, "tmp")
	maskDir = filepath.Join(base, "sandbox-mask-dir")
	maskFile = filepath.Join(base, "sandbox-mask-file")
	if err := os.MkdirAll(maskDir, 0o755); err != nil {
		return "", "", fmt.Errorf("sandbox: create empty mask dir: %w", err)
	}
	if info, statErr := os.Stat(maskFile); statErr == nil {
		if !info.Mode().IsRegular() || info.Size() != 0 {
			return "", "", fmt.Errorf("sandbox: existing mask file %q is not an empty regular file", maskFile)
		}
		return maskDir, maskFile, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", "", fmt.Errorf("sandbox: stat empty mask file: %w", statErr)
	}
	f, err := os.OpenFile(maskFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if info, statErr := os.Stat(maskFile); statErr == nil && info.Mode().IsRegular() && info.Size() == 0 {
				return maskDir, maskFile, nil
			}
		}
		return "", "", fmt.Errorf("sandbox: create empty mask file: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", "", fmt.Errorf("sandbox: close empty mask file: %w", err)
	}
	return maskDir, maskFile, nil
}

// collectDeniedMasks 复用 workspace.Scope 枚举工作区内全部现存禁读文件/目录（包含嵌套 .env 与 .git），
// 分别以空只读文件或空只读目录覆盖挂载，杜绝容器内读取敏感内容。
func collectDeniedMasks(workDir string, allowed, denied []string) ([]deniedMask, error) {
	scope, err := workspace.NewScope(workDir, allowed, denied)
	if err != nil {
		return nil, fmt.Errorf("sandbox: validate denied_paths: %w", err)
	}
	root, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		return nil, fmt.Errorf("sandbox: open workdir: %w", err)
	}
	defer root.Close()

	var masks []deniedMask
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if rel == "." {
			return nil
		}
		if scope.Allows(rel, d.IsDir()) != nil {
			if len(masks) >= maxDeniedMounts {
				return fmt.Errorf("sandbox: denied mask count exceeds limit %d", maxDeniedMounts)
			}
			masks = append(masks, deniedMask{Rel: rel, IsDir: d.IsDir()})
			if d.IsDir() {
				return fs.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(masks, func(a, b deniedMask) int { return strings.Compare(a.Rel, b.Rel) })
	return masks, nil
}

func validateSpec(spec ExecSpec) error {
	if !validExecKinds[spec.Kind] {
		return fmt.Errorf("sandbox: invalid execution kind %q", spec.Kind)
	}
	if strings.TrimSpace(spec.RevisionID) == "" {
		return errors.New("sandbox: revision_id is required")
	}
	if strings.TrimSpace(spec.WorkDir) == "" || !filepath.IsAbs(spec.WorkDir) {
		return fmt.Errorf("sandbox: workdir must be an absolute path, got %q", spec.WorkDir)
	}
	if strings.TrimSpace(spec.Image) == "" {
		return errors.New("sandbox: image is required")
	}
	if len(spec.Command) == 0 || strings.TrimSpace(spec.Command[0]) == "" {
		return errors.New("sandbox: command must not be empty")
	}
	return nil
}

func hashBuildArtifact(workDir string, denied []string, rel string) (string, error) {
	scope, err := workspace.NewScope(workDir, nil, denied)
	if err != nil {
		return "", err
	}
	safePath, err := workspace.ResolveSafePath(scope, rel)
	if err != nil {
		return "", err
	}
	relFromRoot, err := filepath.Rel(scope.RootPath(), safePath)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		return "", err
	}
	defer root.Close()
	f, err := root.Open(relFromRoot)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", workspace.ErrNotRegularFile
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// headTailBuffer 在不超过 headLimit+tailLimit 的前提下完整保存输出；
// 超限时同时保留头部与尾部，确保报错栈与测试汇总不会因截断丢失。
type headTailBuffer struct {
	headLimit int
	tailLimit int
	head      bytes.Buffer
	tail      []byte
	tailPos   int
	tailFull  bool
	dropped   int64
}

func newHeadTailBuffer(headLimit, tailLimit int) *headTailBuffer {
	return &headTailBuffer{headLimit: headLimit, tailLimit: tailLimit}
}

func (b *headTailBuffer) Write(p []byte) {
	if rem := b.headLimit - b.head.Len(); rem > 0 {
		n := min(len(p), rem)
		b.head.Write(p[:n])
		p = p[n:]
	}
	if len(p) == 0 {
		return
	}
	if b.tailLimit <= 0 {
		b.dropped += int64(len(p))
		return
	}
	if len(b.tail) == 0 {
		b.tail = make([]byte, b.tailLimit)
	}
	if len(p) >= b.tailLimit {
		if b.tailFull {
			b.dropped += int64(b.tailLimit)
		} else {
			b.dropped += int64(b.tailPos)
		}
		b.dropped += int64(len(p) - b.tailLimit)
		copy(b.tail, p[len(p)-b.tailLimit:])
		b.tailPos = 0
		b.tailFull = true
		return
	}
	for _, ch := range p {
		if b.tailFull {
			b.dropped++
		}
		b.tail[b.tailPos] = ch
		b.tailPos++
		if b.tailPos == b.tailLimit {
			b.tailPos = 0
			b.tailFull = true
		}
	}
}

func (b *headTailBuffer) Bytes() []byte {
	if b.tailPos == 0 && !b.tailFull && b.dropped == 0 {
		return b.head.Bytes()
	}
	var tail []byte
	if b.tailFull {
		tail = make([]byte, 0, b.tailLimit)
		tail = append(tail, b.tail[b.tailPos:]...)
		tail = append(tail, b.tail[:b.tailPos]...)
	} else {
		tail = b.tail[:b.tailPos]
	}
	if b.dropped == 0 {
		out := make([]byte, 0, b.head.Len()+len(tail))
		out = append(out, b.head.Bytes()...)
		out = append(out, tail...)
		return out
	}
	marker := fmt.Sprintf("\n...[truncated %d bytes]...\n", b.dropped)
	out := make([]byte, 0, b.head.Len()+len(marker)+len(tail))
	out = append(out, b.head.Bytes()...)
	out = append(out, marker...)
	out = append(out, tail...)
	return out
}

func (r *Runner) insertExecution(ctx context.Context, execID string, spec ExecSpec, status, backend string, isoRaw []byte,
	cmdText string, exitCode *int, outputArtID, buildHash, reason string, startedAt int64, endedAt *int64) error {
	return r.db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO executions
			(execution_id, task_id, occurrence_id, revision_id, kind, status, runtime_backend, image_ref,
			 isolation_json, command_text, build_art_hash, exit_code, output_art_id, reason, started_at, ended_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			execID, nullIfEmpty(spec.TaskID), nullIfEmpty(spec.OccurrenceID), spec.RevisionID, spec.Kind,
			status, backend, spec.Image, string(isoRaw), cmdText, nullIfEmpty(buildHash),
			exitCode, nullIfEmpty(outputArtID), nullIfEmpty(reason), startedAt, endedAt)
		return err
	})
}

func (r *Runner) updateExecution(ctx context.Context, execID, status string, exitCode *int, outputArtID, buildHash, reason string, endedAt int64) error {
	return r.db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE executions
			SET status = ?, exit_code = ?, output_art_id = ?, build_art_hash = ?, reason = ?, ended_at = ?
			WHERE execution_id = ?`,
			status, exitCode, nullIfEmpty(outputArtID), nullIfEmpty(buildHash), nullIfEmpty(reason), endedAt, execID)
		return err
	})
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
