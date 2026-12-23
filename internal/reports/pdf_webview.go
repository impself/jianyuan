//go:build windows

package reports

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	wmQuit        = 0x0012
	coinitApt     = 0x2
	wsOverlapped  = 0x00000000
	swHide        = 0
	maxInlineHTML = 1500 << 10
	defaultPDFTO  = 45 * time.Second

	// WebView2 Evergreen Runtime 注册表键值（与 Wails v3 内置 loader 一致）。
	edgeClientStatePrefix = `Software\Microsoft\EdgeUpdate\ClientState\`
)

var webview2ChannelUUIDs = []string{
	"{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}", // Stable
	"{2CD8A007-E189-409D-A2C8-9AF4EF3C72AA}", // Beta
	"{0D50BFEC-CD6A-4F9A-964C-C7416E3ACB10}", // Dev
	"{65C35B14-6C1D-4122-AC46-7148CC9D6497}", // Canary
}

var (
	user32                 = windows.NewLazySystemDLL("user32.dll")
	ole32                  = windows.NewLazySystemDLL("ole32.dll")
	procCreateWindowExW    = user32.NewProc("CreateWindowExW")
	procDestroyWindow      = user32.NewProc("DestroyWindow")
	procShowWindow         = user32.NewProc("ShowWindow")
	procGetMessageW        = user32.NewProc("GetMessageW")
	procTranslateMessage   = user32.NewProc("TranslateMessage")
	procDispatchMessageW   = user32.NewProc("DispatchMessageW")
	procPostThreadMessageW = user32.NewProc("PostThreadMessageW")
	procCoInitializeEx     = ole32.NewProc("CoInitializeEx")
	procCoUninitialize     = ole32.NewProc("CoUninitialize")
	kernel32               = windows.NewLazySystemDLL("kernel32.dll")
	procGetCurrentThreadID = kernel32.NewProc("GetCurrentThreadId")
)

// COM 接口 GUID（直接核对自 WebView2 SDK IDL / Wails v3 v3.1.0 绑定）。
var (
	iidIUnknown = windows.GUID{
		Data1: 0x00000000, Data2: 0x0000, Data3: 0x0000,
		Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46},
	}
	iidICoreWebView2Environment = windows.GUID{
		Data1: 0xb96d755e, Data2: 0x0319, Data3: 0x4e92,
		Data4: [8]byte{0xa2, 0x96, 0x23, 0x43, 0x6f, 0x46, 0xa1, 0xfc},
	}
	iidICoreWebView2_7 = windows.GUID{
		Data1: 0x79c24d83, Data2: 0x09a3, Data3: 0x45ae,
		Data4: [8]byte{0x94, 0x18, 0x48, 0x7f, 0x32, 0xa5, 0x87, 0x40},
	}
	iidEnvCompleted = windows.GUID{
		Data1: 0x4e8a3389, Data2: 0xc9d8, Data3: 0x4bd2,
		Data4: [8]byte{0xb6, 0xb5, 0x12, 0x4f, 0xee, 0x6c, 0xc1, 0x4d},
	}
	iidCtrlCompleted = windows.GUID{
		Data1: 0x6c4819f3, Data2: 0xc9b7, Data3: 0x4260,
		Data4: [8]byte{0x81, 0x27, 0xc9, 0xf5, 0xbd, 0xe7, 0xf6, 0x8c},
	}
	iidNavCompleted = windows.GUID{
		Data1: 0xd33a35bf, Data2: 0x1c49, Data3: 0x4f98,
		Data4: [8]byte{0x93, 0xab, 0x00, 0x6e, 0x05, 0x33, 0xfe, 0x1c},
	}
	iidPDFCompleted = windows.GUID{
		Data1: 0xccf1ef04, Data2: 0xfd8e, Data3: 0x4d5f,
		Data4: [8]byte{0xb2, 0xde, 0x09, 0x83, 0xe4, 0x1b, 0x8c, 0x36},
	}
)

// COM vtable 精确槽位索引（均已对照 wails/v3 v3.1.0 internal/webview2 核验）。
const (
	vtblQueryInterface = 0
	vtblRelease        = 2

	vtblEnvCreateController = 3

	vtblCtrlPutIsVisible    = 4
	vtblCtrlPutBounds       = 6
	vtblCtrlClose           = 24
	vtblCtrlGetCoreWebView2 = 25

	vtblWV2Navigate               = 5
	vtblWV2NavigateToString       = 6
	vtblWV2AddNavigationCompleted = 15
	vtblWV2_7PrintToPdf           = 80

	vtblNavArgsGetIsSuccess = 3
)

type winRect struct{ Left, Top, Right, Bottom int32 }
type winPoint struct{ X, Y int32 }
type winMsg struct {
	HWND    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

// comObj 直接按强类型虚表数组映射原生 COM 对象指针，避免 unsafe.Pointer 指针算术。
type comObj struct {
	vtbl *[128]uintptr
}

type comHandlerObj struct {
	vtbl *comHandlerVtbl
	id   uint64
	iid  *windows.GUID
}

type comHandlerVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
	Invoke         uintptr
}

type pdfJob struct {
	id         uint64
	threadID   uint32
	tmpPDFPath string
	html       []byte
	htmlFile   string

	env        *comObj
	controller *comObj
	webview    *comObj
	webview7   *comObj

	err  error
	done atomic.Bool

	envHandler  *comHandlerObj
	ctrlHandler *comHandlerObj
	navHandler  *comHandlerObj
	pdfHandler  *comHandlerObj
}

var (
	pdfJobSeq     atomic.Uint64
	pdfJobs       sync.Map // uint64 -> *pdfJob
	pdfHandlerMap = sync.OnceValue(initPDFHandlerVtables)
)

type pdfVtables struct {
	env, ctrl, nav, pdf comHandlerVtbl
}

func initPDFHandlerVtables() pdfVtables {
	qi := syscall.NewCallback(func(this *comHandlerObj, refiid *windows.GUID, obj **comHandlerObj) uintptr {
		if obj == nil {
			return uintptr(windows.E_POINTER)
		}
		if refiid != nil && (*refiid == iidIUnknown || (this != nil && this.iid != nil && *refiid == *this.iid)) {
			*obj = this
			return uintptr(windows.S_OK)
		}
		*obj = nil
		return uintptr(windows.E_NOINTERFACE)
	})
	addRef := syscall.NewCallback(func(*comHandlerObj) uintptr { return 1 })
	release := syscall.NewCallback(func(*comHandlerObj) uintptr { return 1 })

	lookup := func(this *comHandlerObj) *pdfJob {
		if this == nil {
			return nil
		}
		if v, ok := pdfJobs.Load(this.id); ok {
			return v.(*pdfJob)
		}
		return nil
	}

	envInvoke := syscall.NewCallback(func(this *comHandlerObj, hr uintptr, env *comObj) uintptr {
		if job := lookup(this); job != nil {
			job.onEnvCreated(hr, env)
		}
		return 0
	})
	ctrlInvoke := syscall.NewCallback(func(this *comHandlerObj, hr uintptr, ctrl *comObj) uintptr {
		if job := lookup(this); job != nil {
			job.onControllerCreated(hr, ctrl)
		}
		return 0
	})
	navInvoke := syscall.NewCallback(func(this *comHandlerObj, sender, args *comObj) uintptr {
		if job := lookup(this); job != nil {
			job.onNavigationCompleted(args)
		}
		return 0
	})
	pdfInvoke := syscall.NewCallback(func(this *comHandlerObj, hr, okFlag uintptr) uintptr {
		if job := lookup(this); job != nil {
			job.onPrintCompleted(hr, okFlag)
		}
		return 0
	})

	return pdfVtables{
		env:  comHandlerVtbl{qi, addRef, release, envInvoke},
		ctrl: comHandlerVtbl{qi, addRef, release, ctrlInvoke},
		nav:  comHandlerVtbl{qi, addRef, release, navInvoke},
		pdf:  comHandlerVtbl{qi, addRef, release, pdfInvoke},
	}
}

// ExportPDFViaWebView2 使用 Windows 系统已安装的 WebView2 Runtime 隐藏窗口调用 ICoreWebView2_7.PrintToPdf
// 将同源 HTML 渲染为 PDF（零外部 Chromium/wkhtmltopdf 依赖）。
func ExportPDFViaWebView2(ctx context.Context, htmlContent []byte, outPath string) error {
	if len(bytes.TrimSpace(htmlContent)) == 0 {
		return errors.New("reports: empty html content for pdf export")
	}
	outPath = strings.TrimSpace(outPath)
	if outPath == "" {
		return errors.New("reports: pdf out_path is required")
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return fmt.Errorf("reports: resolve pdf path: %w", err)
	}
	if err := ensureExportDir(absOut); err != nil {
		return err
	}
	if info, statErr := os.Stat(absOut); statErr == nil && info.Mode()&0o200 == 0 {
		return fmt.Errorf("reports: target pdf file %q is read-only", absOut)
	}

	dllPath, err := findEmbeddedWebViewDLL()
	if err != nil {
		return fmt.Errorf("reports: locate WebView2 Runtime: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "yuanjian-pdf-wv2-*")
	if err != nil {
		return fmt.Errorf("reports: create temp webview2 dir: %w", err)
	}
	defer func() {
		// msedgewebview2 子进程退出释放文件锁存在短暂延迟，尽力清理。
		for range 5 {
			if os.RemoveAll(tmpDir) == nil {
				return
			}
			time.Sleep(120 * time.Millisecond)
		}
	}()

	tmpPDF := filepath.Join(filepath.Dir(absOut), fmt.Sprintf(".yuanjian-pdf-%d-%d.pdf", os.Getpid(), time.Now().UnixNano()))
	defer os.Remove(tmpPDF)

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultPDFTO)
		defer cancel()
	}

	resCh := make(chan error, 1)
	go func() {
		resCh <- runWebView2PDFJob(ctx, dllPath, tmpDir, htmlContent, tmpPDF)
	}()

	if err := <-resCh; err != nil {
		return err
	}
	data, err := os.ReadFile(tmpPDF)
	if err != nil {
		return fmt.Errorf("reports: read generated pdf: %w", err)
	}
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return errors.New("reports: WebView2 output is not a valid PDF document")
	}
	if err := os.Rename(tmpPDF, absOut); err != nil {
		return fmt.Errorf("reports: move pdf into place: %w", err)
	}
	return nil
}

func runWebView2PDFJob(ctx context.Context, dllPath, tmpDir string, htmlContent []byte, tmpPDF string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	coHR, _, _ := procCoInitializeEx.Call(0, coinitApt)
	if coHR == 0 || coHR == 1 {
		defer procCoUninitialize.Call()
	}

	tidRaw, _, _ := procGetCurrentThreadID.Call()
	tid := uint32(tidRaw)

	className, err := windows.UTF16PtrFromString("STATIC")
	if err != nil {
		return err
	}
	winTitle, err := windows.UTF16PtrFromString("yuanjian-pdf-hidden")
	if err != nil {
		return err
	}
	hwnd, _, callErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(winTitle)),
		wsOverlapped,
		0, 0, 1024, 768,
		0, 0, 0, 0,
	)
	if hwnd == 0 {
		return fmt.Errorf("reports: create hidden pdf window: %w", callErr)
	}
	procShowWindow.Call(hwnd, swHide)
	defer procDestroyWindow.Call(hwnd)

	vt := pdfHandlerMap()
	id := pdfJobSeq.Add(1)
	job := &pdfJob{
		id:         id,
		threadID:   tid,
		tmpPDFPath: tmpPDF,
		html:       htmlContent,
	}
	if len(htmlContent) > maxInlineHTML {
		htmlPath := filepath.Join(tmpDir, "report.html")
		if err := os.WriteFile(htmlPath, htmlContent, 0o600); err != nil {
			return fmt.Errorf("reports: write temp html for pdf: %w", err)
		}
		job.htmlFile = htmlPath
	}
	job.envHandler = &comHandlerObj{vtbl: &vt.env, id: id, iid: &iidEnvCompleted}
	job.ctrlHandler = &comHandlerObj{vtbl: &vt.ctrl, id: id, iid: &iidCtrlCompleted}
	job.navHandler = &comHandlerObj{vtbl: &vt.nav, id: id, iid: &iidNavCompleted}
	job.pdfHandler = &comHandlerObj{vtbl: &vt.pdf, id: id, iid: &iidPDFCompleted}

	pdfJobs.Store(id, job)
	defer pdfJobs.Delete(id)
	defer runtime.KeepAlive(job)
	defer func() {
		if job.controller != nil {
			comCall(job.controller, vtblCtrlClose)
			comRelease(job.controller)
			job.controller = nil
		}
		if job.webview7 != nil {
			comRelease(job.webview7)
			job.webview7 = nil
		}
		if job.webview != nil {
			comRelease(job.webview)
			job.webview = nil
		}
		if job.env != nil {
			comRelease(job.env)
			job.env = nil
		}
	}()

	dll, err := windows.LoadDLL(dllPath)
	if err != nil {
		return fmt.Errorf("reports: load EmbeddedBrowserWebView.dll: %w", err)
	}
	createProc, err := dll.FindProc("CreateWebViewEnvironmentWithOptionsInternal")
	if err != nil {
		return fmt.Errorf("reports: find CreateWebViewEnvironmentWithOptionsInternal: %w", err)
	}

	userDataDir := filepath.Join(tmpDir, "ebwv2")
	userDataPtr, err := windows.UTF16PtrFromString(userDataDir)
	if err != nil {
		return err
	}

	// 启动取消/超时监视器：通过 PostThreadMessageW(WM_QUIT) 唤醒 STA 消息循环。
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			job.fail(ctx.Err())
		case <-stopWatch:
		}
	}()

	// 等待控制器建立前先保存 hwnd，防止回调同步到达时缺失。
	pendingHWND.Store(id, hwnd)
	defer pendingHWND.Delete(id)

	// runtimeType=0 表示使用系统已安装的 Evergreen WebView2 Runtime。
	hr, _, _ := createProc.Call(
		1,
		0,
		uintptr(unsafe.Pointer(userDataPtr)),
		0,
		uintptr(unsafe.Pointer(job.envHandler)),
	)
	if int32(hr) < 0 {
		return fmt.Errorf("reports: CreateWebViewEnvironmentWithOptionsInternal failed: 0x%x", uint32(hr))
	}

	var msg winMsg
	for {
		if job.done.Load() {
			break
		}
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 || msg.Message == wmQuit {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	if !job.done.Load() && job.err == nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			job.err = ctxErr
		} else {
			job.err = errors.New("reports: WebView2 PDF message loop exited before completion")
		}
	}
	return job.err
}

var pendingHWND sync.Map // uint64 -> uintptr

func (j *pdfJob) fail(err error) {
	if j.done.CompareAndSwap(false, true) {
		j.err = err
		procPostThreadMessageW.Call(uintptr(j.threadID), wmQuit, 0, 0)
	}
}

func (j *pdfJob) succeed() {
	if j.done.CompareAndSwap(false, true) {
		procPostThreadMessageW.Call(uintptr(j.threadID), wmQuit, 0, 0)
	}
}

func (j *pdfJob) onEnvCreated(hr uintptr, rawEnv *comObj) {
	if int32(hr) < 0 || rawEnv == nil {
		j.fail(fmt.Errorf("reports: WebView2 environment creation failed: 0x%x", uint32(hr)))
		return
	}
	var env *comObj
	qhr := comCall(rawEnv, vtblQueryInterface, uintptr(unsafe.Pointer(&iidICoreWebView2Environment)), uintptr(unsafe.Pointer(&env)))
	if int32(qhr) < 0 || env == nil {
		j.fail(fmt.Errorf("reports: QueryInterface ICoreWebView2Environment failed: 0x%x", uint32(qhr)))
		return
	}
	j.env = env
	hwndVal, ok := pendingHWND.Load(j.id)
	if !ok {
		j.fail(errors.New("reports: hidden hwnd missing"))
		return
	}
	chr := comCall(j.env, vtblEnvCreateController, hwndVal.(uintptr), uintptr(unsafe.Pointer(j.ctrlHandler)))
	if int32(chr) < 0 {
		j.fail(fmt.Errorf("reports: CreateCoreWebView2Controller failed: 0x%x", uint32(chr)))
	}
}

func (j *pdfJob) onControllerCreated(hr uintptr, ctrl *comObj) {
	if int32(hr) < 0 || ctrl == nil {
		j.fail(fmt.Errorf("reports: WebView2 controller creation failed: 0x%x", uint32(hr)))
		return
	}
	comCall(ctrl, 1) // AddRef
	j.controller = ctrl

	bounds := winRect{0, 0, 1024, 768}
	comCall(ctrl, vtblCtrlPutBounds, uintptr(unsafe.Pointer(&bounds)))
	comCall(ctrl, vtblCtrlPutIsVisible, 0)

	var wv *comObj
	ghr := comCall(ctrl, vtblCtrlGetCoreWebView2, uintptr(unsafe.Pointer(&wv)))
	if int32(ghr) < 0 || wv == nil {
		j.fail(fmt.Errorf("reports: get_CoreWebView2 failed: 0x%x", uint32(ghr)))
		return
	}
	j.webview = wv

	var token int64
	nhr := comCall(wv, vtblWV2AddNavigationCompleted, uintptr(unsafe.Pointer(j.navHandler)), uintptr(unsafe.Pointer(&token)))
	if int32(nhr) < 0 {
		j.fail(fmt.Errorf("reports: add_NavigationCompleted failed: 0x%x", uint32(nhr)))
		return
	}

	if j.htmlFile != "" {
		u := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(j.htmlFile)}).String()
		uPtr, err := windows.UTF16PtrFromString(u)
		if err != nil {
			j.fail(err)
			return
		}
		if r := comCall(wv, vtblWV2Navigate, uintptr(unsafe.Pointer(uPtr))); int32(r) < 0 {
			j.fail(fmt.Errorf("reports: WebView2 Navigate failed: 0x%x", uint32(r)))
		}
		return
	}
	htmlPtr, err := windows.UTF16PtrFromString(string(j.html))
	if err != nil {
		j.fail(err)
		return
	}
	if r := comCall(wv, vtblWV2NavigateToString, uintptr(unsafe.Pointer(htmlPtr))); int32(r) < 0 {
		j.fail(fmt.Errorf("reports: WebView2 NavigateToString failed: 0x%x", uint32(r)))
	}
}

func (j *pdfJob) onNavigationCompleted(args *comObj) {
	if args != nil {
		var okInt int32
		comCall(args, vtblNavArgsGetIsSuccess, uintptr(unsafe.Pointer(&okInt)))
		if okInt == 0 {
			j.fail(errors.New("reports: WebView2 failed to render report HTML"))
			return
		}
	}
	var wv7 *comObj
	qhr := comCall(j.webview, vtblQueryInterface, uintptr(unsafe.Pointer(&iidICoreWebView2_7)), uintptr(unsafe.Pointer(&wv7)))
	if int32(qhr) < 0 || wv7 == nil {
		j.fail(fmt.Errorf("reports: WebView2 Runtime does not support PrintToPdf (0x%x)", uint32(qhr)))
		return
	}
	j.webview7 = wv7

	pdfPtr, err := windows.UTF16PtrFromString(j.tmpPDFPath)
	if err != nil {
		j.fail(err)
		return
	}
	phr := comCall(wv7, vtblWV2_7PrintToPdf, uintptr(unsafe.Pointer(pdfPtr)), 0, uintptr(unsafe.Pointer(j.pdfHandler)))
	if int32(phr) < 0 {
		j.fail(fmt.Errorf("reports: PrintToPdf invocation failed: 0x%x", uint32(phr)))
	}
}

func (j *pdfJob) onPrintCompleted(hr, okFlag uintptr) {
	if int32(hr) < 0 {
		j.fail(fmt.Errorf("reports: PrintToPdf failed: 0x%x", uint32(hr)))
		return
	}
	if okFlag == 0 {
		j.fail(errors.New("reports: PrintToPdf returned unsuccessful"))
		return
	}
	j.succeed()
}

func comCall(obj *comObj, slot int, args ...uintptr) uintptr {
	proc := obj.vtbl[slot]
	callArgs := make([]uintptr, 0, 1+len(args))
	callArgs = append(callArgs, uintptr(unsafe.Pointer(obj)))
	callArgs = append(callArgs, args...)
	r1, _, _ := syscall.SyscallN(proc, callArgs...)
	return r1
}

func comRelease(obj *comObj) {
	comCall(obj, vtblRelease)
}

func findEmbeddedWebViewDLL() (string, error) {
	for _, uuid := range webview2ChannelUUIDs {
		subKey := edgeClientStatePrefix + uuid
		for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
			k, err := registry.OpenKey(root, subKey, registry.READ|registry.WOW64_32KEY)
			if err != nil {
				continue
			}
			folder, _, err := k.GetStringValue("EBWebView")
			_ = k.Close()
			if err != nil || folder == "" {
				continue
			}
			dll := filepath.Join(folder, "EBWebView", "x64", "EmbeddedBrowserWebView.dll")
			if info, statErr := os.Stat(dll); statErr == nil && info.Mode().IsRegular() {
				return dll, nil
			}
		}
	}
	return "", errors.New("Microsoft Edge WebView2 Runtime (EmbeddedBrowserWebView.dll) not found")
}
