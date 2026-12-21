package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// DefaultSemgrepImage 是容器化 Semgrep 旁路的默认镜像。
const DefaultSemgrepImage = "semgrep/semgrep:1.144.0"

// StaticSignal 是归一化后的确定性静态安全信号（供阶段 1 打分与 Hunter 简报复用）。
type StaticSignal struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	RuleID    string `json:"rule_id"`
	Severity  string `json:"severity"`
	Message   string `json:"message"`
	Source    string `json:"source"`
}

// SemgrepOptions 描述一次容器化 Semgrep 旁路扫描。
type SemgrepOptions struct {
	Enabled      bool
	ProjectID    string
	TaskID       string
	RevisionID   string
	WorkDir      string
	AllowedPaths []string
	DeniedPaths  []string
	Image        string
	Ruleset      string
	Timeout      time.Duration
	OnLogChunk   func(stream string, chunk []byte)
	Observer     ExecutionObserver
}

// SemgrepResult 返回归一化告警与跳过原因（无容器或未启用时平滑跳过）。
type SemgrepResult struct {
	Signals       []StaticSignal `json:"signals"`
	ExecutionID   string         `json:"execution_id"`
	OutputArtID   string         `json:"output_art_id"`
	SkippedReason string         `json:"skipped_reason"`
}

type semgrepPayload struct {
	Results []struct {
		CheckID string `json:"check_id"`
		Path    string `json:"path"`
		Start   struct {
			Line int `json:"line"`
		} `json:"start"`
		End struct {
			Line int `json:"line"`
		} `json:"end"`
		Extra struct {
			Severity string `json:"severity"`
			Message  string `json:"message"`
		} `json:"extra"`
	} `json:"results"`
}

// RunSemgrep 在只读断网容器内运行 Semgrep 并归一化输出为 StaticSignal。
// 未启用或无容器运行时返回 SkippedReason 而非阻断主流程（无容器时仍写入 executions blocked 留痕）。
func RunSemgrep(ctx context.Context, runner *Runner, opts SemgrepOptions) (*SemgrepResult, error) {
	if !opts.Enabled {
		return &SemgrepResult{Signals: []StaticSignal{}, SkippedReason: "semgrep_disabled"}, nil
	}
	if runner == nil {
		return &SemgrepResult{Signals: []StaticSignal{}, SkippedReason: ReasonRuntimeUnavailable}, nil
	}
	ruleset := strings.TrimSpace(opts.Ruleset)
	if !strings.HasPrefix(ruleset, containerWorkRoot+"/") || strings.ContainsAny(ruleset, "\r\n\x00") {
		return nil, fmt.Errorf("sandbox: invalid semgrep ruleset %q", ruleset)
	}
	image := cmp.Or(strings.TrimSpace(opts.Image), DefaultSemgrepImage)
	var stdout bytes.Buffer
	var truncated bool

	res, err := runner.RunIsolated(ctx, ExecSpec{
		ProjectID:    opts.ProjectID,
		TaskID:       opts.TaskID,
		RevisionID:   opts.RevisionID,
		Kind:         "semgrep",
		WorkDir:      opts.WorkDir,
		ReadOnlyWork: true,
		AllowedPaths: opts.AllowedPaths,
		DeniedPaths:  opts.DeniedPaths,
		AllowNetwork: false,
		Image:        image,
		Command:      []string{"semgrep", "scan", "--json", "--metrics=off", "--disable-version-check", "--no-git-ignore", "--config", ruleset, containerWorkRoot},
		Timeout:      opts.Timeout,
		Observer:     opts.Observer,
		OnLogChunk: func(stream string, p []byte) {
			if stream == "stdout" && !truncated {
				if len(p) > maxCapturedBytes-stdout.Len() {
					truncated = true
				} else {
					stdout.Write(p)
				}
			}
			if opts.OnLogChunk != nil {
				opts.OnLogChunk(stream, p)
			}
		},
	})
	if errors.Is(err, ErrContainerUnavailable) {
		execID := ""
		if res != nil {
			execID = res.ExecutionID
		}
		return &SemgrepResult{
			Signals:       []StaticSignal{},
			ExecutionID:   execID,
			SkippedReason: ReasonRuntimeUnavailable,
		}, nil
	}
	if err != nil {
		return nil, err
	}
	if res.Status == "timeout" || res.Status == "unknown" {
		return &SemgrepResult{
			Signals:       []StaticSignal{},
			ExecutionID:   res.ExecutionID,
			OutputArtID:   res.OutputArtID,
			SkippedReason: res.Reason,
		}, nil
	}
	if res.OutputArtID == "" {
		return nil, fmt.Errorf("sandbox: semgrep execution %s produced no log artifact", res.ExecutionID)
	}
	if res.Status != "passed" {
		return nil, fmt.Errorf("sandbox: Semgrep execution %s failed (%s); log artifact %s", res.ExecutionID, res.Reason, res.OutputArtID)
	}
	if truncated {
		return nil, fmt.Errorf("sandbox: Semgrep JSON exceeds %d bytes; log artifact %s", maxCapturedBytes, res.OutputArtID)
	}
	signals, err := ParseSemgrepJSON(stdout.Bytes())
	if err != nil {
		return nil, fmt.Errorf("sandbox: parse semgrep output (artifact %s): %w", res.OutputArtID, err)
	}
	return &SemgrepResult{
		Signals:     signals,
		ExecutionID: res.ExecutionID,
		OutputArtID: res.OutputArtID,
	}, nil
}

// ParseSemgrepJSON 解析 Semgrep JSON 输出，剥离 /workspace/ 前缀并按 (path, start_line, rule_id) 去重排序。
func ParseSemgrepJSON(raw []byte) ([]StaticSignal, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []StaticSignal{}, nil
	}
	var payload semgrepPayload
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		// Semgrep 可能向 stderr 混入提示行；仅在严格解析失败时尝试截取最外层 JSON 对象。
		start := bytes.IndexByte(trimmed, '{')
		end := bytes.LastIndexByte(trimmed, '}')
		if start < 0 || end <= start {
			return nil, err
		}
		if err2 := json.Unmarshal(trimmed[start:end+1], &payload); err2 != nil {
			return nil, err
		}
	}

	type dedupKey struct {
		path      string
		startLine int
		ruleID    string
	}
	seen := make(map[dedupKey]bool, len(payload.Results))
	signals := make([]StaticSignal, 0, len(payload.Results))
	for _, r := range payload.Results {
		rel := normalizeContainerPath(r.Path)
		if rel == "" || strings.TrimSpace(r.CheckID) == "" {
			continue
		}
		key := dedupKey{path: rel, startLine: r.Start.Line, ruleID: r.CheckID}
		if seen[key] {
			continue
		}
		seen[key] = true
		endLine := max(r.End.Line, r.Start.Line)
		signals = append(signals, StaticSignal{
			Path:      rel,
			StartLine: r.Start.Line,
			EndLine:   endLine,
			RuleID:    r.CheckID,
			Severity:  cmp.Or(strings.ToUpper(strings.TrimSpace(r.Extra.Severity)), "INFO"),
			Message:   strings.TrimSpace(r.Extra.Message),
			Source:    "semgrep",
		})
	}
	slices.SortFunc(signals, func(a, b StaticSignal) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if a.StartLine != b.StartLine {
			return a.StartLine - b.StartLine
		}
		return strings.Compare(a.RuleID, b.RuleID)
	})
	return signals, nil
}

func normalizeContainerPath(p string) string {
	p = strings.TrimSpace(filepath.ToSlash(p))
	p = strings.TrimPrefix(p, containerWorkRoot+"/")
	p = strings.TrimPrefix(p, "./")
	return p
}
