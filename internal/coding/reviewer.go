package coding

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/gitws"
	"yuanjian/internal/store"
)

// MaxReworkRounds 是 request_changes 自动退回编码 Agent 的上限轮数。
const MaxReworkRounds = 2

// DuplicationFinding 记录分级评审发现的重复实现。
type DuplicationFinding struct {
	Path           string `json:"path"`
	Hunk           int    `json:"hunk"`
	ExistingSymbol string `json:"existing_symbol"`
	Reason         string `json:"reason"`
}

// ArchitectureViolation 记录分层或架构规则越界。
type ArchitectureViolation struct {
	Path   string `json:"path"`
	RuleID string `json:"rule_id"`
	Reason string `json:"reason"`
}

// LeftoverDeadCode 记录替换后仍未清理的遗留死代码。
type LeftoverDeadCode struct {
	Path   string `json:"path"`
	Symbol string `json:"symbol"`
	Reason string `json:"reason"`
}

// ReviewReport 对应规格 01 第 4.2 节统一输出结构。
type ReviewReport struct {
	Tier                   string                  `json:"tier"` // none | lightweight | full
	ClassifiedTier         ReviewTier              `json:"classified_tier"`
	Verdict                string                  `json:"verdict"` // approve | warn | request_changes
	SessionID              string                  `json:"session_id,omitempty"`
	ModelName              string                  `json:"model_name,omitempty"`
	Heterogeneous          bool                    `json:"heterogeneous,omitempty"`
	Reasons                []string                `json:"reasons"`
	Stats                  DiffStats               `json:"stats"`
	ArtifactID             string                  `json:"artifact_id,omitempty"`
	ShouldStopRework       bool                    `json:"should_stop_rework,omitempty"`
	DuplicationFindings    []DuplicationFinding    `json:"duplication_findings"`
	ArchitectureViolations []ArchitectureViolation `json:"architecture_violations"`
	LeftoverDeadCode       []LeftoverDeadCode      `json:"leftover_dead_code"`
	SecurityRiskTriggers   []SecurityRiskTrigger   `json:"security_risk_triggers"`
}

// ReviewPromptRequest 是传给独立只读 reviewer 会话的最小输入包。
type ReviewPromptRequest struct {
	SessionID           string
	Tier                ReviewTier
	PreferHeterogeneous bool
	Diff                []gitws.FileDiff
	Checks              CheckSummary
	L2Rules             []KnowledgeSnippet
}

// ReviewRunnerFunc 执行一次全新只读评审会话并返回符合 ReviewReport 结构的 JSON 字符串。
type ReviewRunnerFunc func(ctx context.Context, req ReviewPromptRequest) (rawJSON, modelName string, heterogeneous bool, err error)

// ReviewRequest 驱动一次合入前分级把关。
type ReviewRequest struct {
	DB                *store.DB
	DataDir           string
	ProjectID         string
	RevisionID        string
	TaskKind          string
	CodingSessionID   string
	CurrentRetryCount int
	ForceManual       bool
	Flags             FeatureFlags
	Policy            RiskPathPolicy
	Files             []gitws.FileDiff
	Checks            CheckSummary
	L2Rules           []KnowledgeSnippet
	RunModel          ReviewRunnerFunc
}

// ExtractReviewJSON 剥离 Markdown 代码块并截取首个平衡 JSON 对象，降低模型附带说明导致的解析失败。
func ExtractReviewJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if start := strings.Index(trimmed, "```"); start >= 0 {
		rest := trimmed[start+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		if end := strings.Index(rest, "```"); end >= 0 {
			trimmed = strings.TrimSpace(rest[:end])
		}
	}
	objStart := strings.IndexByte(trimmed, '{')
	if objStart < 0 {
		return trimmed
	}
	depth := 0
	inString := false
	escaped := false
	for i := objStart; i < len(trimmed); i++ {
		ch := trimmed[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return trimmed[objStart : i+1]
			}
		}
	}
	if end := strings.LastIndexByte(trimmed, '}'); end > objStart {
		return trimmed[objStart : end+1]
	}
	return trimmed
}

// RunGradedReview 按 Highest-Tier-Wins 短路判定评审档位，必要时创建全新只读 reviewer 会话并归档 Artifact。
func RunGradedReview(ctx context.Context, req ReviewRequest) (*ReviewReport, error) {
	if req.DB == nil {
		return nil, errors.New("coding: db is required")
	}
	tier, reasons, stats := ClassifyReviewTier(req.Files, req.Checks, req.TaskKind, req.Policy)
	report := &ReviewReport{
		Tier:                   "none",
		ClassifiedTier:         tier,
		Verdict:                "approve",
		Reasons:                reasons,
		Stats:                  stats,
		DuplicationFindings:    []DuplicationFinding{},
		ArchitectureViolations: []ArchitectureViolation{},
		LeftoverDeadCode:       []LeftoverDeadCode{},
		SecurityRiskTriggers:   stats.HighRiskTriggers,
	}

	needAI := (tier == Tier2 || tier == Tier3) && req.Flags.EnableAIReview
	if req.ForceManual {
		needAI = true
	}
	if !needAI {
		return report, nil
	}
	if req.RunModel == nil {
		return nil, errors.New("coding: reviewer runner is required for tier2/tier3 review")
	}

	reviewerSessionID := ulid.Make().String()
	if reviewerSessionID == req.CodingSessionID {
		return nil, errors.New("coding: reviewer session must be distinct from coding session")
	}
	piPath := filepath.Join(req.DataDir, "sessions", reviewerSessionID, "pi-session.jsonl")
	if err := req.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		return req.DB.CreateSession(ctx, tx, &store.Session{
			SessionID:     reviewerSessionID,
			ProjectID:     req.ProjectID,
			RevisionID:    req.RevisionID,
			Mode:          "coding",
			Role:          "reviewer",
			PISessionPath: piPath,
		})
	}); err != nil {
		return nil, fmt.Errorf("coding: create reviewer session: %w", err)
	}

	effectiveTier := tier
	if effectiveTier == Tier1 {
		effectiveTier = Tier2
	}
	rawJSON, modelName, heterogeneous, err := req.RunModel(ctx, ReviewPromptRequest{
		SessionID:           reviewerSessionID,
		Tier:                effectiveTier,
		PreferHeterogeneous: effectiveTier == Tier3,
		Diff:                req.Files,
		Checks:              req.Checks,
		L2Rules:             req.L2Rules,
	})
	if err != nil {
		return nil, fmt.Errorf("coding: execute reviewer: %w", err)
	}

	var parsed struct {
		Verdict                string                  `json:"verdict"`
		DuplicationFindings    []DuplicationFinding    `json:"duplication_findings"`
		ArchitectureViolations []ArchitectureViolation `json:"architecture_violations"`
		LeftoverDeadCode       []LeftoverDeadCode      `json:"leftover_dead_code"`
		SecurityRiskTriggers   []SecurityRiskTrigger   `json:"security_risk_triggers"`
	}
	if err := json.Unmarshal([]byte(ExtractReviewJSON(rawJSON)), &parsed); err != nil {
		return nil, fmt.Errorf("coding: decode reviewer report: %w", err)
	}
	switch parsed.Verdict {
	case "approve", "warn", "request_changes":
	default:
		return nil, fmt.Errorf("coding: invalid reviewer verdict %q", parsed.Verdict)
	}

	report.Tier = map[ReviewTier]string{Tier2: "lightweight", Tier3: "full"}[effectiveTier]
	report.Verdict = parsed.Verdict
	report.SessionID = reviewerSessionID
	report.ModelName = modelName
	report.Heterogeneous = heterogeneous
	if len(parsed.DuplicationFindings) > 0 {
		report.DuplicationFindings = parsed.DuplicationFindings
	}
	if len(parsed.ArchitectureViolations) > 0 {
		report.ArchitectureViolations = parsed.ArchitectureViolations
	}
	if len(parsed.LeftoverDeadCode) > 0 {
		report.LeftoverDeadCode = parsed.LeftoverDeadCode
	}
	if len(parsed.SecurityRiskTriggers) > 0 {
		report.SecurityRiskTriggers = append(report.SecurityRiskTriggers, parsed.SecurityRiskTriggers...)
	}
	if report.Verdict == "request_changes" && req.CurrentRetryCount >= MaxReworkRounds {
		report.ShouldStopRework = true
	}

	encoded, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	art, err := req.DB.PutArtifact(ctx, req.ProjectID, "review", encoded, false)
	if err != nil {
		return nil, fmt.Errorf("coding: archive review report: %w", err)
	}
	report.ArtifactID = art.ArtifactID
	return report, nil
}
