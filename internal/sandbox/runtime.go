// Package sandbox 提供 Windows Docker Desktop / Podman 运行时探测、五重硬隔离容器执行与无容器优雅降级。
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	BackendDocker = "docker"
	BackendPodman = "podman"
	BackendNone   = "none"

	AppLabelKey = "yuanjian.app"
	AppLabelVal = "1"
	RunLabelKey = "yuanjian.run_id"

	ReasonRuntimeUnavailable = "container_runtime_unavailable"

	probeTimeout   = 5 * time.Second
	cleanupTimeout = 15 * time.Second
)

// ErrContainerUnavailable：本机没有可用的 Docker 或 Podman 守护进程，拒绝在宿主机裸跑。
var ErrContainerUnavailable = errors.New("sandbox: container runtime unavailable")

// RuntimeInfo 描述当前探测到的容器运行时状态。
type RuntimeInfo struct {
	Backend string `json:"backend"` // docker | podman | none
	Binary  string `json:"binary"`  // 可执行文件绝对路径；不可用时为空
	Version string `json:"version"` // 服务端版本号；不可用时为空
	Reason  string `json:"reason"`  // 不可用时的可读诊断信息
}

// DetectRuntime 自动探测可用的 Docker Desktop 或 Podman 运行时。
// preferred 为 "" 时按 docker -> podman 顺序探测；为 "none" 时直接返回不可用。
func DetectRuntime(ctx context.Context, preferred string) RuntimeInfo {
	pref := strings.ToLower(strings.TrimSpace(preferred))
	var candidates []string
	switch pref {
	case BackendNone:
		return RuntimeInfo{Backend: BackendNone, Reason: "disabled by configuration"}
	case BackendDocker:
		candidates = []string{BackendDocker, BackendPodman}
	case BackendPodman:
		candidates = []string{BackendPodman, BackendDocker}
	case "":
		candidates = []string{BackendDocker, BackendPodman}
	default:
		return RuntimeInfo{Backend: BackendNone, Reason: fmt.Sprintf("unsupported preferred runtime %q", preferred)}
	}

	var reasons []string
	for _, name := range candidates {
		info := probeBackend(ctx, name)
		if info.Backend != BackendNone {
			return info
		}
		reasons = append(reasons, name+": "+info.Reason)
	}
	return RuntimeInfo{
		Backend: BackendNone,
		Reason:  strings.Join(reasons, "; "),
	}
}

func probeBackend(ctx context.Context, name string) RuntimeInfo {
	bin, err := exec.LookPath(name)
	if err != nil {
		return RuntimeInfo{Backend: BackendNone, Reason: "not installed"}
	}
	pCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	format := "{{.ServerVersion}}"
	if name == BackendPodman {
		format = "{{.Version.Version}}"
	}
	out, err := runCLI(pCtx, bin, "info", "--format", format)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return RuntimeInfo{Backend: BackendNone, Reason: msg}
	}
	return RuntimeInfo{
		Backend: name,
		Binary:  bin,
		Version: strings.TrimSpace(string(out)),
	}
}

// CleanupOrphans 按 label yuanjian.app=1 查找并强制删除全部残留容器。
func CleanupOrphans(ctx context.Context, rt RuntimeInfo) (int, error) {
	if rt.Backend == BackendNone || rt.Binary == "" {
		return 0, nil
	}
	cCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	out, err := runCLI(cCtx, rt.Binary, "ps", "-a", "-q", "--filter", "label="+AppLabelKey+"="+AppLabelVal)
	if err != nil {
		return 0, fmt.Errorf("sandbox: list orphan containers: %w", err)
	}
	var removed int
	var errs []error
	for line := range strings.Lines(string(out)) {
		id := strings.TrimSpace(line)
		if id == "" || !isContainerID(id) {
			continue
		}
		if _, rmErr := runCLI(cCtx, rt.Binary, "rm", "-f", id); rmErr != nil {
			errs = append(errs, fmt.Errorf("sandbox: remove orphan container %s: %w", id, rmErr))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

func forceRemoveContainer(rt RuntimeInfo, containerName string) error {
	if rt.Backend == BackendNone || rt.Binary == "" || containerName == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	out, err := runCLI(ctx, rt.Binary, "rm", "-f", containerName)
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	lower := strings.ToLower(msg)
	// --rm 容器在 stdin 关闭后会先一步自毁，此时“不存在”或“正在删除”均属预期幂等结束。
	if strings.Contains(lower, "no such container") ||
		strings.Contains(lower, "no container with name") ||
		strings.Contains(lower, "is already in progress") {
		return nil
	}
	if msg != "" {
		return fmt.Errorf("sandbox: rm -f %s: %s: %w", containerName, msg, err)
	}
	return fmt.Errorf("sandbox: rm -f %s: %w", containerName, err)
}

func runCLI(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = minimalContainerEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.Bytes(), err
}

func minimalContainerEnv() []string {
	keys := []string{"PATH", "SYSTEMROOT", "WINDIR", "TEMP", "TMP", "LOCALAPPDATA", "APPDATA", "HOME", "USERPROFILE", "DOCKER_HOST", "DOCKER_CONFIG", "CONTAINER_HOST"}
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func isContainerID(s string) bool {
	if len(s) > 128 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}
