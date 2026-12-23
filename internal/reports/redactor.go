package reports

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"yuanjian/internal/audit"
)

// RedactionPolicy 控制报告导出前的脱敏策略。
type RedactionPolicy struct {
	MaskLocalPaths         bool     `json:"mask_local_paths"`
	MaskCodeSnippets       bool     `json:"mask_code_snippets"`
	MaskSensitiveIDs       bool     `json:"mask_sensitive_ids"`
	RestrictedPathPrefixes []string `json:"restricted_path_prefixes,omitempty"`
	ExtraPatterns          []string `json:"extra_patterns,omitempty"`
}

// DefaultRedactionPolicy 默认屏蔽本机绝对路径与常见密钥/本地身份标识。
func DefaultRedactionPolicy() RedactionPolicy {
	return RedactionPolicy{
		MaskLocalPaths:   true,
		MaskCodeSnippets: false,
		MaskSensitiveIDs: true,
	}
}

func (p RedactionPolicy) isActive() bool {
	return p.MaskLocalPaths || p.MaskCodeSnippets || p.MaskSensitiveIDs || len(p.ExtraPatterns) > 0
}

// RedactionPreview 返回脱敏统计与预览文本（不修改原始冻结 Manifest）。
type RedactionPreview struct {
	ReportID            string `json:"report_id"`
	Version             int    `json:"version"`
	LocalPathsMasked    int    `json:"local_paths_masked"`
	SnippetsMasked      int    `json:"snippets_masked"`
	SecretsMasked       int    `json:"secrets_masked"`
	ExtraPatternsMasked int    `json:"extra_patterns_masked"`
	SampleBefore        string `json:"sample_before,omitempty"`
	SampleAfter         string `json:"sample_after,omitempty"`
	PreviewText         string `json:"preview_text"`
}

var (
	winAbsPathRE   = regexp.MustCompile(`[A-Za-z]:\\(?:[^\s"'<>|:*?\r\n\\]+\\)*[^\s"'<>|:*?\r\n\\]*`)
	winSlashPathRE = regexp.MustCompile(`[A-Za-z]:/(?:[^\s"'<>|:*?\r\n/]+/)*[^\s"'<>|:*?\r\n/]*`)
	posixHomeRE    = regexp.MustCompile(`/(?:Users|home)/[^\s"'<>|:*?\r\n/]+(?:/[^\s"'<>|:*?\r\n/]+)*`)
	secretTokenRE  = regexp.MustCompile(`\b(?:sk|pk|ghp|gho|glpat|xoxb|xoxp|AKIA)[-_A-Za-z0-9]{12,}\b`)
	bearerRE       = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._\-]{16,}`)
	emailRE        = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
)

type redactorState struct {
	policy        RedactionPolicy
	rootBack      string
	rootSlash     string
	rootClean     string
	stats         RedactionPreview
	extraLiterals []string
}

// ApplyRedaction 深拷贝冻结 Manifest 并执行脱敏，返回脱敏副本与命中统计预览。
func ApplyRedaction(src ReportManifest, policy RedactionPolicy) (ReportManifest, RedactionPreview) {
	out := cloneManifest(src)
	st := &redactorState{
		policy: policy,
		stats: RedactionPreview{
			ReportID: src.ReportID,
			Version:  src.Version,
		},
	}
	if root := strings.TrimSpace(src.ProjectRoot); root != "" {
		clean := filepath.Clean(root)
		st.rootClean = clean
		st.rootBack = strings.TrimRight(strings.ReplaceAll(clean, "/", `\`), `\`)
		st.rootSlash = strings.TrimRight(filepath.ToSlash(clean), "/")
	}
	for _, lit := range policy.ExtraPatterns {
		if t := strings.TrimSpace(lit); t != "" {
			st.extraLiterals = append(st.extraLiterals, t)
		}
	}

	// 记录一个简短样本用于弹窗对比展示。
	if src.ProjectRoot != "" && st.stats.SampleBefore == "" {
		st.stats.SampleBefore = src.ProjectRoot
		st.stats.SampleAfter = st.redactString(src.ProjectRoot)
	}

	if policy.MaskLocalPaths {
		out.ProjectRoot = ""
	}
	out.ProjectName = st.redactString(out.ProjectName)
	out.PublishedBy = st.redactActor(out.PublishedBy)
	out.ZeroFormalNote = st.redactString(out.ZeroFormalNote)

	for i := range out.FormalFindings {
		st.redactFinding(&out.FormalFindings[i])
	}
	for i := range out.PendingItems {
		st.redactFinding(&out.PendingItems[i])
	}
	for i := range out.Coverage.Dimensions {
		for j := range out.Coverage.Dimensions[i].GapReasons {
			out.Coverage.Dimensions[i].GapReasons[j] = st.redactString(out.Coverage.Dimensions[i].GapReasons[j])
		}
	}
	for i := range out.Coverage.Limitations {
		out.Coverage.Limitations[i] = st.redactString(out.Coverage.Limitations[i])
	}

	if st.stats.SampleBefore == "" && len(src.FormalFindings) > 0 && src.FormalFindings[0].CodeSnippet != "" {
		st.stats.SampleBefore = truncateRunes(src.FormalFindings[0].CodeSnippet, 220)
		st.stats.SampleAfter = truncateRunes(out.FormalFindings[0].CodeSnippet, 220)
	}
	st.stats.PreviewText = buildPreviewSummary(out, st.stats)
	return out, st.stats
}

// PreviewRedaction 基于冻结报告生成脱敏预览摘要（零副作用、零模型调用）。
func PreviewRedaction(src ReportManifest, policy RedactionPolicy) RedactionPreview {
	_, preview := ApplyRedaction(src, policy)
	return preview
}

func (st *redactorState) redactFinding(f *ReportFinding) {
	f.Title = st.redactString(f.Title)
	f.FilePath = st.redactPath(f.FilePath)
	f.SymbolRef = st.redactString(f.SymbolRef)
	f.Preconditions = st.redactString(f.Preconditions)
	f.BusinessContext = st.redactString(f.BusinessContext)
	f.Reachability = st.redactString(f.Reachability)
	f.BusinessImpact = st.redactString(f.BusinessImpact)
	f.SourceExpr = st.redactString(f.SourceExpr)
	f.SinkExpr = st.redactString(f.SinkExpr)
	f.ExploitIdea = st.redactString(f.ExploitIdea)
	f.Reasoning = st.redactString(f.Reasoning)
	f.VerifyNote = st.redactString(f.VerifyNote)
	f.PendingReason = st.redactString(f.PendingReason)

	for i := range f.Trace {
		f.Trace[i] = st.redactString(f.Trace[i])
	}
	for i := range f.AnalysisSteps {
		f.AnalysisSteps[i] = st.redactString(f.AnalysisSteps[i])
	}
	if st.shouldMaskSnippet(f.FilePath) {
		if f.CodeSnippet != "" {
			st.stats.SnippetsMasked++
			f.CodeSnippet = "[已按脱敏策略隐藏受限源码片段]"
		}
	} else {
		f.CodeSnippet = st.redactString(f.CodeSnippet)
	}
	for i := range f.Reviews {
		r := &f.Reviews[i]
		for j := range r.SupportingRefs {
			r.SupportingRefs[j] = st.redactString(r.SupportingRefs[j])
		}
		for j := range r.CounterEvidence {
			r.CounterEvidence[j] = st.redactString(r.CounterEvidence[j])
		}
		for j := range r.MissingInfo {
			r.MissingInfo[j] = st.redactString(r.MissingInfo[j])
		}
		for j := range r.Obligations {
			r.Obligations[j].Note = st.redactString(r.Obligations[j].Note)
			for k := range r.Obligations[j].CodeRefs {
				r.Obligations[j].CodeRefs[k] = st.redactString(r.Obligations[j].CodeRefs[k])
			}
		}
		r.ReachabilityCheck = st.redactString(r.ReachabilityCheck)
		r.BusinessImpactCheck = st.redactString(r.BusinessImpactCheck)
		r.AnalysisProcess = st.redactString(r.AnalysisProcess)
	}
	for i := range f.Executions {
		f.Executions[i].Reason = st.redactString(f.Executions[i].Reason)
		f.Executions[i].LogSnippet = st.redactString(f.Executions[i].LogSnippet)
	}
}

func (st *redactorState) shouldMaskSnippet(relPath string) bool {
	if !st.policy.MaskCodeSnippets && len(st.policy.RestrictedPathPrefixes) == 0 {
		return false
	}
	if len(st.policy.RestrictedPathPrefixes) == 0 {
		return st.policy.MaskCodeSnippets
	}
	norm := strings.ReplaceAll(strings.TrimPrefix(strings.TrimSpace(relPath), "./"), "\\", "/")
	for _, rawPrefix := range st.policy.RestrictedPathPrefixes {
		p := strings.Trim(strings.ReplaceAll(strings.TrimSpace(rawPrefix), "\\", "/"), "/")
		if p == "" {
			continue
		}
		if norm == p || strings.HasPrefix(norm, p+"/") {
			return true
		}
	}
	return st.policy.MaskCodeSnippets
}

func (st *redactorState) redactActor(actor string) string {
	s := st.redactString(actor)
	if st.policy.MaskSensitiveIDs && s != "" && s != "local-operator" {
		st.stats.SecretsMasked++
		return "[已脱敏操作者]"
	}
	return s
}

func (st *redactorState) redactPath(p string) string {
	if !st.policy.MaskLocalPaths {
		return st.redactExtrasAndSecrets(p)
	}
	s := st.redactString(p)
	return strings.ReplaceAll(s, "\\", "/")
}

func (st *redactorState) redactString(s string) string {
	if s == "" {
		return s
	}
	out := s
	if st.policy.MaskLocalPaths {
		out = st.replaceRootPrefix(out)
		out = winAbsPathRE.ReplaceAllStringFunc(out, func(match string) string {
			st.stats.LocalPathsMasked++
			return "<redacted-path>"
		})
		out = winSlashPathRE.ReplaceAllStringFunc(out, func(match string) string {
			st.stats.LocalPathsMasked++
			return "<redacted-path>"
		})
		out = posixHomeRE.ReplaceAllStringFunc(out, func(match string) string {
			st.stats.LocalPathsMasked++
			return "<redacted-path>"
		})
	}
	return st.redactExtrasAndSecrets(out)
}

func (st *redactorState) replaceRootPrefix(s string) string {
	out := s
	for _, prefix := range []string{st.rootBack, st.rootSlash} {
		if prefix == "" {
			continue
		}
		// 大小写不敏感替换工作区根目录前缀，将其还原为相对路径。
		lowerPrefix := strings.ToLower(prefix)
		for {
			idx := strings.Index(strings.ToLower(out), lowerPrefix)
			if idx < 0 {
				break
			}
			end := idx + len(prefix)
			rest := out[end:]
			if strings.HasPrefix(rest, `\`) || strings.HasPrefix(rest, "/") {
				out = out[:idx] + rest[1:]
			} else if rest == "" || strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "\n") || strings.HasPrefix(rest, "\r") || strings.HasPrefix(rest, "\t") {
				out = out[:idx] + "." + rest
			} else {
				out = out[:idx] + "<workspace>" + rest
			}
			st.stats.LocalPathsMasked++
		}
	}
	return out
}

func (st *redactorState) redactExtrasAndSecrets(s string) string {
	out := s
	for _, lit := range st.extraLiterals {
		if cnt := strings.Count(out, lit); cnt > 0 {
			st.stats.ExtraPatternsMasked += cnt
			out = strings.ReplaceAll(out, lit, "[已脱敏]")
		}
	}
	if st.policy.MaskSensitiveIDs {
		out = bearerRE.ReplaceAllStringFunc(out, func(string) string {
			st.stats.SecretsMasked++
			return "Bearer ••••••"
		})
		out = secretTokenRE.ReplaceAllStringFunc(out, func(match string) string {
			st.stats.SecretsMasked++
			return match[:4] + "••••••"
		})
		out = emailRE.ReplaceAllStringFunc(out, func(string) string {
			st.stats.SecretsMasked++
			return "[已脱敏邮箱]"
		})
	}
	return out
}

func cloneManifest(src ReportManifest) ReportManifest {
	dst := src
	dst.FormalFindings = make([]ReportFinding, len(src.FormalFindings))
	for i, f := range src.FormalFindings {
		dst.FormalFindings[i] = cloneFinding(f)
	}
	dst.PendingItems = make([]ReportFinding, len(src.PendingItems))
	for i, f := range src.PendingItems {
		dst.PendingItems[i] = cloneFinding(f)
	}
	dst.Coverage = src.Coverage
	if len(src.Coverage.Dimensions) > 0 {
		dims := make([]audit.CoverageDimension, len(src.Coverage.Dimensions))
		for i, d := range src.Coverage.Dimensions {
			d.GapReasons = slices.Clone(d.GapReasons)
			dims[i] = d
		}
		dst.Coverage.Dimensions = dims
	}
	dst.Coverage.Limitations = slices.Clone(src.Coverage.Limitations)
	dst.EvidenceArtifactIDs = slices.Clone(src.EvidenceArtifactIDs)
	return dst
}

func cloneFinding(f ReportFinding) ReportFinding {
	cp := f
	cp.Trace = slices.Clone(f.Trace)
	cp.AnalysisSteps = slices.Clone(f.AnalysisSteps)
	if len(f.Reviews) > 0 {
		cp.Reviews = make([]ReportReviewSummary, len(f.Reviews))
		for i, r := range f.Reviews {
			r.SupportingRefs = slices.Clone(r.SupportingRefs)
			r.CounterEvidence = slices.Clone(r.CounterEvidence)
			r.MissingInfo = slices.Clone(r.MissingInfo)
			if len(r.Obligations) > 0 {
				obs := make([]audit.ProofObligation, len(r.Obligations))
				for j, ob := range r.Obligations {
					ob.CodeRefs = slices.Clone(ob.CodeRefs)
					obs[j] = ob
				}
				r.Obligations = obs
			}
			cp.Reviews[i] = r
		}
	}
	cp.Executions = slices.Clone(f.Executions)
	return cp
}

func buildPreviewSummary(m ReportManifest, st RedactionPreview) string {
	var b strings.Builder
	fmt.Fprintf(&b, "报告 v%d · 正式收录 %d 条 · 待核查 %d 条 · 已排除 %d 条（不进正文）\n",
		m.Version, len(m.FormalFindings), len(m.PendingItems), m.ExcludedCount)
	fmt.Fprintf(&b, "脱敏命中：本机路径 %d 处 · 源码片段 %d 段 · 敏感标识/密钥 %d 处 · 自定义词 %d 处\n",
		st.LocalPathsMasked, st.SnippetsMasked, st.SecretsMasked, st.ExtraPatternsMasked)
	if m.ZeroFormalNote != "" {
		b.WriteString("声明：" + m.ZeroFormalNote + "\n")
	}
	if st.SampleBefore != "" {
		fmt.Fprintf(&b, "样本对比：%s  →  %s\n", st.SampleBefore, st.SampleAfter)
	}
	return b.String()
}
