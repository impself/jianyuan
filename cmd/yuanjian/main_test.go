package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLockInstanceAllowsOneProcessPerDataDir(t *testing.T) {
	dir := t.TempDir()
	release, err := lockInstance(dir)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	// 同一个目录的另一种写法（大小写、尾部分隔符）仍然是同一个数据目录。
	if _, err := lockInstance(strings.ToUpper(dir) + string(filepath.Separator)); !errors.Is(err, errAlreadyRunning) {
		t.Errorf("second lock on the same data dir = %v, want errAlreadyRunning", err)
	}
	other, err := lockInstance(t.TempDir())
	if err != nil {
		t.Fatalf("another data dir must stay independent: %v", err)
	}
	other()
	release()
	again, err := lockInstance(dir)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	again()
}

func TestRotateLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), logFileName)
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	rotateLog(path)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a small log must be kept in place: %v", err)
	}
	if err := os.WriteFile(path, make([]byte, maxLogBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	rotateLog(path)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an oversized log was not rotated away: %v", err)
	}
	info, err := os.Stat(path + ".1")
	if err != nil || info.Size() != maxLogBytes+1 {
		t.Errorf("rotated log = (%v, %v), want the previous oversized log", info, err)
	}
}

func TestResolveOverridesFailFastWhenTargetIsMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-file")
	t.Setenv("YUANJIAN_NODE", missing)
	t.Setenv("YUANJIAN_RUNNER", missing)
	for name, resolve := range map[string]func() (string, error){"node": resolveNode, "runner": resolveRunner} {
		path, err := resolve()
		if err == nil || path != "" || !strings.Contains(err.Error(), "is unusable") {
			t.Errorf("resolve %s with a missing override = (%q, %v), want an error naming the unusable path", name, path, err)
		}
	}
}

func TestResolveRunnerHonoursAnExistingOverride(t *testing.T) {
	runner := filepath.Join(t.TempDir(), "index.js")
	if err := os.WriteFile(runner, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YUANJIAN_RUNNER", runner)
	if path, err := resolveRunner(); err != nil || path != runner {
		t.Fatalf("resolveRunner = (%q, %v), want (%s, nil)", path, err, runner)
	}
}
