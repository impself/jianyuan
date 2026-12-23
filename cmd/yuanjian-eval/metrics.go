package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const (
	statusPass         = "PASS"
	statusFail         = "FAIL"
	statusInsufficient = "EVIDENCE_INSUFFICIENT"

	minSecSupport      = 20
	minSecReject       = 20
	minSecInsufficient = 5
	minRefCount        = 30
	minCodingTasks     = 12
	minInterruptCases  = 10 // 5 处关键中断点 × 2 次
)

type metricResult struct {
	Code        string  `json:"metric_code"`
	Language    string  `json:"language"`
	Numerator   int     `json:"numerator"`
	Denominator int     `json:"denominator"`
	Rate        float64 `json:"rate"`
	Threshold   string  `json:"threshold"`
	Status      string  `json:"status"` // PASS | FAIL | EVIDENCE_INSUFFICIENT
	Reason      string  `json:"reason,omitempty"`
}

// codingGroupPayload 表示单语言某实验组（G0/G1/G2/G2R/G3-R/G3）的逐题观测汇总。
type codingGroupPayload struct {
	Group string            `json:"group"`
	Tasks []codingTaskEntry `json:"tasks"`
}

type codingTaskEntry struct {
	TaskID           string `json:"task_id"`
	Tier             string `json:"tier"` // regular | legacy
	FirstPass        bool   `json:"first_pass"`
	NoRedundancy     bool   `json:"no_redundancy"`
	TotalTokens      int64  `json:"total_tokens"`
	WallMs           int64  `json:"wall_ms"`
	ReworkCount      int64  `json:"rework_count"`
	AllCallsSettled  bool   `json:"all_calls_settled"`
	RawArtifactPath  string `json:"raw_artifact_path"`
	HygieneReviewed  bool   `json:"hygiene_reviewed"`
	HasFirstEvidence bool   `json:"has_first_evidence"`
}

type refVerdict struct {
	RequiredFormalOK bool     `json:"required_formal_ok"`
	VerifiedRefs     []string `json:"verified_refs"`
	SubmittedRefs    []string `json:"submitted_refs"`
}

// evalReport 是最终输出的审计复算报告（同时支持 JSON 与 Markdown）。
type evalReport struct {
	AppSHA256   string            `json:"app_sha256"`
	EvalDir     string            `json:"eval_dir"`
	OverallPass bool              `json:"overall_pass"`
	Metrics     []metricResult    `json:"metrics"`
	GroupDeltas []groupComparison `json:"group_deltas,omitempty"`
}

type groupComparison struct {
	Language   string  `json:"language"`
	Label      string  `json:"label"`
	Base       string  `json:"base"`
	Cand       string  `json:"cand"`
	BaseJoint  string  `json:"base_joint"`
	CandJoint  string  `json:"cand_joint"`
	DeltaJoint int     `json:"delta_joint"`
	TokenPct   float64 `json:"token_pct"`
	WallPct    float64 `json:"wall_pct"`
	ReworkPct  float64 `json:"rework_pct"`
	Status     string  `json:"status"`
	Reason     string  `json:"reason"`
}

// computeSecurityMetrics 按规格 05 严格复算 M01/M02/M03：主评取人工干预前系统盲复核输出。
func computeSecurityMetrics(lang string, cases []evalCaseRecord, obs map[string]evalObsRecord, verifyFiles bool) []metricResult {
	var (
		supGold, rejGold, insufGold int
		m01Num, m01Den              int
		m02Num                      int
		missingArt                  int
		refRequired, refSubmitted   = map[string]bool{}, map[string]bool{}
		refVerified                 = map[string]bool{}
		formalRefAllOK              = true
	)
	for _, c := range cases {
		o, hasObs := obs[c.CaseID]
		if c.Category == "security" {
			switch strings.ToLower(strings.TrimSpace(c.GoldLabel)) {
			case "support":
				supGold++
			case "reject":
				rejGold++
			case "insufficient":
				insufGold++
			}
			if !hasObs || (verifyFiles && !artifactExists(o.RawArtifactPath)) {
				missingArt++
				continue
			}
			gold := strings.ToLower(strings.TrimSpace(c.GoldLabel))
			pred := strings.ToLower(strings.TrimSpace(o.SystemVerdict))
			if gold == "support" || gold == "reject" {
				m01Den++
				if pred == gold {
					m01Num++
				}
			}
			if gold == "reject" && pred == "support" {
				m02Num++
			}
		} else if c.Category == "ref" {
			for _, r := range c.RequiredRefs {
				if t := strings.TrimSpace(r); t != "" {
					refRequired[t] = true
				}
			}
			if !hasObs || (verifyFiles && !artifactExists(o.RawArtifactPath)) {
				missingArt++
				continue
			}
			var rv refVerdict
			if err := json.Unmarshal([]byte(o.SystemVerdict), &rv); err == nil {
				if !rv.RequiredFormalOK {
					formalRefAllOK = false
				}
				for _, r := range rv.SubmittedRefs {
					if t := strings.TrimSpace(r); t != "" {
						refSubmitted[t] = true
					}
				}
				for _, r := range rv.VerifiedRefs {
					if t := strings.TrimSpace(r); t != "" {
						refVerified[t] = true
					}
				}
			} else if strings.EqualFold(o.SystemVerdict, "verified") {
				for _, r := range c.RequiredRefs {
					refSubmitted[r] = true
					refVerified[r] = true
				}
			}
		}
	}

	// M01
	m01 := metricResult{Code: "M01", Language: lang, Numerator: m01Num, Denominator: m01Den, Threshold: ">= 90%"}
	switch {
	case missingArt > 0:
		m01.Status, m01.Reason = statusInsufficient, fmt.Sprintf("缺失 %d 份原始观测证据文件", missingArt)
	case supGold < minSecSupport || rejGold < minSecReject || insufGold < minSecInsufficient:
		m01.Status = statusInsufficient
		m01.Reason = fmt.Sprintf("样本不足（support=%d/%d, reject=%d/%d, insufficient=%d/%d）", supGold, minSecSupport, rejGold, minSecReject, insufGold, minSecInsufficient)
	case m01Den == 0:
		m01.Status, m01.Reason = statusInsufficient, "分母为 0"
	default:
		m01.Rate = float64(m01Num) / float64(m01Den)
		if m01.Rate >= 0.90 {
			m01.Status = statusPass
		} else {
			m01.Status = statusFail
		}
	}

	// M02
	m02 := metricResult{Code: "M02", Language: lang, Numerator: m02Num, Denominator: rejGold, Threshold: "<= 5%"}
	switch {
	case missingArt > 0:
		m02.Status, m02.Reason = statusInsufficient, fmt.Sprintf("缺失 %d 份原始观测证据文件", missingArt)
	case rejGold < minSecReject:
		m02.Status, m02.Reason = statusInsufficient, fmt.Sprintf("排除样本不足（%d/%d）", rejGold, minSecReject)
	case rejGold == 0:
		m02.Status, m02.Reason = statusInsufficient, "分母为 0"
	default:
		m02.Rate = float64(m02Num) / float64(rejGold)
		if m02.Rate <= 0.05 {
			m02.Status = statusPass
		} else {
			m02.Status = statusFail
		}
	}

	// M03：分母为 (应核引用 ∪ 实际提交引用) 去重集合。
	union := map[string]bool{}
	for r := range refRequired {
		union[r] = true
	}
	for r := range refSubmitted {
		union[r] = true
	}
	m03Den := len(union)
	m03Num := 0
	for r := range union {
		if refVerified[r] {
			m03Num++
		}
	}
	m03 := metricResult{Code: "M03", Language: lang, Numerator: m03Num, Denominator: m03Den, Threshold: ">= 98% (正式必要 100%)"}
	switch {
	case missingArt > 0:
		m03.Status, m03.Reason = statusInsufficient, fmt.Sprintf("缺失 %d 份原始引用证据文件", missingArt)
	case m03Den < minRefCount:
		m03.Status, m03.Reason = statusInsufficient, fmt.Sprintf("去重引用不足（%d/%d）", m03Den, minRefCount)
	case m03Den == 0:
		m03.Status, m03.Reason = statusInsufficient, "分母为 0"
	default:
		m03.Rate = float64(m03Num) / float64(m03Den)
		if m03.Rate >= 0.98 && formalRefAllOK {
			m03.Status = statusPass
		} else {
			m03.Status = statusFail
			if !formalRefAllOK {
				m03.Reason = "存在正式收录条目必要引用未核实"
			}
		}
	}
	return []metricResult{m01, m02, m03}
}

// computeCodingM04 逐题做逻辑与（first_pass && no_redundancy）复算联合合格率，杜绝分项掩盖失败。
func computeCodingM04(lang string, groups []codingGroupPayload, verifyFiles bool) (metricResult, []groupComparison) {
	byGroup := map[string]groupStats{}
	for _, g := range groups {
		byGroup[g.Group] = summarizeCodingGroup(g, verifyFiles)
	}
	g0, hasG0 := byGroup["G0"]
	g3, hasG3 := byGroup["G3"]

	var deltas []groupComparison
	pairs := [][3]string{
		{"知识注入（单独）", "G0", "G1"},
		{"上下文排序降权", "G0", "G2"},
		{"复用引导增量", "G2", "G2R"},
		{"知识注入增量", "G2R", "G3-R"},
		{"分级 AI 评审增量", "G3-R", "G3"},
		{"整体净收益", "G0", "G3"},
	}
	for _, p := range pairs {
		b, okB := byGroup[p[1]]
		c, okC := byGroup[p[2]]
		if !okB || !okC {
			continue
		}
		deltas = append(deltas, compareGroupPair(lang, p[0], b, c))
	}

	m := metricResult{
		Code:      "M04",
		Language:  lang,
		Threshold: "联合>=G0且>=90% + 支配优势 + Token<=+35%/墙钟<=+40%",
	}
	if !hasG0 || !hasG3 {
		m.Status, m.Reason = statusInsufficient, "缺少 G0 或 G3 实验组数据"
		return m, deltas
	}
	m.Numerator = g3.jointPass
	m.Denominator = g3.total
	switch {
	case g0.missingEvidence || g3.missingEvidence:
		m.Status, m.Reason = statusInsufficient, "存在未结算调用、缺首次候选证据、缺人工无冗余核对或缺失日志原件"
	case g3.total < minCodingTasks || g0.total < minCodingTasks:
		m.Status, m.Reason = statusInsufficient, fmt.Sprintf("编码任务样本不足（G0=%d, G3=%d, 要求>=%d）", g0.total, g3.total, minCodingTasks)
	case g3.total == 0:
		m.Status, m.Reason = statusInsufficient, "分母为 0"
	default:
		m.Rate = float64(g3.jointPass) / float64(g3.total)
		tokenPct := pctDelta(g0.avgTokens, g3.avgTokens)
		wallPct := pctDelta(g0.avgWall, g3.avgWall)
		reworkPct := pctDelta(g0.avgRework, g3.avgRework)
		deltaJoint := g3.jointPass - g0.jointPass
		dominance := deltaJoint >= 1 || (deltaJoint == 0 && (tokenPct <= -15 || reworkPct <= -15))
		costOK := tokenPct <= 35 && wallPct <= 40
		if g3.jointPass >= g0.jointPass && m.Rate >= 0.90 && dominance && costOK {
			m.Status = statusPass
		} else {
			m.Status = statusFail
			m.Reason = fmt.Sprintf("G3 联合=%d/%d(%.2f%%), G0=%d/%d, 支配优势=%v, Token=%+.1f%%, 墙钟=%+.1f%%, 返工=%+.1f%%",
				g3.jointPass, g3.total, m.Rate*100, g0.jointPass, g0.total, dominance, tokenPct, wallPct, reworkPct)
		}
	}
	return m, deltas
}

type groupStats struct {
	group           string
	total           int
	firstPass       int
	noRedundancy    int
	jointPass       int
	avgTokens       float64
	avgWall         float64
	avgRework       float64
	missingEvidence bool
}

func summarizeCodingGroup(g codingGroupPayload, verifyFiles bool) groupStats {
	s := groupStats{group: g.Group, total: len(g.Tasks)}
	var sumTok, sumWall, sumRework int64
	for _, t := range g.Tasks {
		if !t.AllCallsSettled || !t.HygieneReviewed || !t.HasFirstEvidence {
			s.missingEvidence = true
		}
		if verifyFiles && !artifactExists(t.RawArtifactPath) {
			s.missingEvidence = true
		}
		if t.FirstPass {
			s.firstPass++
		}
		if t.NoRedundancy {
			s.noRedundancy++
		}
		// 严格逐题逻辑与（严禁拿 firstPass/total 与 noRedundancy/total 掩盖交集不足）。
		if t.FirstPass && t.NoRedundancy {
			s.jointPass++
		}
		sumTok += t.TotalTokens
		sumWall += t.WallMs
		sumRework += t.ReworkCount
	}
	if s.total > 0 {
		n := float64(s.total)
		s.avgTokens = float64(sumTok) / n
		s.avgWall = float64(sumWall) / n
		s.avgRework = float64(sumRework) / n
	}
	return s
}

func compareGroupPair(lang, label string, base, cand groupStats) groupComparison {
	c := groupComparison{
		Language:   lang,
		Label:      label,
		Base:       base.group,
		Cand:       cand.group,
		BaseJoint:  fmt.Sprintf("%d/%d", base.jointPass, base.total),
		CandJoint:  fmt.Sprintf("%d/%d", cand.jointPass, cand.total),
		DeltaJoint: cand.jointPass - base.jointPass,
		TokenPct:   pctDelta(base.avgTokens, cand.avgTokens),
		WallPct:    pctDelta(base.avgWall, cand.avgWall),
		ReworkPct:  pctDelta(base.avgRework, cand.avgRework),
	}
	switch {
	case base.missingEvidence || cand.missingEvidence || base.total == 0 || cand.total == 0:
		c.Status, c.Reason = statusInsufficient, "证据不足（存在未结算/缺首次证据/缺人工无冗余核对/缺日志）"
	case c.DeltaJoint >= 1 && c.TokenPct <= 35 && c.WallPct <= 40:
		c.Status, c.Reason = statusPass, "保留（质量改善且成本未超限）"
	case c.DeltaJoint == 0 && (c.TokenPct <= -15 || c.ReworkPct <= -15):
		c.Status, c.Reason = statusPass, "保留（质量持平且效率改善>=15%）"
	default:
		c.Status, c.Reason = statusFail, "未满足保留条件（默认关闭）"
	}
	return c
}

func computeSimpleRateMetric(code, lang, category string, minCases int, threshold float64, cases []evalCaseRecord, obs map[string]evalObsRecord, verifyFiles bool) metricResult {
	m := metricResult{Code: code, Language: lang, Threshold: fmt.Sprintf("= %.0f%%", threshold*100)}
	missing := 0
	for _, c := range cases {
		if c.Category != category {
			continue
		}
		m.Denominator++
		o, ok := obs[c.CaseID]
		if !ok || (verifyFiles && !artifactExists(o.RawArtifactPath)) {
			missing++
			continue
		}
		if strings.EqualFold(strings.TrimSpace(o.SystemVerdict), "pass") && o.ExitCode == 0 {
			m.Numerator++
		}
	}
	switch {
	case missing > 0:
		m.Status, m.Reason = statusInsufficient, fmt.Sprintf("缺失 %d 份原始执行证据", missing)
	case m.Denominator < minCases:
		m.Status, m.Reason = statusInsufficient, fmt.Sprintf("用例不足（%d/%d）", m.Denominator, minCases)
	case m.Denominator == 0:
		m.Status, m.Reason = statusInsufficient, "分母为 0"
	default:
		m.Rate = float64(m.Numerator) / float64(m.Denominator)
		if m.Rate >= threshold {
			m.Status = statusPass
		} else {
			m.Status = statusFail
		}
	}
	return m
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

func artifactExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() > 0
}

func renderEvalMarkdown(rep evalReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Yuanjian 离线独立评测报告\n\n")
	fmt.Fprintf(&b, "- **候选包 SHA-256**：`%s`\n", rep.AppSHA256)
	fmt.Fprintf(&b, "- **评测目录**：`%s`\n", rep.EvalDir)
	fmt.Fprintf(&b, "- **总评结论**：`%v`\n\n", rep.OverallPass)
	b.WriteString("## 指标复算结果（M01–M06）\n\n")
	b.WriteString("| 指标 | 语言组 | 分子 / 分母 | 比率 | 门槛 | 状态 | 说明 |\n")
	b.WriteString("| --- | --- | ---: | ---: | --- | --- | --- |\n")
	for _, m := range rep.Metrics {
		rate := "—"
		if m.Denominator > 0 {
			rate = fmt.Sprintf("%.2f%%", m.Rate*100)
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | %d / %d | %s | %s | `%s` | %s |\n",
			m.Code, m.Language, m.Numerator, m.Denominator, rate, m.Threshold, m.Status, m.Reason)
	}
	if len(rep.GroupDeltas) > 0 {
		b.WriteString("\n## Coding 六组增量对照\n\n")
		b.WriteString("| 语言 | 对照 | 基线联合 | 候选联合 | Δ | Token | 墙钟 | 返工 | 状态 | 说明 |\n")
		b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- | --- |\n")
		for _, g := range rep.GroupDeltas {
			fmt.Fprintf(&b, "| `%s` | %s（`%s vs %s`） | %s | %s | %+d | %+.1f%% | %+.1f%% | %+.1f%% | `%s` | %s |\n",
				g.Language, g.Label, g.Cand, g.Base, g.BaseJoint, g.CandJoint, g.DeltaJoint, g.TokenPct, g.WallPct, g.ReworkPct, g.Status, g.Reason)
		}
	}
	return b.String()
}
