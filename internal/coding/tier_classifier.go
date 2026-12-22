package coding

import (
	"path"
	"regexp"
	"strings"

	"yuanjian/internal/gitws"
)

// ReviewTier 表示 Highest-Tier-Wins 短路判定结果。
type ReviewTier string

const (
	Tier1 ReviewTier = "tier1"
	Tier2 ReviewTier = "tier2"
	Tier3 ReviewTier = "tier3"
)

// CheckSummary 记录确定性检查（编译/测试/Lint）的真实执行结果。
type CheckSummary struct {
	Executed    bool   `json:"executed"`
	Passed      bool   `json:"passed"`
	NoContainer bool   `json:"no_container"`
	LogText     string `json:"log_text,omitempty"`
}

// SecurityRiskTrigger 记录命中的高风险改动触发器。
type SecurityRiskTrigger struct {
	Category string `json:"category"` // auth | crypto | payment | sql | cmd_exec | memory_unsafe
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Reason   string `json:"reason"`
}

// RiskPathPolicy 允许调用方覆盖默认高风险关键词规则。
type RiskPathPolicy struct {
	ExtraHighRiskPatterns []string
}

// DiffStats 是排除生成文件、锁文件、空白与纯注释后的有效改动统计。
type DiffStats struct {
	EffectiveLines   int                   `json:"effective_lines"`
	SourceFiles      int                   `json:"source_files"`
	TouchesPublicAPI bool                  `json:"touches_public_api"`
	HasNewFile       bool                  `json:"has_new_file"`
	HighRiskTriggers []SecurityRiskTrigger `json:"high_risk_triggers"`
}

var (
	publicGoPattern     = regexp.MustCompile(`^(func\s+(\([^)]+\)\s*)?[A-Z]\w*\(|type\s+[A-Z]\w*\b)`)
	publicPyPattern     = regexp.MustCompile(`^(def\s+[A-Za-z]\w*\(|class\s+[A-Za-z]\w*\b)`)
	publicExportPattern = regexp.MustCompile(`^(export\s+(default\s+)?(function|class|const|let|interface|type)\b|public\s+)`)

	riskCategories = []struct {
		category string
		pattern  *regexp.Regexp
	}{
		{"auth", regexp.MustCompile(`(?i)\b(auth|jwt|oauth|login|session|token|password|permission|rbac)\b`)},
		{"crypto", regexp.MustCompile(`(?i)\b(crypto|encrypt|decrypt|hmac|aes|rsa|ecdsa|tls|x509|sha1|md5)\b`)},
		{"payment", regexp.MustCompile(`(?i)\b(payment|billing|charge|refund|invoice|wallet|balance)\b`)},
		{"sql", regexp.MustCompile(`(?i)\b(sql|queryraw|select\s+.+\s+from|insert\s+into|delete\s+from|update\s+.+\s+set)\b`)},
		{"cmd_exec", regexp.MustCompile(`(?i)\b(exec\.command|os\.system|subprocess|popen|eval\(|exec\(|shell=true)\b`)},
		{"memory_unsafe", regexp.MustCompile(`(?i)\b(malloc|calloc|realloc|free|memcpy|memmove|strcpy|strcat|sprintf|gets|unsafe\.pointer)\b`)},
	}
)

// CountEffectiveLines 统计有效代码增删行数、源码文件数、公共签名变动与高风险触发器。
func CountEffectiveLines(files []gitws.FileDiff, policy RiskPathPolicy) DiffStats {
	stats := DiffStats{HighRiskTriggers: []SecurityRiskTrigger{}}
	seenRisk := map[string]bool{}
	addRisk := func(cat, filePath string, line int, reason string) {
		key := cat + "\x00" + filePath
		if seenRisk[key] {
			return
		}
		seenRisk[key] = true
		stats.HighRiskTriggers = append(stats.HighRiskTriggers, SecurityRiskTrigger{
			Category: cat, Path: filePath, Line: line, Reason: reason,
		})
	}

	for _, f := range files {
		if isGeneratedOrLockFile(f.Path) {
			continue
		}
		stats.SourceFiles++
		if f.NewFile {
			stats.HasNewFile = true
		}
		for _, rc := range riskCategories {
			if rc.pattern.MatchString(f.Path) {
				addRisk(rc.category, f.Path, 0, "file path matches "+rc.category+" risk rule")
			}
		}
		for _, extra := range policy.ExtraHighRiskPatterns {
			if extra != "" && strings.Contains(strings.ToLower(f.Path), strings.ToLower(extra)) {
				addRisk("auth", f.Path, 0, "file path matches custom risk rule: "+extra)
			}
		}
		for _, h := range f.Hunks {
			lineNum := h.NewStart
			for _, rawLine := range strings.Split(h.Body, "\n") {
				if rawLine == "" || rawLine[0] == '@' || rawLine[0] == '\\' {
					continue
				}
				prefix := rawLine[0]
				if prefix != '+' && prefix != '-' {
					lineNum++
					continue
				}
				content := strings.TrimSpace(rawLine[1:])
				if prefix == '+' {
					lineNum++
				}
				if isTrivialOrCommentLine(content) {
					continue
				}
				stats.EffectiveLines++
				if isPublicSignatureLine(f.Path, content) {
					stats.TouchesPublicAPI = true
				}
				for _, rc := range riskCategories {
					if rc.pattern.MatchString(content) {
						addRisk(rc.category, f.Path, max(lineNum-1, 1), "changed line matches "+rc.category+" risk rule")
					}
				}
			}
		}
	}
	return stats
}

// ClassifyReviewTier 按 Highest-Tier-Wins 自高向低短路判定评审档位（Tier3 -> Tier2 -> Tier1）。
// 确定性检查未运行（如无容器）或未通过时，严格禁止进入 Tier1 自动免评审路径。
func ClassifyReviewTier(files []gitws.FileDiff, checks CheckSummary, taskKind string, policy RiskPathPolicy) (ReviewTier, []string, DiffStats) {
	stats := CountEffectiveLines(files, policy)
	var reasons []string

	// 第 1 判：Tier 3 完整独立评审
	if len(stats.HighRiskTriggers) > 0 {
		reasons = append(reasons, "high_risk_trigger")
	}
	if taskKind == "repair" {
		reasons = append(reasons, "security_repair_task")
	}
	if stats.EffectiveLines > 200 {
		reasons = append(reasons, "effective_lines_over_200")
	}
	if stats.SourceFiles >= 4 {
		reasons = append(reasons, "source_files_ge_4")
	}
	if len(reasons) > 0 {
		return Tier3, reasons, stats
	}

	// 第 2 判：Tier 2 轻量评审
	if stats.TouchesPublicAPI {
		reasons = append(reasons, "public_signature_changed")
	}
	if stats.HasNewFile {
		reasons = append(reasons, "new_file_added")
	}
	if stats.SourceFiles >= 2 {
		reasons = append(reasons, "source_files_ge_2")
	}
	if stats.EffectiveLines > 30 {
		reasons = append(reasons, "effective_lines_over_30")
	}
	if checks.NoContainer || !checks.Executed {
		reasons = append(reasons, "deterministic_checks_not_run")
	} else if !checks.Passed {
		reasons = append(reasons, "deterministic_checks_failed")
	}
	if len(reasons) > 0 {
		return Tier2, reasons, stats
	}

	// 兜底：Tier 1（仅确定性检查已真实执行且全绿）
	return Tier1, []string{"small_verified_change"}, stats
}

func isGeneratedOrLockFile(filePath string) bool {
	norm := strings.ToLower(strings.ReplaceAll(filePath, "\\", "/"))
	base := path.Base(norm)
	if base == "go.sum" || base == "package-lock.json" || base == "yarn.lock" || base == "pnpm-lock.yaml" {
		return true
	}
	if strings.HasSuffix(base, ".pb.go") || strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".min.css") {
		return true
	}
	return strings.HasPrefix(norm, "dist/") || strings.Contains(norm, "/dist/") ||
		strings.HasPrefix(norm, "node_modules/") || strings.Contains(norm, "/node_modules/")
}

func isTrivialOrCommentLine(trimmed string) bool {
	return trimmed == "" ||
		strings.HasPrefix(trimmed, "//") ||
		strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, "/*") ||
		strings.HasPrefix(trimmed, "*") ||
		strings.HasPrefix(trimmed, "*/") ||
		strings.HasPrefix(trimmed, "--")
}

func isPublicSignatureLine(filePath, trimmed string) bool {
	switch strings.ToLower(path.Ext(filePath)) {
	case ".go":
		return publicGoPattern.MatchString(trimmed)
	case ".py":
		return publicPyPattern.MatchString(trimmed)
	default:
		return publicExportPattern.MatchString(trimmed)
	}
}
