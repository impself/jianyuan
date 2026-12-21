package sandbox

import (
	"bufio"
	"bytes"
	"context"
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
)

const (
	maxMCPFrameBytes   = 4 << 20
	maxSkillReadBytes  = 256 << 10
	mcpRevokeTimeout   = 1 * time.Second
	mcpCallWaitDefault = 30 * time.Second
)

var (
	// ErrMCPRevoked：该命令型 MCP 授权已撤销，容器已终止且拒绝一切新调用。
	ErrMCPRevoked = errors.New("sandbox: mcp server authorization revoked")
	// ErrMCPNotFound：未找到对应已启动的 MCP 容器会话。
	ErrMCPNotFound = errors.New("sandbox: mcp server not found")
	// ErrSkillScriptDenied：SKILL.md 默认只读，未经显式人工授权禁止执行其中脚本。
	ErrSkillScriptDenied = errors.New("sandbox: implicit execution of SKILL.md scripts is forbidden")
)

// MCPConfig 描述在五重隔离容器内启动命令型 stdio MCP 服务的参数。
type MCPConfig struct {
	ID           string
	ProjectID    string
	TaskID       string
	RevisionID   string
	WorkDir      string
	DeniedPaths  []string
	Image        string
	Command      []string
	AllowNetwork bool
}

type mcpLine struct {
	line []byte
	err  error
}

type mcpSession struct {
	id            string
	execID        string
	containerName string
	runtime       RuntimeInfo
	cancel        context.CancelFunc
	stdin         io.WriteCloser
	lines         chan mcpLine
	callMu        sync.Mutex // stdio MCP 单通道按行请求-响应，严格串行避免帧交错。
	usedIDs       map[mcpRequestID]struct{}
	done          chan struct{}
	revoked       bool
}

// MCPBridge 统一管理容器化命令型 stdio MCP 的生命周期、调用透传与授权撤销。
type MCPBridge struct {
	db      *store.DB
	dataDir string
	detect  func(ctx context.Context) RuntimeInfo

	mu      sync.Mutex
	servers map[string]*mcpSession
	revoked map[string]bool
}

// NewMCPBridge 创建 MCPBridge。preferredRuntime 传 "" 自动探测 docker -> podman。
func NewMCPBridge(db *store.DB, dataDir, preferredRuntime string) (*MCPBridge, error) {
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
	return &MCPBridge{
		db:      db,
		dataDir: abs,
		detect:  func(ctx context.Context) RuntimeInfo { return DetectRuntime(ctx, preferredRuntime) },
		servers: make(map[string]*mcpSession),
		revoked: make(map[string]bool),
	}, nil
}

// StartMCPInContainer 在五重硬隔离容器内拉起命令型 stdio MCP。
// 无容器运行时立即拒绝并向 executions 写入 kind='mcp', status='blocked'。
func (b *MCPBridge) StartMCPInContainer(ctx context.Context, cfg MCPConfig) error {
	if strings.TrimSpace(cfg.ID) == "" {
		return errors.New("sandbox: mcp id is required")
	}
	spec := ExecSpec{
		ProjectID:    cfg.ProjectID,
		TaskID:       cfg.TaskID,
		RevisionID:   cfg.RevisionID,
		Kind:         "mcp",
		WorkDir:      cfg.WorkDir,
		ReadOnlyWork: true,
		DeniedPaths:  cfg.DeniedPaths,
		AllowNetwork: cfg.AllowNetwork,
		Image:        cfg.Image,
		Command:      cfg.Command,
	}
	if err := validateSpec(spec); err != nil {
		return err
	}
	b.mu.Lock()
	if b.revoked[cfg.ID] {
		b.mu.Unlock()
		return ErrMCPRevoked
	}
	if _, exists := b.servers[cfg.ID]; exists {
		b.mu.Unlock()
		return fmt.Errorf("sandbox: mcp server %q is already running", cfg.ID)
	}
	b.mu.Unlock()

	sess, err := b.launchMCPSession(ctx, cfg.ID, spec)
	if err != nil {
		return err
	}
	return b.publishMCPSession(sess)
}

func (b *MCPBridge) launchMCPSession(ctx context.Context, id string, spec ExecSpec) (*mcpSession, error) {
	execID := ulid.Make().String()
	cmdText := strings.Join(spec.Command, " ")
	startedAt := time.Now().UTC().UnixMilli()
	runner := &Runner{db: b.db, dataDir: b.dataDir, detect: b.detect}
	rt := b.detect(ctx)
	if rt.Backend == BackendNone || rt.Binary == "" {
		endedAt := time.Now().UTC().UnixMilli()
		isoRaw, _ := json.Marshal(isolationRecord{Network: "blocked"})
		_ = runner.insertExecution(ctx, execID, spec, "blocked", BackendNone, isoRaw, cmdText, nil, "", "", ReasonRuntimeUnavailable, startedAt, &endedAt)
		return nil, ErrContainerUnavailable
	}

	workDir, err := filepath.Abs(spec.WorkDir)
	if err != nil {
		return nil, err
	}
	maskDir, maskFile, err := runner.ensureEmptyMasks()
	if err != nil {
		return nil, err
	}
	masks, err := collectDeniedMasks(workDir, nil, spec.DeniedPaths)
	if err != nil {
		return nil, err
	}
	containerName := "yuanjian-mcp-" + strings.ToLower(execID)
	args, iso := buildContainerArgs(containerName, execID, workDir, maskDir, maskFile, masks, spec)
	isoRaw, err := json.Marshal(iso)
	if err != nil {
		return nil, err
	}
	if err := runner.insertExecution(ctx, execID, spec, "running", rt.Backend, isoRaw, cmdText, nil, "", "", "", startedAt, nil); err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(runCtx, rt.Binary, args...)
	cmd.Env = minimalContainerEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		_, _ = runner.finalizeFailedStart(ctx, execID, rt.Backend, startedAt, err)
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		_, _ = runner.finalizeFailedStart(ctx, execID, rt.Backend, startedAt, err)
		return nil, err
	}
	cmd.Stderr = &bytes.Buffer{}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cancel()
		_, _ = runner.finalizeFailedStart(ctx, execID, rt.Backend, startedAt, err)
		return nil, err
	}

	reader := bufio.NewReaderSize(stdout, 64<<10)
	sess := &mcpSession{
		id:            id,
		execID:        execID,
		containerName: containerName,
		runtime:       rt,
		cancel:        cancel,
		stdin:         stdin,
		lines:         make(chan mcpLine, 1),
		done:          make(chan struct{}),
		usedIDs:       make(map[mcpRequestID]struct{}),
	}
	// 单读者协程独占 stdout：避免每次 CallTool 超时后残留并发读 goroutine。
	go func() {
		defer close(sess.lines)
		for {
			line, err := readLimitedLine(reader, maxMCPFrameBytes)
			if len(line) > 0 || err != nil {
				select {
				case sess.lines <- mcpLine{line: line, err: err}:
				case <-runCtx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer close(sess.done)
		_ = cmd.Wait()
	}()
	return sess, nil
}

func (b *MCPBridge) publishMCPSession(sess *mcpSession) error {
	b.mu.Lock()
	if b.revoked[sess.id] {
		b.mu.Unlock()
		return errors.Join(ErrMCPRevoked, b.terminateSession(sess, "revoked_by_user"))
	}
	b.servers[sess.id] = sess
	b.mu.Unlock()
	return nil
}

type mcpRequestID struct {
	value  string
	number bool
}

type mcpFrame struct {
	Version string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func (f mcpFrame) requestID() (mcpRequestID, error) {
	if len(f.ID) > 0 {
		raw := string(f.ID)
		if raw[0] == '"' {
			var id string
			err := json.Unmarshal(f.ID, &id)
			return mcpRequestID{value: id}, err
		}
		if (raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') && !strings.ContainsAny(raw, ".eE") {
			if raw == "-0" {
				raw = "0"
			}
			return mcpRequestID{value: raw, number: true}, nil
		}
	}
	return mcpRequestID{}, errors.New("sandbox: mcp id must be a string or an integer")
}

// CallTool 转发 MCP 请求或通知；请求只接收同一 ID 的响应。
func (b *MCPBridge) CallTool(ctx context.Context, serverID string, jsonRPCRequest []byte) ([]byte, error) {
	b.mu.Lock()
	if b.revoked[serverID] {
		b.mu.Unlock()
		return nil, ErrMCPRevoked
	}
	sess := b.servers[serverID]
	b.mu.Unlock()
	if sess == nil {
		return nil, ErrMCPNotFound
	}
	if len(jsonRPCRequest) > maxMCPFrameBytes {
		return nil, fmt.Errorf("sandbox: mcp request exceeds %d bytes", maxMCPFrameBytes)
	}
	var frame mcpFrame
	if err := json.Unmarshal(jsonRPCRequest, &frame); err != nil {
		return nil, fmt.Errorf("sandbox: mcp request must be valid JSON: %w", err)
	}
	if frame.Version != "2.0" || frame.Method == "" || frame.Result != nil || frame.Error != nil {
		return nil, errors.New("sandbox: expected a JSON-RPC 2.0 request or notification")
	}
	notification := frame.ID == nil
	var id mcpRequestID
	if !notification {
		var err error
		id, err = frame.requestID()
		if err != nil {
			return nil, err
		}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, jsonRPCRequest); err != nil {
		return nil, err
	}
	compact.WriteByte('\n')

	sess.callMu.Lock()
	defer sess.callMu.Unlock()
	b.mu.Lock()
	if b.revoked[serverID] || sess.revoked {
		b.mu.Unlock()
		return nil, ErrMCPRevoked
	}
	b.mu.Unlock()

	callCtx := ctx
	if _, hasDeadline := callCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(callCtx, mcpCallWaitDefault)
		defer cancel()
	}
	if err := callCtx.Err(); err != nil {
		return nil, err
	}
	if !notification {
		if _, exists := sess.usedIDs[id]; exists {
			return nil, errors.New("sandbox: mcp request id was already used in this session")
		}
		sess.usedIDs[id] = struct{}{}
	}
	if _, err := sess.stdin.Write(compact.Bytes()); err != nil {
		if b.isRevoked(serverID) {
			return nil, ErrMCPRevoked
		}
		return nil, fmt.Errorf("sandbox: write mcp stdin: %w", err)
	}

	if notification {
		return nil, nil
	}
	for {
		select {
		case out, ok := <-sess.lines:
			if b.isRevoked(serverID) {
				return nil, ErrMCPRevoked
			}
			if !ok {
				return nil, io.EOF
			}
			if out.err != nil {
				return nil, fmt.Errorf("sandbox: read mcp stdout: %w", out.err)
			}
			var response mcpFrame
			if err := json.Unmarshal(out.line, &response); err != nil {
				return nil, fmt.Errorf("sandbox: decode mcp frame: %w", err)
			}
			if response.Version != "2.0" {
				return nil, errors.New("sandbox: invalid MCP response protocol version")
			}
			if response.Method != "" {
				continue
			}
			responseID, err := response.requestID()
			if err != nil {
				return nil, err
			}
			if responseID != id {
				continue
			}
			if (response.Result == nil) == (response.Error == nil) {
				return nil, errors.New("sandbox: mcp response must contain exactly one of result or error")
			}
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			return bytes.TrimSpace(out.line), nil
		case <-callCtx.Done():
			if b.isRevoked(serverID) {
				return nil, ErrMCPRevoked
			}
			return nil, callCtx.Err()
		}
	}
}

// RevokeMCP 立即撤销授权：拒绝后续调用并在最短时间内强杀对应容器。
func (b *MCPBridge) RevokeMCP(serverID string) error {
	b.mu.Lock()
	b.revoked[serverID] = true
	sess := b.servers[serverID]
	delete(b.servers, serverID)
	if sess != nil {
		sess.revoked = true
	}
	b.mu.Unlock()
	if sess == nil {
		return nil
	}
	return b.terminateSession(sess, "revoked_by_user")
}

// Close 关闭并回收全部仍在运行的 MCP 容器。
func (b *MCPBridge) Close() error {
	b.mu.Lock()
	ids := make([]string, 0, len(b.servers))
	for id := range b.servers {
		ids = append(ids, id)
	}
	b.mu.Unlock()
	var errs []error
	for _, id := range ids {
		errs = append(errs, b.RevokeMCP(id))
	}
	return errors.Join(errs...)
}

func (b *MCPBridge) isRevoked(serverID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.revoked[serverID]
}

func (b *MCPBridge) terminateSession(sess *mcpSession, reason string) error {
	_ = sess.stdin.Close()
	sess.cancel()
	rmErr := forceRemoveContainer(sess.runtime, sess.containerName)
	var waitErr error
	select {
	case <-sess.done:
	case <-time.After(mcpRevokeTimeout):
		waitErr = fmt.Errorf("sandbox: wait for MCP process %q to exit: %w", sess.id, context.DeadlineExceeded)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	endedAt := time.Now().UTC().UnixMilli()
	runner := &Runner{db: b.db, dataDir: b.dataDir, detect: b.detect}
	updErr := runner.updateExecution(ctx, sess.execID, "failed", nil, "", "", reason, endedAt)
	return errors.Join(rmErr, waitErr, updErr)
}

func readLimitedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if len(out)+len(chunk) > limit {
			return nil, fmt.Errorf("frame exceeds %d bytes", limit)
		}
		out = append(out, chunk...)
		if err != nil {
			return out, err
		}
		if !isPrefix {
			return out, nil
		}
	}
}

// SkillDocument 是只读解析后的 SKILL.md 描述；ReadOnly 恒为 true。
type SkillDocument struct {
	Name        string   `json:"name"`
	Path        string   `json:"path"`
	Content     string   `json:"content"`
	ReadOnly    bool     `json:"read_only"`
	HasScripts  bool     `json:"has_scripts"`
	ScriptFiles []string `json:"script_files"`
}

// ReadSkillReadOnly 以只读纯文本方式加载 SKILL.md（或含 SKILL.md 的目录），绝不执行其中任何脚本。
func ReadSkillReadOnly(targetPath string) (*SkillDocument, error) {
	if strings.TrimSpace(targetPath) == "" {
		return nil, errors.New("sandbox: skill path is required")
	}
	abs, err := filepath.Abs(targetPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return nil, err
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, errors.New("sandbox: symlink skill path is not allowed")
	}
	skillFile := abs
	var baseDir string
	if info.IsDir() {
		baseDir = abs
		skillFile = filepath.Join(abs, "SKILL.md")
	} else {
		baseDir = filepath.Dir(abs)
	}
	fInfo, err := os.Lstat(skillFile)
	if err != nil {
		return nil, fmt.Errorf("sandbox: locate SKILL.md: %w", err)
	}
	if !fInfo.Mode().IsRegular() {
		return nil, errors.New("sandbox: SKILL.md must be a regular file")
	}
	f, err := os.Open(skillFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSkillReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSkillReadBytes {
		return nil, fmt.Errorf("sandbox: SKILL.md exceeds %d bytes", maxSkillReadBytes)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, errors.New("sandbox: SKILL.md must be UTF-8 text")
	}

	var scripts []string
	if info.IsDir() {
		_ = filepath.WalkDir(baseDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() || d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			switch ext {
			case ".sh", ".ps1", ".bat", ".cmd", ".py", ".js":
				if rel, relErr := filepath.Rel(baseDir, p); relErr == nil {
					scripts = append(scripts, filepath.ToSlash(rel))
				}
			}
			return nil
		})
		slices.Sort(scripts)
	}
	return &SkillDocument{
		Name:        filepath.Base(baseDir),
		Path:        skillFile,
		Content:     string(raw),
		ReadOnly:    true,
		HasScripts:  len(scripts) > 0,
		ScriptFiles: scripts,
	}, nil
}

// AuthorizeSkillScriptExecution 强校验显式人工授权；未经授权恒返回 ErrSkillScriptDenied。
func AuthorizeSkillScriptExecution(explicitUserApproval bool) error {
	if !explicitUserApproval {
		return ErrSkillScriptDenied
	}
	return nil
}
