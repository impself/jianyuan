package app

import (
	"context"
	"sync"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/audit"
	"yuanjian/internal/gitws"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

// AuditRuntime 汇总安全审计六阶段流水线所需的共享运行时依赖。
type AuditRuntime struct {
	GitManager *gitws.Manager
	Scheduler  *scanflow.Scheduler
	Proxy      *modelproxy.Proxy
	Vault      *secrets.Vault
	DataDir    string
	NodePath   string
	RunnerPath string
}

type activeAuditRun struct {
	cancel context.CancelFunc
	paused bool
	reason string
}

// AuditService 向桌面端暴露安全审计流水线控制、盲复核详情、补丁判据与问题处置接口。
type AuditService struct {
	db     *store.DB
	runner *sandbox.Runner
	rt     AuditRuntime

	mu     sync.Mutex
	active map[string]*activeAuditRun
	closed bool
	wg     sync.WaitGroup
}

func NewAuditService(db *store.DB, runner *sandbox.Runner, rt AuditRuntime) *AuditService {
	return &AuditService{
		db:     db,
		runner: runner,
		rt:     rt,
		active: map[string]*activeAuditRun{},
	}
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

func (s *AuditService) ListActiveRepairs(ctx context.Context, projectID string) ([]audit.FindingItemView, error) {
	return audit.ListActiveRepairs(ctx, s.db, projectID)
}

func (s *AuditService) SummarizeCoverage(ctx context.Context, projectID, taskID, revisionID string) (*audit.CoverageSummary, error) {
	return audit.SummarizeCoverage(ctx, s.db, projectID, taskID, revisionID)
}

func (s *AuditService) GetBlindReviewDetail(ctx context.Context, projectID, occurrenceID string) (*audit.BlindReviewDetail, error) {
	return audit.GetBlindReviewDetail(ctx, s.db, projectID, occurrenceID)
}

func (s *AuditService) RunPatchProof(ctx context.Context, spec audit.PatchProofSpec) (*audit.PatchProofResult, error) {
	return audit.RunPatchProof(ctx, s.db, s.runner, spec)
}

func (s *AuditService) ConfirmFinding(ctx context.Context, projectID, occurrenceID, actor, reason string) error {
	return audit.DecideDisposition(ctx, s.db, audit.DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "confirmed", Actor: actor, Reason: reason,
	})
}

func (s *AuditService) ExcludeFinding(ctx context.Context, projectID, occurrenceID, actor, reason string) error {
	return audit.DecideDisposition(ctx, s.db, audit.DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "excluded", Actor: actor, Reason: reason,
	})
}

func (s *AuditService) RestrictedCloseFinding(ctx context.Context, projectID, occurrenceID, actor, reason string) error {
	return audit.DecideDisposition(ctx, s.db, audit.DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "restricted_closed", Actor: actor, Reason: reason,
	})
}

func (s *AuditService) ReopenFinding(ctx context.Context, projectID, occurrenceID, actor, reason string) error {
	return audit.DecideDisposition(ctx, s.db, audit.DispositionRequest{
		ProjectID: projectID, OccurrenceID: occurrenceID, Target: "pending", Actor: actor, Reason: reason, AllowHumanReopen: true,
	})
}

func (s *AuditService) RecordHumanBlindDecision(ctx context.Context, projectID, occurrenceID, actor, decision, reason string) error {
	return audit.RecordHumanBlindDecision(ctx, s.db, projectID, occurrenceID, actor, decision, reason)
}

func (s *AuditService) CreateRepairTicket(ctx context.Context, projectID, occurrenceID, patchArtID, actor string) (*audit.RepairTicket, error) {
	return audit.CreateRepairTicket(ctx, s.db, s.rt.GitManager, projectID, occurrenceID, patchArtID, actor)
}

func (s *AuditService) SubmitRepairForVerification(ctx context.Context, projectID, occurrenceID, actor, reason string) error {
	return audit.SubmitRepairForVerification(ctx, s.db, projectID, occurrenceID, actor, reason)
}

func (s *AuditService) AcceptRepair(ctx context.Context, projectID, occurrenceID, actor, reason string) error {
	return audit.AcceptRepair(ctx, s.db, projectID, occurrenceID, actor, reason)
}

func (s *AuditService) ListUnknownModelCalls(ctx context.Context, projectID string) ([]audit.UnknownModelCallView, error) {
	return audit.ListUnknownModelCalls(ctx, s.db, projectID)
}

func (s *AuditService) ResolveUnknownCall(ctx context.Context, projectID, callID, decision, actor, reason string) error {
	return audit.ResolveUnknownCall(ctx, s.db, projectID, callID, decision, actor, reason)
}
