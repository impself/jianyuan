package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
