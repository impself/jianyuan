// Command yuanjian 是源鉴桌面应用的入口：Wails v3 单进程承载窗口，绑定 internal/app 的服务，
// 并在退出时回收 pi-runner 子进程、模型代理、事件服务与 SQLite 连接。
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"yuanjian"
	"yuanjian/internal/app"
	"yuanjian/internal/coding"
	"yuanjian/internal/gitws"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

// appVersion 是侧边栏左上角显示的应用版本，构建时可通过 -ldflags "-X main.appVersion=..." 覆盖。
var appVersion = "1.0.0"

const (
	logFileName = "yuanjian.log"
	// maxLogBytes 是日志启动时轮转的阈值：超过就把旧日志让位给 .log.1，长期使用不会无限增长。
	maxLogBytes = 8 << 20
)

// rotateLog 在日志超过 maxLogBytes 时把它改名为 .log.1（已有的 .log.1 直接被替换）。轮转失败只是日志
// 长一点，不值得为此拒绝启动。
func rotateLog(path string) {
	if info, err := os.Stat(path); err == nil && info.Size() > maxLogBytes {
		_ = os.Rename(path, path+".1")
	}
}

func main() {
	if err := run(); err != nil {
		// GUI 程序没有控制台：不弹窗的话，用户看到的就是双击之后什么都没发生。
		showDialog("源鉴 Yuanjian 启动失败", err.Error(), iconError)
		os.Exit(1)
	}
}

func run() (err error) {
	dataDir, err := resolveDataDir()
	if err != nil {
		return err
	}
	// 同一个数据目录同时只能有一个源鉴进程。双开时第二个进程说清楚并退出，而不是两边各自改写同一份密钥库。
	release, err := lockInstance(dataDir)
	if errors.Is(err, errAlreadyRunning) {
		showDialog("源鉴 Yuanjian", "源鉴已经在运行：同一份数据只能打开一个窗口。请回到已打开的窗口继续；如果它确实已经关了，稍等几秒再试。", iconInformation)
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	// GUI 程序没有控制台：诊断信息写进数据目录下的日志文件。
	rotateLog(filepath.Join(dataDir, logFileName))
	logFile, err := os.OpenFile(filepath.Join(dataDir, logFileName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("yuanjian: open log file: %w", err)
	}
	defer logFile.Close()
	log.SetOutput(logFile)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	// 失败原因要趁日志文件还开着写进去：run 返回后文件已关闭，main 里再写就丢了。
	defer func() {
		if err != nil {
			log.Printf("yuanjian: startup failed: %v", err)
		}
	}()

	var (
		db       *store.DB
		vault    *secrets.Vault
		proxy    *modelproxy.Proxy
		events   *app.EventServer
		chat     *app.ChatService
		auditSvc *app.AuditService
	)
	// 任何一步失败都要退干净已经打开的资源；正常退出时由 Wails 的 OnShutdown 调用同一个函数。
	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			if auditSvc != nil {
				auditSvc.Close() // 取消在途六阶段审计编排
			}
			if chat != nil {
				chat.Close() // 取消在途提问，并等 pi-runner 子进程退出
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if proxy != nil {
				log.Printf("close model proxy: %v", proxy.Close(ctx))
			}
			if events != nil {
				log.Printf("close event server: %v", events.Close())
			}
			if db != nil {
				log.Printf("close database: %v", db.Close())
			}
		})
	}
	defer shutdown()

	if db, err = store.Open(dataDir); err != nil {
		return fmt.Errorf("yuanjian: open database: %w", err)
	}
	if vault, err = secrets.OpenVault(dataDir); err != nil {
		return fmt.Errorf("yuanjian: open secret vault: %w", err)
	}
	if proxy, err = modelproxy.New(db, vault); err != nil {
		return fmt.Errorf("yuanjian: start model proxy: %w", err)
	}
	logs := app.NewExecutionLogHub()
	if events, err = app.ListenEventsWithLogs(db, logs); err != nil {
		return fmt.Errorf("yuanjian: start event server: %w", err)
	}
	containerRunner, err := sandbox.NewRunner(db, dataDir, "")
	if err != nil {
		return fmt.Errorf("yuanjian: initialize container runner: %w", err)
	}
	node, err := resolveNode()
	if err != nil {
		return err
	}
	runner, err := resolveRunner()
	if err != nil {
		return err
	}
	gitMgr, err := gitws.NewManager(db, dataDir, "")
	if err != nil {
		return fmt.Errorf("yuanjian: initialize worktree manager: %w", err)
	}
	if count, err := gitMgr.RecoverApprovals(context.Background()); err != nil {
		return fmt.Errorf("yuanjian: recover approvals: %w", err)
	} else if count > 0 {
		log.Printf("yuanjian: recovered %d uncommitted approval(s)", count)
	}
	if orphans, err := gitMgr.RecoverOrphanWorktrees(context.Background()); err != nil {
		log.Printf("yuanjian: recover orphan worktrees: %v", err)
	} else if len(orphans) > 0 {
		log.Printf("yuanjian: removed %d orphan worktree path(s)", len(orphans))
	}
	if rt := sandbox.DetectRuntime(context.Background(), ""); rt.Backend != sandbox.BackendNone {
		if removed, err := sandbox.CleanupOrphans(context.Background(), rt); err != nil {
			log.Printf("yuanjian: cleanup orphan containers: %v", err)
		} else if removed > 0 {
			log.Printf("yuanjian: removed %d orphan container(s)", removed)
		}
	}
	codingFlags := coding.DefaultFlags()
	if group := os.Getenv("YUANJIAN_EVAL_GROUP"); group != "" {
		if codingFlags, err = coding.FlagsForGroup(group); err != nil {
			return fmt.Errorf("yuanjian: invalid YUANJIAN_EVAL_GROUP: %w", err)
		}
	}
	coverageSignals := coding.NewSignalStore()
	codingSvc := app.NewCodingService(db, codingFlags)
	codingSvc.SetSignalStore(coverageSignals)
	codingSvc.SetWorktreeManager(gitMgr)
	codingSvc.SetVault(vault)
	chat = app.NewChatService(db, vault, proxy, app.ChatRuntime{
		NodePath: node, RunnerPath: runner, DataDir: dataDir,
		StaticGraphTools: os.Getenv("YUANJIAN_STATIC_GRAPH_TOOLS") == "1",
		EditManager:      gitMgr,
		ContainerRunner:  containerRunner,
		CodingFlags:      codingFlags,
		CoverageSignals:  coverageSignals,
	})
	// 上次运行被强行结束（断电、崩溃、被任务管理器结束）时留下的提问，在接受任何新提问之前先收尾。
	interrupted, err := chat.RecoverInterrupted(context.Background())
	if err != nil {
		return fmt.Errorf("yuanjian: recover interrupted chats: %w", err)
	}
	if interrupted > 0 {
		log.Printf("yuanjian: recovered %d interrupted chat task(s)", interrupted)
	}

	scheduler := scanflow.New(db, proxy, 0)
	if rep, err := scheduler.RecoverOnStartup(context.Background()); err != nil {
		return fmt.Errorf("yuanjian: recover audit scheduler: %w", err)
	} else if rep.PausedTasks > 0 || rep.RequeuedItems > 0 || rep.UnknownModelCall > 0 {
		log.Printf("yuanjian: recovered audit tasks=%d items=%d unknown_calls=%d", rep.PausedTasks, rep.RequeuedItems, rep.UnknownModelCall)
	}
	auditSvc = app.NewAuditService(db, containerRunner, app.AuditRuntime{
		GitManager: gitMgr,
		Scheduler:  scheduler,
		Proxy:      proxy,
		Vault:      vault,
		DataDir:    dataDir,
		NodePath:   node,
		RunnerPath: runner,
	})

	shell := &ShellService{events: events}
	wailsApp := application.New(application.Options{
		Name:        "Yuanjian",
		Description: "源鉴：高质量编码与专业安全审计双模式工作台",
		Services: []application.Service{
			application.NewService(app.NewProjectService(db)),
			application.NewService(chat),
			application.NewService(codingSvc),
			application.NewService(app.NewKnowledgeService(db, dataDir)),
			application.NewService(app.NewEditService(db, gitMgr)),
			application.NewService(app.NewSandboxService(db, containerRunner, logs)),
			application.NewService(auditSvc),
			application.NewService(app.NewReportService(db)),
			application.NewService(app.NewSettingsService(db, vault, dataDir)),
			application.NewService(shell),
		},
		Assets:     application.AssetOptions{Handler: application.AssetFileServerFS(yuanjian.Assets)},
		Windows:    application.WindowsOptions{AdditionalBrowserArgs: debugPortArgs()},
		OnShutdown: shutdown,
	})
	window := wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "源鉴 Yuanjian",
		// 三栏布局（侧边栏 240 + 对话区 + 右侧工作区 480）在 1440 宽下才放得开；最小时保证侧边栏加一个可用的对话区。
		Width:     1440,
		Height:    900,
		MinWidth:  960,
		MinHeight: 600,
		// 没有系统标题栏：顶部的拖拽区与最小化、最大化、关闭按钮由前端来画。
		Frameless: true,
		// 与前端的面板底色（--color-base）保持一致，窗口出现时不会先闪一下别的颜色。
		BackgroundColour: application.NewRGB(23, 23, 23),
		URL:              "/",
	})
	shell.attach(wailsApp, window)
	if err := wailsApp.Run(); err != nil {
		return fmt.Errorf("yuanjian: run desktop application: %w", err)
	}
	return nil
}

// resolveDataDir 返回应用数据目录：环境变量 YUANJIAN_DATA_DIR 优先，否则是 %LOCALAPPDATA%\yuanjian。
func resolveDataDir() (string, error) {
	dir := os.Getenv("YUANJIAN_DATA_DIR")
	if dir == "" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			return "", errors.New("yuanjian: LOCALAPPDATA is not set; set YUANJIAN_DATA_DIR")
		}
		dir = filepath.Join(base, "yuanjian")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("yuanjian: create data dir: %w", err)
	}
	return dir, nil
}

// resolveNode 返回运行 pi-runner 的 Node 可执行文件：环境变量 YUANJIAN_NODE 优先，否则用 PATH 里的 node。
func resolveNode() (string, error) {
	if path := os.Getenv("YUANJIAN_NODE"); path != "" {
		if err := existingFile("YUANJIAN_NODE", path); err != nil {
			return "", err
		}
		return path, nil
	}
	path, err := exec.LookPath("node")
	if err != nil {
		return "", fmt.Errorf("yuanjian: node is required to run pi-runner: %w", err)
	}
	return path, nil
}

// resolveRunner 返回 pi-runner 入口文件：环境变量 YUANJIAN_RUNNER 优先，
// 否则在可执行文件所在目录及其上级找 pi-runner/dist/index.js（开发构建时是 bin\yuanjian.exe 的上一级）。
// 只认可执行文件旁边的文件，不从当前工作目录找：从哪里启动程序，不该决定它执行哪份脚本。
func resolveRunner() (string, error) {
	if path := os.Getenv("YUANJIAN_RUNNER"); path != "" {
		if err := existingFile("YUANJIAN_RUNNER", path); err != nil {
			return "", err
		}
		return filepath.Clean(path), nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("yuanjian: locate executable: %w", err)
	}
	dir := filepath.Dir(exe)
	for _, candidate := range []string{
		filepath.Join(dir, "pi-runner", "dist", "index.js"),
		filepath.Join(dir, "..", "pi-runner", "dist", "index.js"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			return filepath.Clean(candidate), nil
		}
	}
	return "", fmt.Errorf("yuanjian: pi-runner/dist/index.js not found next to %s; set YUANJIAN_RUNNER", exe)
}

// existingFile 核对环境变量 name 指向的文件确实存在：覆盖项配错时在启动阶段就报出来，而不是等到第一次提问。
func existingFile(name, path string) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("yuanjian: %s=%s is unusable: %w", name, path, err)
	}
	return nil
}
