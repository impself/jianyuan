package app

import (
	"context"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/audit"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/store"
)

// AuditService 向桌面端暴露安全审计流水线控制与查询接口（S4-02 起逐步扩展 S4-04/S4-06）。
type AuditService struct {
	db     *store.DB
	runner *sandbox.Runner
}

func NewAuditService(db *store.DB, runner *sandbox.Runner) *AuditService {
	return &AuditService{db: db, runner: runner}
}

func (s *AuditService) PreviewAudit(ctx context.Context, req audit.AuditPlanRequest) (*audit.AuditPreview, error) {
	return audit.PreviewAudit(ctx, s.db, req, analyzer.AnalyzeOpts{
		EnableSemgrep:  req.EnableSemgrep,
		SandboxRunner:  s.runner,
		SemgrepRuleset: req.SemgrepRuleset,
	})
}

func (s *AuditService) StartStage01(ctx context.Context, req audit.AuditPlanRequest) (*audit.AuditStartResult, error) {
	return audit.StartStage01(ctx, s.db, req, analyzer.AnalyzeOpts{
		EnableSemgrep:  req.EnableSemgrep,
		SandboxRunner:  s.runner,
		SemgrepRuleset: req.SemgrepRuleset,
	})
}

func (s *AuditService) ListAuditTasks(ctx context.Context, projectID string) ([]audit.AuditTaskSummary, error) {
	return audit.ListAuditTasks(ctx, s.db, projectID)
}

func (s *AuditService) ListWorkItems(ctx context.Context, taskID string) ([]audit.WorkItemView, error) {
	return audit.ListWorkItems(ctx, s.db, taskID)
}

func (s *AuditService) ListFindings(ctx context.Context, projectID, revisionID, disposition string) ([]audit.FindingItemView, error) {
	return audit.ListFindings(ctx, s.db, projectID, revisionID, disposition)
}

func (s *AuditService) SummarizeCoverage(ctx context.Context, projectID, taskID, revisionID string) (*audit.CoverageSummary, error) {
	return audit.SummarizeCoverage(ctx, s.db, projectID, taskID, revisionID)
}

func (s *AuditService) DecideDisposition(ctx context.Context, req audit.DispositionRequest) error {
	return audit.DecideDisposition(ctx, s.db, req)
}

func (s *AuditService) RecordHumanBlindDecision(ctx context.Context, projectID, occurrenceID, actor, decision, reason string) error {
	return audit.RecordHumanBlindDecision(ctx, s.db, projectID, occurrenceID, actor, decision, reason)
}

func (s *AuditService) CreateRepairTicket(ctx context.Context, projectID, occurrenceID, patchArtID, actor string) (*audit.RepairTicket, error) {
	return audit.CreateRepairTicket(ctx, s.db, projectID, occurrenceID, patchArtID, actor)
}
