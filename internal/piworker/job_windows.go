package piworker

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// Windows 没有把孤儿进程交给 init 的机制：主进程被杀或崩溃后，子进程会原样活着。
// 把 pi-runner 放进带 KILL_ON_JOB_CLOSE 的 Job Object 后，作业句柄随主进程一起消失时，
// 内核会终止作业内的全部进程。
//
// 标准 syscall 包没有封装 Job Object，这里按 S1-03 调 crypt32.dll 的同一写法惰性加载 kernel32。
const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnClose         = 0x00002000
	// AssignProcessToJobObject 要求进程句柄同时具备下面两项权限。
	processSetQuota = 0x0100
)

var (
	modKernel32                  = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = modKernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = modKernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = modKernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = modKernel32.NewProc("TerminateJobObject")
)

// 下面三个结构体的字段顺序与类型必须和 Win32 的 JOBOBJECT_EXTENDED_LIMIT_INFORMATION
// 逐字段一致（amd64 下依次为 64、48、144 字节），由 unsafe 直接传给内核。

type jobBasicLimitInfo struct {
	perProcessUserTimeLimit int64
	perJobUserTimeLimit     int64
	limitFlags              uint32
	minimumWorkingSetSize   uintptr
	maximumWorkingSetSize   uintptr
	activeProcessLimit      uint32
	affinity                uintptr
	priorityClass           uint32
	schedulingClass         uint32
}

type ioCounters struct {
	readOperationCount, writeOperationCount, otherOperationCount uint64
	readTransferCount, writeTransferCount, otherTransferCount    uint64
}

type jobExtendedLimitInfo struct {
	basic                 jobBasicLimitInfo
	io                    ioCounters
	processMemoryLimit    uintptr
	jobMemoryLimit        uintptr
	peakProcessMemoryUsed uintptr
	peakJobMemoryUsed     uintptr
}

// jobObject 是一个未命名、不可继承的作业句柄；最后一个句柄关闭时作业内进程全部终止。
type jobObject struct {
	handle syscall.Handle
}

// newKillOnCloseJob 创建作业并设置 KILL_ON_JOB_CLOSE。
func newKillOnCloseJob() (*jobObject, error) {
	handle, _, err := procCreateJobObjectW.Call(0, 0)
	if handle == 0 {
		return nil, fmt.Errorf("piworker: CreateJobObject: %w", callError(err))
	}
	info := jobExtendedLimitInfo{}
	info.basic.limitFlags = jobObjectLimitKillOnClose
	ok, _, err := procSetInformationJobObject.Call(
		uintptr(handle), jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info),
	)
	if ok == 0 {
		_ = syscall.CloseHandle(syscall.Handle(handle))
		return nil, fmt.Errorf("piworker: SetInformationJobObject: %w", callError(err))
	}
	return &jobObject{handle: syscall.Handle(handle)}, nil
}

// assign 把已启动的子进程放进作业。放不进去时返回错误，由调用方负责杀掉子进程——
// 绝不留一个不受作业管束的进程。
func (j *jobObject) assign(pid int) error {
	proc, err := syscall.OpenProcess(processSetQuota|syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("piworker: open process %d: %w", pid, err)
	}
	defer syscall.CloseHandle(proc)
	ok, _, callErr := procAssignProcessToJobObject.Call(uintptr(j.handle), uintptr(proc))
	if ok == 0 {
		return fmt.Errorf("piworker: AssignProcessToJobObject: %w", callError(callErr))
	}
	return nil
}

// terminate 终止作业内的全部进程，用于优雅退出超时后的强杀兜底。
func (j *jobObject) terminate() error {
	// 退出码取 1：被强杀的进程不能在 cmd.Wait 看来像一次正常退出。
	ok, _, err := procTerminateJobObject.Call(uintptr(j.handle), 1)
	if ok == 0 {
		return fmt.Errorf("piworker: TerminateJobObject: %w", callError(err))
	}
	return nil
}

// close 释放作业句柄；此时若仍有成员进程，KILL_ON_JOB_CLOSE 会把它们全部终止。
func (j *jobObject) close() error {
	if err := syscall.CloseHandle(j.handle); err != nil {
		return fmt.Errorf("piworker: CloseHandle(job): %w", err)
	}
	return nil
}

// callError 把 LazyProc.Call 的 err 整理成可读错误。该 err 在成功时恒为 Errno(0)，
// 所以只在失败路径调用；若失败却没有错误码，就如实说明而不是编造一个。
func callError(err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno == 0 {
		return errors.New("failed without an error code")
	}
	return err
}
