package piworker

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json" // 仅为 ToolHandler 的 json.RawMessage；帧的编码走 encoding/json/v2
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"yuanjian/internal/store"
)

const (
	toolResultInlineMax = 256 << 10 // 工具结果超过它就转存 Artifact，只给模型发预览
	toolResultPreview   = 8 << 10   // 转存时随 tool_result 发给模型的预览上限
	artifactKindLog     = "log"     // 规格 04 中 artifacts.kind 的取值

	defaultStartupTimeout = 20 * time.Second
	closeGrace            = 3 * time.Second  // shutdown 后等 runner 自行退出的时间
	cancelGrace           = 2 * time.Second  // cancel 后等当前轮停下的时间
	writeStuckAfter       = 10 * time.Second // 一次管道写入最长允许阻塞的时间，超过说明 runner 不再读 stdin
	stderrTailBytes       = 8 << 10
	createNoWindow        = 0x08000000 // CREATE_NO_WINDOW：桌面应用不该弹出控制台
)

var (
	// ErrRunnerExited：runner 已经退出，无法再接收帧。
	ErrRunnerExited = errors.New("piworker: runner exited")
	// ErrClosed：Close 已经调用过，这个 Worker 不再接受 prompt。
	ErrClosed = errors.New("piworker: worker is closed")
)

// SpawnConfig 描述一次 pi-runner 进程的启动参数；协议相关字段与 S1-04 的 init 帧一一对应。
type SpawnConfig struct {
	NodePath   string // node.exe 的绝对路径；子进程的 PATH 只保留它所在的目录
	RunnerPath string // pi-runner/dist/index.js
	SessionDir string // 会话独立目录：进程工作目录，也是 pi-runner 唯一允许写入的地方

	ProjectID     string // 可空：过大工具结果转存的 Artifact 归属
	SessionID     string
	PISessionFile string // 空表示 <SessionDir>/pi-session.jsonl
	Role          string
	Model         string
	// API 是线上协议：anthropic-messages（空串同义）或 openai-completions。
	API string
	// ProxyURL 是 ModelProxy 返回的基础 URL，上游自带的 base path 必须已经拼在 run token 之后。
	ProxyURL string
	RunToken string

	SystemPrompt string
	AllowedTools []string

	StartupTimeout time.Duration // 等 ready 帧的时间，0 表示 20s
}

// ToolHandler 在 Go 侧校验并执行一次工具调用。ctx 会在当前轮被取消或 runner 退出时取消；
// 返回 error 时模型看到的是一次失败的工具调用，而不是进程级故障。
type ToolHandler func(ctx context.Context, toolName string, args json.RawMessage) (content string, err error)

// EventSink 接收 runner 的状态变化。它可能被多个协程同时调用，实现方必须并发安全且不得阻塞。
type EventSink func(ev RunnerEvent)

// normalize 校验并补全配置；所有错误都发生在启动进程之前。
func (c *SpawnConfig) normalize() error {
	switch {
	case !filepath.IsAbs(c.NodePath):
		return fmt.Errorf("piworker: NodePath must be an absolute path, got %q", c.NodePath)
	case strings.TrimSpace(c.RunnerPath) == "":
		return errors.New("piworker: RunnerPath is required")
	case strings.TrimSpace(c.SessionDir) == "":
		return errors.New("piworker: SessionDir is required")
	case strings.TrimSpace(c.Model) == "":
		return errors.New("piworker: Model is required")
	}
	c.RunnerPath = filepath.Clean(c.RunnerPath)
	for _, f := range [...]struct{ what, path string }{{"node executable", c.NodePath}, {"runner script", c.RunnerPath}} {
		if _, err := os.Stat(f.path); err != nil {
			return fmt.Errorf("piworker: %s: %w", f.what, err)
		}
	}
	c.SessionDir = filepath.Clean(c.SessionDir)
	c.PISessionFile = cmp.Or(strings.TrimSpace(c.PISessionFile), filepath.Join(c.SessionDir, "pi-session.jsonl"))
	c.API = cmp.Or(strings.TrimSpace(c.API), APIAnthropic)
	if c.API != APIAnthropic && c.API != APIOpenAI {
		return fmt.Errorf("piworker: unsupported API %q (want %s or %s)", c.API, APIAnthropic, APIOpenAI)
	}
	if c.ProxyURL != "" {
		// ProxyURL 里嵌着 run token，错误信息不回显它，只说明哪里不对。
		u, err := url.Parse(c.ProxyURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("piworker: ProxyURL must be an absolute http(s) URL")
		}
	}
	// nil 会被编码成 JSON null，而 pi-runner 要求 allowed_tools 必须是数组。
	if c.AllowedTools == nil {
		c.AllowedTools = []string{}
	}
	c.StartupTimeout = cmp.Or(c.StartupTimeout, defaultStartupTimeout)
	return nil
}

// childEnv 是子进程拿到的全部环境变量。PATH 只留 node.exe 所在目录，SYSTEMROOT 是 Windows 上
// Winsock 必需的，其余三个是 pi-runner 的会话参数。宿主机的任何其他变量——尤其是供应商 API Key——
// 都不会出现在这里。
func childEnv(cfg *SpawnConfig) []string {
	return []string{
		"PATH=" + filepath.Dir(cfg.NodePath),
		"SYSTEMROOT=" + os.Getenv("SYSTEMROOT"),
		"YUANJIAN_PROXY_URL=" + cfg.ProxyURL,
		"YUANJIAN_RUN_TOKEN=" + cfg.RunToken,
		"YUANJIAN_SESSION_DIR=" + cfg.SessionDir,
	}
}

// Worker 是一个受管的 pi-runner 进程。同一时刻只跑一轮 prompt；Close 可重复调用。
type Worker struct {
	cfg     SpawnConfig
	cmd     *exec.Cmd
	stdin   io.WriteCloser // 写入由 writeMu 串行化，一帧一次 Write
	job     *jobObject
	db      *store.DB
	tools   ToolHandler
	onEvent EventSink

	writeMu      sync.Mutex     // Prompt、tool_result、cancel、shutdown 可能并发写，一帧一次 Write
	writeTimeout time.Duration  // 一次管道写入最长允许阻塞的时间，超过说明 runner 不再读 stdin
	gate         chan struct{}  // 容量 1：同一时刻只跑一轮 prompt
	exited       chan struct{}  // 进程退出且 stdio 排空后关闭
	stderr       *tailBuffer    // 诊断信息：只留末尾若干字节
	wg           sync.WaitGroup // readLoop 与每次工具调用

	mu      sync.Mutex // 保护下面四个字段
	turn    *turnState
	seq     int
	closed  bool
	exitErr error // 进程退出后的异常，优雅退出为 nil

	closeOnce sync.Once
	closeErr  error
}

// turnState 是一轮进行中的 prompt。
type turnState struct {
	reqID  string
	ctx    context.Context // 工具执行继承它的取消：轮次被取消或 ctx 结束时立即中止
	cancel context.CancelFunc
	done   chan struct{} // result 与 err 写定后关闭
	result *TurnResult
	err    error
}

// Spawn 启动一个 pi-runner 进程并等到它发出 ready 帧。ctx 只约束启动阶段；进程之后一直存活到 Close。
// 返回错误时不会留下任何进程或句柄。
func Spawn(ctx context.Context, cfg SpawnConfig, db *store.DB, tools ToolHandler, onEvent EventSink) (*Worker, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	if db == nil || tools == nil {
		return nil, errors.New("piworker: db and tools are required")
	}
	if err := os.MkdirAll(cfg.SessionDir, 0o755); err != nil {
		return nil, fmt.Errorf("piworker: create session dir: %w", err)
	}
	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(cfg.NodePath, cfg.RunnerPath)
	cmd.Dir = cfg.SessionDir
	cmd.Env = childEnv(&cfg)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	w := &Worker{
		cfg: cfg, cmd: cmd, job: job, db: db, tools: tools, onEvent: onEvent,
		gate: make(chan struct{}, 1), exited: make(chan struct{}), stderr: newTailBuffer(stderrTailBytes),
		writeTimeout: writeStuckAfter,
	}
	cmd.Stderr = w.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = job.close()
		return nil, fmt.Errorf("piworker: stdin pipe: %w", err)
	}
	w.stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = job.close()
		return nil, fmt.Errorf("piworker: stdout pipe: %w", err)
	}
	if err := job.start(cmd); err != nil {
		return nil, errors.Join(err, job.close())
	}
	ready := make(chan error, 1)
	w.wg.Go(func() { w.readLoop(stdout, ready) })

	// fail 是进程启动之后的统一失败出口：强制回收进程与作业，回收本身的错误一并返回。
	fail := func(err error) (*Worker, error) { return nil, errors.Join(err, w.teardown()) }

	select {
	case err := <-ready:
		if err != nil {
			return fail(fmt.Errorf("piworker: runner failed to start: %w\nstderr: %s", err, w.stderr))
		}
	case <-ctx.Done():
		return fail(fmt.Errorf("piworker: spawn: %w\nstderr: %s", context.Cause(ctx), w.stderr))
	case <-w.exited:
		return fail(fmt.Errorf("piworker: runner exited before ready: %v\nstderr: %s", w.ExitError(), w.stderr))
	case <-time.After(cfg.StartupTimeout):
		_, err := fail(fmt.Errorf("piworker: no ready frame within %s", cfg.StartupTimeout))
		// 进程用掉的 CPU 时间能区分“根本没跑起来”（例如被安全软件拦在创建阶段）和“跑起来了但很慢”。
		return nil, fmt.Errorf("%w (runner CPU time %s)\nstderr: %s", err, cpuTime(w.cmd.ProcessState), w.stderr)
	}
	// init 没有确认帧：失败会以 EventError 异步上报，随后第一轮 prompt 拿到 NOT_INITIALIZED。
	err = w.send(initFrame{
		V: protocolVersion, Type: "init", ReqID: "init",
		SessionID: cfg.SessionID, PISessionFile: cfg.PISessionFile, Role: cfg.Role,
		Model: cfg.Model, API: cfg.API, ProxyURL: cfg.ProxyURL,
		AllowedTools: cfg.AllowedTools, SystemPrompt: cfg.SystemPrompt,
	})
	if err != nil {
		return fail(err)
	}
	return w, nil
}

// Prompt 发送一轮输入并阻塞到该轮结束。同一 Worker 同一时刻只跑一轮：并发的 Prompt 会排队，
// 排队期间 ctx 被取消则直接返回；轮次进行中 ctx 被取消时，会向 runner 发 cancel 并等它停下。
func (w *Worker) Prompt(ctx context.Context, text string, maxTurns int) (*TurnResult, error) {
	if maxTurns < 1 {
		return nil, fmt.Errorf("piworker: max_turns must be >= 1, got %d", maxTurns)
	}
	select {
	case w.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("piworker: prompt: %w", context.Cause(ctx))
	}
	defer func() { <-w.gate }()

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil, ErrClosed
	}
	w.seq++
	t := &turnState{reqID: fmt.Sprintf("p%d", w.seq), done: make(chan struct{})}
	t.ctx, t.cancel = context.WithCancel(ctx)
	w.turn = t
	w.mu.Unlock()
	defer t.cancel()

	if err := w.send(promptFrame{V: protocolVersion, Type: "prompt", ReqID: t.reqID, Text: text, MaxTurns: maxTurns}); err != nil {
		w.dropTurn(t)
		return nil, err
	}
	select {
	case <-t.done:
		return t.result, t.err
	case <-ctx.Done():
		// 调用方不再等这一轮：让 runner 停下，再给它一点时间把取消落账，绝不留下一轮还在跑。
		_ = w.Cancel()
		select {
		case <-t.done:
		case <-time.After(cancelGrace):
		}
		w.dropTurn(t)
		return nil, fmt.Errorf("piworker: prompt: %w", context.Cause(ctx))
	}
}

// Cancel 请求 runner 中止当前轮，并取消正在执行的工具。没有进行中的轮次时什么也不做。
func (w *Worker) Cancel() error {
	t := w.activeTurn()
	if t == nil {
		return nil
	}
	t.cancel()
	return w.send(controlFrame{V: protocolVersion, Type: "cancel", ReqID: t.reqID})
}

// Close 优雅关闭：发 shutdown 等 runner 自行退出，超时则终止整个作业。可重复调用。
func (w *Worker) Close() error {
	w.closeOnce.Do(func() { w.closeErr = w.shutdown() })
	return w.closeErr
}

// PID 返回 runner 进程的 PID。
func (w *Worker) PID() int { return w.cmd.Process.Pid }

// Config 返回生效的启动配置（缺省值已补全）。
func (w *Worker) Config() SpawnConfig { return w.cfg }

// ExitError 报告 runner 的退出异常：优雅退出为 nil，非零退出码、协议违规或强杀时非 nil。
// 只有在收到 Exit 事件或 Close 返回之后调用才有意义。
func (w *Worker) ExitError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.exitErr
}

func (w *Worker) shutdown() error {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	if t := w.activeTurn(); t != nil {
		t.cancel()
	}
	// 管道写入也计入关闭时限，runner 停止读取时由计时器终止进程。
	stop := w.job.terminateAfter(closeGrace)
	_ = w.send(controlFrame{V: protocolVersion, Type: "shutdown", ReqID: "shutdown"})
	<-w.exited
	forced, err := stop()
	w.wg.Wait()
	if forced {
		err = errors.Join(err, fmt.Errorf("piworker: runner did not exit within %s after shutdown began", closeGrace))
	}
	return errors.Join(err, w.job.close())
}

// teardown 强制回收：终止作业内的全部进程、等 stdio 排空、释放作业句柄。用于启动失败。
func (w *Worker) teardown() error {
	err := w.job.terminate()
	<-w.exited
	w.wg.Wait()
	return errors.Join(err, w.job.close())
}

// cpuTime 汇报已退出的 runner 一共用掉的 CPU 时间；拿不到进程状态时如实说明。
func cpuTime(state *os.ProcessState) string {
	if state == nil {
		return "unknown"
	}
	return (state.UserTime() + state.SystemTime()).Round(time.Millisecond).String()
}

// send 串行写入一帧。进程退出后再写只会得到 ErrRunnerExited，不会 panic。
func (w *Worker) send(v any) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	select {
	case <-w.exited:
		return ErrRunnerExited
	default:
	}
	line, err := jsonv2.Marshal(v)
	if err != nil {
		return fmt.Errorf("piworker: encode frame: %w", err)
	}
	if len(line) > maxFrameBytes {
		// 不写出去：runner 会整行丢弃并回一个不带轮次号的错误帧，被丢的那一轮就再也对不上了。
		return fmt.Errorf("piworker: frame of %d bytes exceeds the %d-byte limit", len(line), maxFrameBytes)
	}
	// runner 停止读 stdin 时管道写会一直阻塞，并连带卡住等写锁的 cancel 与 shutdown：到点终止进程让写入返回。
	stop := w.job.terminateAfter(w.writeTimeout)
	// 一次 Write 写完一整帧：并发的 tool_result 不会把别的帧从中间切开。
	_, err = w.stdin.Write(append(line, '\n'))
	if forced, killErr := stop(); forced {
		return errors.Join(err, killErr, fmt.Errorf("piworker: runner stopped reading stdin for %s and was terminated", w.writeTimeout))
	}
	if err != nil {
		return fmt.Errorf("piworker: write frame: %w", err)
	}
	return nil
}

// 子进程加入作业后，由 readLoop 读取 stdout，并在退出时调用 cmd.Wait 与发布 Exit 事件。
func (w *Worker) readLoop(stdout io.Reader, ready chan<- error) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), maxFrameBytes+1)
	var protocolErr error
	for first := true; protocolErr == nil && sc.Scan(); {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		f, err := parseFrame(line)
		if first {
			first = false
			if err == nil && f.Type != "ready" {
				err = errors.New("first stdout line is not a ready frame")
			}
			ready <- err
			if err == nil {
				w.emit(RunnerEvent{Type: EventReady, PID: f.PID})
			}
			continue
		}
		if err != nil {
			// 流里出现了无法识别的行：之后的字节边界都不可信，停止解析。
			protocolErr = err
			continue
		}
		w.route(f)
	}
	if err := sc.Err(); protocolErr == nil && err != nil {
		protocolErr = fmt.Errorf("piworker: read stdout: %w", err)
	}

	// 流已结束。关掉 stdin 让 runner 走 EOF 自行退出；它若卡住，到点终止整个作业。
	stop := w.job.terminateAfter(closeGrace)
	_ = w.stdin.Close()
	waitErr := w.cmd.Wait()
	_, killErr := stop()

	w.mu.Lock()
	w.exitErr = errors.Join(protocolErr, waitErr, killErr)
	exitErr := w.exitErr
	w.mu.Unlock()
	w.finishTurn("", nil, fmt.Errorf("%w: %v", ErrRunnerExited, exitErr))
	w.emit(RunnerEvent{Type: EventExit, Err: exitErr})
	close(w.exited)
}

// route 把一帧转成事件；tool_call 另起协程执行，不阻塞后续帧的读取。
func (w *Worker) route(f *frame) {
	reqID := ""
	if f.ReqID != nil {
		reqID = *f.ReqID
	}
	switch f.Type {
	case "text_delta":
		w.emit(RunnerEvent{Type: EventTextDelta, ReqID: reqID, Delta: f.Delta})
	case "tool_call":
		call := &ToolCall{CallID: f.CallID, Tool: f.Tool, Args: json.RawMessage(f.Args)}
		w.emit(RunnerEvent{Type: EventToolCall, ReqID: reqID, ToolCall: call})
		t := w.activeTurn()
		w.wg.Go(func() { w.runTool(t, call) })
	case "turn_end":
		usage := Usage{}
		if f.Usage != nil {
			usage = *f.Usage
		}
		w.emit(RunnerEvent{Type: EventTurnEnd, ReqID: reqID, StopReason: f.StopReason, Usage: &usage})
		w.finishTurn(reqID, &TurnResult{ReqID: reqID, StopReason: f.StopReason, Usage: usage}, nil)
	case "error":
		w.emit(RunnerEvent{Type: EventError, ReqID: reqID, Code: f.Code, Message: f.Message})
		w.finishTurn(reqID, nil, &RunnerError{ReqID: reqID, Code: f.Code, Message: f.Message})
	}
}

// runTool 执行一次工具调用并把结果写回 runner。工具自身的失败只影响这一次调用。
// 由 wg.Go 启动，返回时自动 Done。
func (w *Worker) runTool(t *turnState, call *ToolCall) {
	res := toolResultFrame{V: protocolVersion, Type: "tool_result", CallID: call.CallID}
	if t == nil {
		res.Content = "tool call arrived outside of a prompt turn"
		_ = w.send(res)
		return
	}
	// json/v2 拒绝编码非法 UTF-8，而工具可能返回任意字节：上线前替换成 U+FFFD，原件仍按原样保存。
	content, err := w.tools(t.ctx, call.Tool, call.Args)
	res.OK, res.Content = err == nil, strings.ToValidUTF8(content, "\uFFFD")
	switch {
	case err != nil:
		res.Content = failureText(err)
	case len(content) > toolResultInlineMax:
		id, storeErr := w.offload(t.ctx, content)
		if storeErr != nil {
			res.OK, res.Content = false, failureText(storeErr)
		} else {
			res.ArtifactID, res.Truncated, res.Content = id, true, preview(res.Content)
		}
	}
	w.emit(RunnerEvent{
		Type: EventToolResult, ReqID: t.reqID, CallID: call.CallID,
		OK: res.OK, ArtifactID: res.ArtifactID, Truncated: res.Truncated, Bytes: len(content),
	})
	// 写不回去只可能是进程已在退出，Exit 事件会报告原因。
	_ = w.send(res)
}

// offload 把过大的工具结果原样存成 Artifact 并返回 artifact_id；绝不把超长内容写进协议帧。
func (w *Worker) offload(ctx context.Context, content string) (string, error) {
	meta, err := w.db.PutArtifact(ctx, w.cfg.ProjectID, artifactKindLog, []byte(content), false)
	if err != nil {
		return "", fmt.Errorf("piworker: store oversized tool result: %w", err)
	}
	return meta.ArtifactID, nil
}

// preview 截取 toolResultPreview 字节以内的前缀，并保证不切断多字节字符。
func preview(s string) string {
	if len(s) <= toolResultPreview {
		return s
	}
	return fmt.Sprintf("%s\n[truncated: %d bytes in total, full output saved as an artifact]", prefix(s, toolResultPreview), len(s))
}

// failureText 把工具失败的错误文本整理成一定能发出去的形式：非法 UTF-8 换成 U+FFFD（否则这帧编码失败、
// 模型那一侧的工具调用永远等不到结果），过长则截断。
func failureText(err error) string {
	const note = "\n[truncated]"
	msg := strings.ToValidUTF8(err.Error(), "\uFFFD")
	if len(msg) <= toolResultPreview {
		return msg
	}
	return prefix(msg, toolResultPreview-len(note)) + note
}

// prefix 返回不超过 max 字节、且不切断多字节字符的前缀。
func prefix(s string, max int) string {
	cut := s[:min(len(s), max)]
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

func (w *Worker) activeTurn() *turnState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.turn
}

// dropTurn 撤掉仍然占位的轮次（发送失败，或取消后 runner 没有回应）。
func (w *Worker) dropTurn(t *turnState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.turn == t {
		w.turn = nil
	}
}

// finishTurn 把结果交给等待中的 Prompt：reqID 为空表示不论哪一轮（进程退出时用）。
// 没有在等这一轮时什么也不做。
func (w *Worker) finishTurn(reqID string, result *TurnResult, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := w.turn
	if t == nil || (reqID != "" && t.reqID != reqID) {
		return
	}
	w.turn = nil
	t.result, t.err = result, err
	close(t.done)
}

func (w *Worker) emit(ev RunnerEvent) {
	if w.onEvent != nil {
		w.onEvent(ev)
	}
}

// tailBuffer 是只保留末尾若干字节的 io.Writer，用来在错误信息里附上 pi-runner 的 stderr 末尾。
// pi-runner 的 stderr 只有诊断信息：供应商密钥从不进入它的进程。
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
