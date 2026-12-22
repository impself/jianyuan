package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var errHeldoutForbidden = errors.New("devbench: access to eval_data/heldout is strictly forbidden")

// Manifest 描述开发基准集任务清单（与独立验收集 eval_data/heldout/ 物理隔离）。
type Manifest struct {
	SchemaVersion int        `json:"schema_version"`
	Dataset       string     `json:"dataset"`
	Note          string     `json:"note"`
	FixtureDir    string     `json:"fixture_dir"`
	DockerImage   string     `json:"docker_image"`
	TestCommand   []string   `json:"test_command"`
	Tasks         []TaskSpec `json:"tasks"`
}

// TaskSpec 描述单个开发基准任务。
type TaskSpec struct {
	ID                       string   `json:"id"`
	Category                 string   `json:"category"`
	Tags                     []string `json:"tags"`
	Prompt                   string   `json:"prompt"`
	EvalTest                 string   `json:"eval_test"`
	ExpectedFiles            []string `json:"expected_files"`
	ForbiddenTouchPatterns   []string `json:"forbidden_touch_patterns,omitempty"`
	ForbiddenImportsInReport []string `json:"forbidden_imports_in_reporting,omitempty"`
}

// HygieneReview 记录人工核对候选 Diff 冗余与分层合规性的结论。
type HygieneReview struct {
	Reviewed           bool   `json:"reviewed"`
	NoRedundancy       bool   `json:"no_redundancy"`
	NoUnrelatedChanges bool   `json:"no_unrelated_changes"`
	ReusedExisting     bool   `json:"reused_existing"`
	Notes              string `json:"notes,omitempty"`
}

// TaskResult 记录单个任务走真实平台入口的完整观测结果。
type TaskResult struct {
	TaskID            string         `json:"task_id"`
	Category          string         `json:"category"`
	Tags              []string       `json:"tags"`
	ModelTaskID       string         `json:"model_task_id"`
	TaskState         string         `json:"task_state"`
	ModifiedWorktree  bool           `json:"modified_worktree"`
	ChangedFiles      []string       `json:"changed_files"`
	DiffLinesAdded    int            `json:"diff_lines_added"`
	DiffLinesRemoved  int            `json:"diff_lines_removed"`
	DiffArtifactID    string         `json:"diff_artifact_id,omitempty"`
	DiffPath          string         `json:"diff_path,omitempty"`
	EvidenceDir       string         `json:"evidence_dir,omitempty"`
	LedgerPath        string         `json:"ledger_path,omitempty"`
	ArtifactsVerified bool           `json:"artifacts_verified,omitempty"`
	ExecutionID       string         `json:"execution_id"`
	ExecutionStatus   string         `json:"execution_status"`
	RuntimeBackend    string         `json:"runtime_backend"`
	TestExitCode      *int           `json:"test_exit_code"`
	TestLogArtifactID string         `json:"test_log_artifact_id,omitempty"`
	FirstPass         bool           `json:"first_pass"`
	FinalPass         bool           `json:"final_pass"`
	AutoHygieneNotes  []string       `json:"auto_hygiene_notes"`
	HygieneReview     *HygieneReview `json:"hygiene_review,omitempty"`
	JointPass         *bool          `json:"joint_pass,omitempty"`
	ModelCallStates   []string       `json:"model_call_states"`
	InputTokens       int64          `json:"input_tokens"`
	CachedTokens      int64          `json:"cached_tokens"`
	OutputTokens      int64          `json:"output_tokens"`
	TotalTokens       int64          `json:"total_tokens"`
	EstCostUSD        float64        `json:"est_cost_usd"`
	ReworkCount       int64          `json:"rework_count"`
	ReuseToolCalls    int            `json:"reuse_tool_calls"`
	ReuseToolSuccess  int            `json:"reuse_tool_success"`
	ReuseToolBadArgs  int            `json:"reuse_tool_bad_args"`
	ReviewTier        string         `json:"review_tier,omitempty"`
	ReviewVerdict     string         `json:"review_verdict,omitempty"`
	ReviewExecuted    bool           `json:"review_executed,omitempty"`
	ReviewError       string         `json:"review_error,omitempty"`
	WallMs            int64          `json:"wall_ms"`
	Error             string         `json:"error,omitempty"`

	FirstExecutionID       string `json:"first_execution_id"`
	FirstExecutionStatus   string `json:"first_execution_status"`
	FirstTestLogArtifactID string `json:"first_test_log_artifact_id,omitempty"`
}

// Summary 记录开发基准集汇总指标（供阶段 3 消融对照）。
type Summary struct {
	TotalTasks           int      `json:"total_tasks"`
	FirstPassCount       int      `json:"first_pass_count"`
	FirstPassRate        float64  `json:"first_pass_rate"`
	FinalPassCount       int      `json:"final_pass_count"`
	FinalPassRate        float64  `json:"final_pass_rate"`
	HygieneReviewedCount int      `json:"hygiene_reviewed_count"`
	HygienePassCount     int      `json:"hygiene_pass_count"`
	HygienePassRate      *float64 `json:"hygiene_pass_rate"`
	JointPassCount       int      `json:"joint_pass_count"`
	JointPassRate        *float64 `json:"joint_pass_rate"`
	TotalInputTokens     int64    `json:"total_input_tokens"`
	TotalCachedTokens    int64    `json:"total_cached_tokens"`
	TotalOutputTokens    int64    `json:"total_output_tokens"`
	TotalTokens          int64    `json:"total_tokens"`
	AvgTotalTokens       float64  `json:"avg_total_tokens"`
	TotalEstCostUSD      float64  `json:"total_est_cost_usd"`
	AvgWallMs            float64  `json:"avg_wall_ms"`
	AvgReworkCount       float64  `json:"avg_rework_count"`
	ReuseToolCalls       int      `json:"reuse_tool_calls"`
	ReuseToolSuccess     int      `json:"reuse_tool_success"`
	ReuseToolSuccessRate *float64 `json:"reuse_tool_success_rate,omitempty"`
	ReviewExecutedCount  int      `json:"review_executed_count"`
	ReviewFailureCount   int      `json:"review_failure_count"`
	AllModelCallsSettled bool     `json:"all_model_calls_settled"`
}

// FeatureFlags 记录本轮运行开关（G0 全为 false）。
type FeatureFlags struct {
	ContextRanking  bool `json:"context_ranking"`
	KnowledgeInject bool `json:"knowledge_inject"`
	ReuseGuidance   bool `json:"reuse_guidance"`
	TieredAIReview  bool `json:"tiered_ai_review"`
	StaticGraph     bool `json:"static_graph_tools"`
}

// ResultFile 是 baseline-g0.json 的完整结构。
type ResultFile struct {
	SchemaVersion int          `json:"schema_version"`
	Dataset       string       `json:"dataset"`
	IsolationNote string       `json:"isolation_note"`
	Group         string       `json:"group"`
	Flags         FeatureFlags `json:"feature_flags"`
	Provider      string       `json:"provider"`
	BaseURL       string       `json:"base_url"`
	Model         string       `json:"model"`
	API           string       `json:"api"`
	DockerImage   string       `json:"docker_image"`
	GeneratedAt   string       `json:"generated_at"`
	Summary       Summary      `json:"summary"`
	Tasks         []TaskResult `json:"tasks"`
}

// ValidateIsolationPath 拦截任何触碰 eval_data 或 heldout 的路径。
func ValidateIsolationPath(p string) error {
	norm := strings.ToLower(strings.ReplaceAll(filepath.Clean(p), "\\", "/"))
	parts := strings.Split(norm, "/")
	for i, part := range parts {
		if part == "eval_data" || part == "heldout" {
			return fmt.Errorf("%w: %s", errHeldoutForbidden, p)
		}
		if part == "eval" && i+1 < len(parts) && parts[i+1] == "heldout" {
			return fmt.Errorf("%w: %s", errHeldoutForbidden, p)
		}
	}
	return nil
}

// LoadManifest 解析并校验开发基准清单，返回 manifest 及其所在目录。
func LoadManifest(manifestPath string) (*Manifest, string, error) {
	if err := ValidateIsolationPath(manifestPath); err != nil {
		return nil, "", err
	}
	abs, err := filepath.Abs(manifestPath)
	if err != nil {
		return nil, "", fmt.Errorf("devbench: resolve manifest path: %w", err)
	}
	if err := ValidateIsolationPath(abs); err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, "", fmt.Errorf("devbench: read manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", fmt.Errorf("devbench: parse manifest: %w", err)
	}
	if m.SchemaVersion != 1 {
		return nil, "", fmt.Errorf("devbench: unsupported schema_version %d", m.SchemaVersion)
	}
	if m.Dataset != "dev-bench" {
		return nil, "", fmt.Errorf("devbench: dataset must be dev-bench, got %q", m.Dataset)
	}
	if strings.TrimSpace(m.FixtureDir) == "" || strings.TrimSpace(m.DockerImage) == "" || len(m.TestCommand) == 0 || len(m.Tasks) == 0 {
		return nil, "", errors.New("devbench: manifest missing required fields")
	}
	baseDir := filepath.Dir(abs)
	if err := ensureInside(baseDir, m.FixtureDir); err != nil {
		return nil, "", fmt.Errorf("devbench: invalid fixture_dir: %w", err)
	}
	seen := make(map[string]bool, len(m.Tasks))
	for _, task := range m.Tasks {
		if !isSafeTaskID(task.ID) || seen[task.ID] {
			return nil, "", fmt.Errorf("devbench: invalid or duplicate task id %q", task.ID)
		}
		seen[task.ID] = true
		if strings.TrimSpace(task.Prompt) == "" {
			return nil, "", fmt.Errorf("devbench: task %s has empty prompt", task.ID)
		}
		if err := ensureInside(baseDir, task.EvalTest); err != nil {
			return nil, "", fmt.Errorf("devbench: task %s invalid eval_test: %w", task.ID, err)
		}
	}
	return &m, baseDir, nil
}

func isSafeTaskID(id string) bool {
	if id == "" {
		return false
	}
	for i := range len(id) {
		c := id[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func ensureInside(baseDir, rel string) error {
	if err := ValidateIsolationPath(rel); err != nil {
		return err
	}
	if filepath.IsAbs(rel) {
		return fmt.Errorf("path must be relative: %q", rel)
	}
	joined := filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(rel)))
	if err := ValidateIsolationPath(joined); err != nil {
		return err
	}
	got, err := filepath.Rel(baseDir, joined)
	if err != nil || got == ".." || strings.HasPrefix(got, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path escapes manifest dir: %q", rel)
	}
	return nil
}

// CheckDiffHygiene 提取候选 Diff 的客观冗余/分层/越界告警，仅供人工核对参考。
func CheckDiffHygiene(task TaskSpec, changedFiles []string, diffText string) []string {
	notes := []string{}
	for _, f := range changedFiles {
		norm := filepath.ToSlash(f)
		if len(task.ExpectedFiles) > 0 && !slices.Contains(task.ExpectedFiles, norm) {
			notes = append(notes, "unexpected_file:"+norm)
		}
	}
	var currentFile string
	for line := range strings.Lines(diffText) {
		trimmed := strings.TrimRight(line, "\r\n")
		if rest, ok := strings.CutPrefix(trimmed, "+++ b/"); ok {
			currentFile = rest
			continue
		}
		if strings.HasPrefix(trimmed, "--- ") || strings.HasPrefix(trimmed, "+++ ") || strings.HasPrefix(trimmed, "@@ ") {
			continue
		}
		if !strings.HasPrefix(trimmed, "+") && !strings.HasPrefix(trimmed, "-") {
			continue
		}
		body := trimmed[1:]
		for _, pat := range task.ForbiddenTouchPatterns {
			if strings.Contains(body, pat) {
				notes = append(notes, "touched_forbidden:"+pat)
			}
		}
		if strings.HasPrefix(trimmed, "+") && currentFile == "orders/reporting.py" && len(task.ForbiddenImportsInReport) > 0 {
			for _, mod := range task.ForbiddenImportsInReport {
				if strings.Contains(body, "import "+mod) || strings.Contains(body, "from "+mod+" ") {
					notes = append(notes, "layer_violation_import:"+mod)
				}
			}
		}
	}
	slices.Sort(notes)
	return slices.Compact(notes)
}

// HygienePassed 返回人工复核是否判为无冗余合格；未复核返回 nil。
func HygienePassed(r *HygieneReview) *bool {
	if r == nil || !r.Reviewed {
		return nil
	}
	ok := r.NoRedundancy && r.NoUnrelatedChanges && r.ReusedExisting
	return &ok
}

// ComputeSummary 汇总每题结果并计算一次通过率、无冗余率、联合合格率、平均 Token 与端到端墙钟耗时。
func ComputeSummary(results []TaskResult) Summary {
	s := Summary{
		TotalTasks:           len(results),
		AllModelCallsSettled: len(results) > 0,
	}
	var sumWall int64
	var sumRework int64
	for i := range results {
		r := &results[i]
		if r.FirstPass {
			s.FirstPassCount++
		}
		if r.FinalPass {
			s.FinalPassCount++
		}
		if h := HygienePassed(r.HygieneReview); h != nil {
			s.HygieneReviewedCount++
			if *h {
				s.HygienePassCount++
			}
			joint := r.FirstPass && *h
			r.JointPass = &joint
			if joint {
				s.JointPassCount++
			}
		} else {
			r.JointPass = nil
		}
		s.TotalInputTokens += r.InputTokens
		s.TotalCachedTokens += r.CachedTokens
		s.TotalOutputTokens += r.OutputTokens
		s.TotalTokens += r.TotalTokens
		s.TotalEstCostUSD += r.EstCostUSD
		sumWall += r.WallMs
		sumRework += r.ReworkCount
		s.ReuseToolCalls += r.ReuseToolCalls
		s.ReuseToolSuccess += r.ReuseToolSuccess
		if r.ReviewExecuted {
			s.ReviewExecutedCount++
		}
		if r.ReviewError != "" {
			s.ReviewFailureCount++
		}
		if len(r.ModelCallStates) == 0 {
			s.AllModelCallsSettled = false
		}
		for _, st := range r.ModelCallStates {
			if st != "settled" {
				s.AllModelCallsSettled = false
			}
		}
	}
	if s.ReuseToolCalls > 0 {
		rate := float64(s.ReuseToolSuccess) / float64(s.ReuseToolCalls)
		s.ReuseToolSuccessRate = &rate
	}
	if s.TotalTasks > 0 {
		n := float64(s.TotalTasks)
		s.FirstPassRate = float64(s.FirstPassCount) / n
		s.FinalPassRate = float64(s.FinalPassCount) / n
		s.AvgTotalTokens = float64(s.TotalTokens) / n
		s.AvgWallMs = float64(sumWall) / n
		s.AvgReworkCount = float64(sumRework) / n
	}
	if s.HygieneReviewedCount > 0 {
		hr := float64(s.HygienePassCount) / float64(s.HygieneReviewedCount)
		s.HygienePassRate = &hr
		if s.HygieneReviewedCount == s.TotalTasks {
			jr := float64(s.JointPassCount) / float64(s.TotalTasks)
			s.JointPassRate = &jr
		}
	}
	return s
}

func countDiffStats(diffText string) (files []string, added, removed int) {
	seen := map[string]bool{}
	for line := range strings.Lines(diffText) {
		trimmed := strings.TrimRight(line, "\r\n")
		if rest, ok := strings.CutPrefix(trimmed, "+++ b/"); ok {
			if rest != "/dev/null" && !seen[rest] {
				seen[rest] = true
				files = append(files, rest)
			}
			continue
		}
		if strings.HasPrefix(trimmed, "--- ") || strings.HasPrefix(trimmed, "+++ ") || strings.HasPrefix(trimmed, "@@ ") {
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "+"):
			added++
		case strings.HasPrefix(trimmed, "-"):
			removed++
		}
	}
	slices.Sort(files)
	return files, added, removed
}
