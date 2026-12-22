// Command compare aggregates dev-bench G0/G1/G2/G2R/G3-R/G3 JSON reports
// and applies the spec 05 per-mechanism retention gate without masking negative or inconclusive results.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type hygieneReview struct {
	Reviewed           bool   `json:"reviewed"`
	NoRedundancy       bool   `json:"no_redundancy"`
	NoUnrelatedChanges bool   `json:"no_unrelated_changes"`
	ReusedExisting     bool   `json:"reused_existing"`
	Notes              string `json:"notes"`
}

type taskEntry struct {
	TaskID           string         `json:"task_id"`
	FirstPass        bool           `json:"first_pass"`
	FinalPass        *bool          `json:"final_pass"`
	FirstExecutionID string         `json:"first_execution_id"`
	FirstStatus      string         `json:"first_execution_status"`
	ExecutionID      string         `json:"execution_id"`
	TotalTokens      int64          `json:"total_tokens"`
	WallMs           int64          `json:"wall_ms"`
	ReworkCount      int64          `json:"rework_count"`
	ModelCallStates  []string       `json:"model_call_states"`
	ReuseToolCalls   int            `json:"reuse_tool_calls"`
	ReuseToolSuccess int            `json:"reuse_tool_success"`
	ReviewExecuted   bool           `json:"review_executed"`
	ReviewError      string         `json:"review_error"`
	HygieneReview    *hygieneReview `json:"hygiene_review"`
}

type resultDoc struct {
	Group   string      `json:"group"`
	Model   string      `json:"model"`
	Tasks   []taskEntry `json:"tasks"`
	Summary struct {
		AllModelCallsSettled bool `json:"all_model_calls_settled"`
		ReuseToolCalls       int  `json:"reuse_tool_calls"`
		ReuseToolSuccess     int  `json:"reuse_tool_success"`
		ReviewExecutedCount  int  `json:"review_executed_count"`
		ReviewFailureCount   int  `json:"review_failure_count"`
	} `json:"summary"`
}

type groupStats struct {
	Group            string
	Model            string
	Total            int
	FirstPass        int
	FinalPass        int
	MissingFirst     bool
	MissingFinal     bool
	NoRedundancy     int
	JointPass        int
	HygienePresent   bool
	AvgTokens        float64
	AvgWallMs        float64
	AvgRework        float64
	AllSettled       bool
	ReuseToolCalls   int
	ReuseToolSuccess int
	ReviewExecuted   int
	ReviewFailures   int
}

type comparison struct {
	Label      string
	Base       string
	Cand       string
	DeltaJoint int
	TokenPct   float64
	WallPct    float64
	ReworkPct  float64
	Verdict    string
}

func main() {
	dirFlag := flag.String("dir", "eval/dev-bench", "directory containing dev-bench JSON outputs")
	outFlag := flag.String("out", "eval/dev-bench/dev-summary.md", "output markdown summary path")
	flag.Parse()

	files := map[string]string{
		"G0":   "baseline-g0.json",
		"G1":   "dev-g1.json",
		"G2":   "dev-g2.json",
		"G2R":  "dev-g2r.json",
		"G3-R": "dev-g3-r.json",
		"G3":   "dev-g3.json",
	}
	loaded := map[string]groupStats{}
	for group, name := range files {
		raw, err := os.ReadFile(filepath.Join(*dirFlag, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "read %s: %v\n", name, err)
			os.Exit(1)
		}
		var doc resultDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			fmt.Fprintf(os.Stderr, "decode %s: %v\n", name, err)
			os.Exit(1)
		}
		loaded[group] = summarize(doc)
	}
	report := renderMarkdown(loaded)
	if err := os.MkdirAll(filepath.Dir(*outFlag), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*outFlag, []byte(report), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", *outFlag, err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s (%d group(s))\n", *outFlag, len(loaded))
}

// summarize 逐题做逻辑与（first_pass && no_redundancy）复算联合合格率，并独立核对调用结算、复用成功率与评审故障。
func summarize(doc resultDoc) groupStats {
	s := groupStats{
		Group:            doc.Group,
		Model:            doc.Model,
		Total:            len(doc.Tasks),
		HygienePresent:   len(doc.Tasks) > 0,
		AllSettled:       len(doc.Tasks) > 0 && doc.Summary.AllModelCallsSettled,
		ReuseToolCalls:   doc.Summary.ReuseToolCalls,
		ReuseToolSuccess: doc.Summary.ReuseToolSuccess,
		ReviewExecuted:   doc.Summary.ReviewExecutedCount,
		ReviewFailures:   doc.Summary.ReviewFailureCount,
	}
	var sumTokens, sumWall, sumRework int64
	var taskReuseCalls, taskReuseSuccess, taskReviewExec, taskReviewFail int
	for _, t := range doc.Tasks {
		missing := t.ReworkCount > 0 && (t.FirstExecutionID == "" || t.FirstExecutionID == t.ExecutionID ||
			(t.FirstStatus != "passed" && t.FirstStatus != "failed") || t.FirstPass != (t.FirstStatus == "passed"))
		s.MissingFirst = s.MissingFirst || missing
		if t.FirstPass && !missing {
			s.FirstPass++
		}
		if t.FinalPass == nil {
			s.MissingFinal = true
		} else if *t.FinalPass {
			s.FinalPass++
		}
		if len(t.ModelCallStates) == 0 {
			s.AllSettled = false
		}
		for _, st := range t.ModelCallStates {
			if st != "settled" {
				s.AllSettled = false
			}
		}
		taskReuseCalls += t.ReuseToolCalls
		taskReuseSuccess += t.ReuseToolSuccess
		if t.ReviewExecuted {
			taskReviewExec++
		}
		if t.ReviewError != "" {
			taskReviewFail++
		}
		sumTokens += t.TotalTokens
		sumWall += t.WallMs
		sumRework += t.ReworkCount
		if t.HygieneReview == nil || !t.HygieneReview.Reviewed {
			s.HygienePresent = false
			continue
		}
		noRed := t.HygieneReview.NoRedundancy && t.HygieneReview.NoUnrelatedChanges && t.HygieneReview.ReusedExisting
		if noRed {
			s.NoRedundancy++
		}
		if !missing && t.FirstPass && noRed {
			s.JointPass++
		}
	}
	s.ReuseToolCalls = max(s.ReuseToolCalls, taskReuseCalls)
	s.ReuseToolSuccess = max(s.ReuseToolSuccess, taskReuseSuccess)
	s.ReviewExecuted = max(s.ReviewExecuted, taskReviewExec)
	s.ReviewFailures = max(s.ReviewFailures, taskReviewFail)
	if s.Total > 0 {
		n := float64(s.Total)
		s.AvgTokens = float64(sumTokens) / n
		s.AvgWallMs = float64(sumWall) / n
		s.AvgRework = float64(sumRework) / n
	}
	return s
}

func comparePair(label string, base, cand groupStats) comparison {
	c := comparison{
		Label:      label,
		Base:       base.Group,
		Cand:       cand.Group,
		DeltaJoint: cand.JointPass - base.JointPass,
		TokenPct:   pctDelta(base.AvgTokens, cand.AvgTokens),
		WallPct:    pctDelta(base.AvgWallMs, cand.AvgWallMs),
		ReworkPct:  pctDelta(base.AvgRework, cand.AvgRework),
	}
	switch {
	case base.MissingFirst || cand.MissingFirst:
		c.Verdict = "证据不足（返工任务缺少首次候选的独立测试记录）"
	case !base.AllSettled || !cand.AllSettled:
		c.Verdict = "证据不足（存在未结算模型调用，Token 统计不可信）"
	case !base.HygienePresent || !cand.HygienePresent:
		c.Verdict = "证据不足（缺人工无冗余核对）"
	case cand.Group == "G2R" && (cand.ReuseToolCalls == 0 || float64(cand.ReuseToolSuccess)/float64(cand.ReuseToolCalls) < 0.8):
		c.Verdict = "证据不足（复用工具调用缺失或成功率低于 80%，无法归因）"
	case cand.Group == "G3" && (cand.ReviewFailures > 0 || cand.ReviewExecuted == 0):
		c.Verdict = "证据不足（独立评审失败或未执行，无法证明评审净收益）"
	case c.DeltaJoint >= 1 && c.TokenPct <= 35 && c.WallPct <= 40:
		c.Verdict = "保留（质量改善且成本未超限）"
	case c.DeltaJoint == 0 && (c.TokenPct <= -15 || c.ReworkPct <= -15):
		c.Verdict = "保留（质量持平且效率改善 ≥15%）"
	default:
		c.Verdict = "未满足保留条件（默认关闭或收紧阈值）"
	}
	return c
}

func pctDelta(base, cand float64) float64 {
	if base == 0 {
		if cand == 0 {
			return 0
		}
		return 100
	}
	return (cand - base) * 100 / base
}

func renderMarkdown(groups map[string]groupStats) string {
	var b strings.Builder
	b.WriteString("# 开发基准集（`eval/dev-bench/`）六组对照汇总\n\n")
	b.WriteString("> 仅限开发期调优与消融归因；物理隔离于 `eval_data/heldout/`，不替代阶段 5（`S5-04`）独立验收。\n\n")
	b.WriteString("| 组别 | 模型 | 首次通过 / 最终通过 | 无冗余 | 联合合格（逐题 AND） | 平均 Token | 平均墙钟 (ms) | 平均返工 | 复用工具成功率 | 评审执行/失败 | 调用全 settled |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | :---: | :---: | :---: |\n")
	order := []string{"G0", "G1", "G2", "G2R", "G3-R", "G3"}
	for _, g := range order {
		s, ok := groups[g]
		if !ok {
			fmt.Fprintf(&b, "| `%s` | — | 待实跑 | — | — | — | — | — | — | — | — |\n", g)
			continue
		}
		jointStr := fmt.Sprintf("%d/%d", s.JointPass, s.Total)
		first := fmt.Sprintf("%d/%d", s.FirstPass, s.Total)
		final := fmt.Sprintf("%d/%d", s.FinalPass, s.Total)
		if s.MissingFirst {
			first, jointStr = "待验证", "待验证"
		}
		if s.MissingFinal {
			final = "待验证"
		}
		noRedStr := fmt.Sprintf("%d/%d", s.NoRedundancy, s.Total)
		if !s.HygienePresent {
			jointStr = "待核对"
			noRedStr = "待核对"
		}
		reuseStr := "—"
		if s.ReuseToolCalls > 0 {
			reuseStr = fmt.Sprintf("%d/%d (%.0f%%)", s.ReuseToolSuccess, s.ReuseToolCalls, float64(s.ReuseToolSuccess)*100/float64(s.ReuseToolCalls))
		}
		reviewStr := fmt.Sprintf("%d/%d", s.ReviewExecuted, s.ReviewFailures)
		fmt.Fprintf(&b, "| `%s` | `%s` | %s / %s | %s | **%s** | %.0f | %.0f | %.2f | %s | %s | %v |\n",
			s.Group, s.Model, first, final, noRedStr, jointStr, s.AvgTokens, s.AvgWallMs, s.AvgRework, reuseStr, reviewStr, s.AllSettled)
	}

	b.WriteString("\n## 单机制净收益裁决\n\n")
	b.WriteString("| 对照 | Δ 联合合格 | Token 增幅 | 墙钟增幅 | 返工增幅 | 裁决 |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | --- |\n")
	pairs := [][3]string{
		{"知识注入（单独）", "G0", "G1"},
		{"上下文排序降权", "G0", "G2"},
		{"复用引导增量", "G2", "G2R"},
		{"知识注入增量", "G2R", "G3-R"},
		{"分级 AI 评审增量", "G3-R", "G3"},
		{"整体净收益", "G0", "G3"},
	}
	for _, p := range pairs {
		base, okB := groups[p[1]]
		cand, okC := groups[p[2]]
		if !okB || !okC {
			fmt.Fprintf(&b, "| %s（`%s vs %s`） | — | — | — | — | 待补跑 |\n", p[0], p[2], p[1])
			continue
		}
		c := comparePair(p[0], base, cand)
		fmt.Fprintf(&b, "| %s（`%s vs %s`） | %+d | %+.1f%% | %+.1f%% | %+.1f%% | %s |\n",
			c.Label, c.Cand, c.Base, c.DeltaJoint, c.TokenPct, c.WallPct, c.ReworkPct, c.Verdict)
	}
	return b.String()
}
