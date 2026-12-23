package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/audit"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/piworker"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/secrets"
)

const (
	auditHunterTimeout   = 5 * time.Minute
	auditVerifierTimeout = 3 * time.Minute
)

// AuditPipelineRequest 启动或续跑完整六阶段安全审计（阶段 0–1 静态 → 阶段 2 ScanFlow 8 并发 Hunter →
// 阶段 3 独立盲复核 Verifier → 阶段 4 可选容器补丁判据 → 阶段 5 机制记忆与变体循环）。
type AuditPipelineRequest struct {
	Plan            audit.AuditPlanRequest          `json:"plan"`
	Model           ModelConfig                     `json:"model"`
	VerifierModel   *ModelConfig                    `json:"verifier_model,omitempty"`
	RunPatchProof   bool                            `json:"run_patch_proof,omitempty"`
	PoCImage        string                          `json:"poc_image,omitempty"`
	PatchProofSpecs map[string]audit.PatchProofSpec `json:"patch_proof_specs,omitempty"`
}

func (s *AuditService) validateModel(model ModelConfig) (*url.URL, error) {
	if s.rt.Proxy == nil || s.rt.Vault == nil {
		return nil, errors.New("app: model proxy or vault is unavailable")
	}
	if strings.TrimSpace(s.rt.NodePath) == "" || strings.TrimSpace(s.rt.RunnerPath) == "" {
		return nil, errors.New("app: pi-runner runtime is not configured")
	}
	base, err := model.endpoint()
	if err != nil {
		return nil, err
	}
	providers, err := s.rt.Vault.Providers()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(providers, model.Provider) {
		return nil, fmt.Errorf("%w: configure a key for %q in settings", secrets.ErrSecretNotFound, model.Provider)
	}
	return base, nil
}

// StartFullAudit 同步完成阶段 0–1 初始化并在后台异步跑通阶段 2–5；缺 Revision 返回 audit.ErrNoRevision 以便前端引导。
func (s *AuditService) StartFullAudit(ctx context.Context, req AuditPipelineRequest) (*audit.AuditStartResult, error) {
	if s.rt.Scheduler == nil {
		return nil, errors.New("app: scanflow scheduler is unavailable")
	}
	hunterBase, err := s.validateModel(req.Model)
	if err != nil {
		return nil, err
	}
	verifierModel := req.Model
	verifierBase := hunterBase
	if req.VerifierModel != nil {
		verifierBase, err = s.validateModel(*req.VerifierModel)
		if err != nil {
			return nil, err
		}
		verifierModel = *req.VerifierModel
	}
	if _, wildcard := req.PatchProofSpecs["*"]; wildcard {
		return nil, errors.New("app: wildcard '*' patch_proof_specs is forbidden; bind each spec to a specific occurrence_id")
	}
	startRes, err := audit.StartStage01(ctx, s.db, req.Plan, analyzer.AnalyzeOpts{
		EnableSemgrep:  req.Plan.EnableSemgrep,
		SandboxRunner:  s.runner,
		SemgrepRuleset: req.Plan.SemgrepRuleset,
	})
	if err != nil {
		return nil, err
	}
	startFields := map[string]any{
		"run_patch_proof": req.RunPatchProof,
		"poc_image":       req.PoCImage,
	}
	if req.VerifierModel != nil {
		startFields["verifier_model"] = *req.VerifierModel
	}
	if err := s.saveTaskConfigFields(ctx, startRes.TaskID, startFields); err != nil {
		return nil, err
	}
	if len(req.PatchProofSpecs) > 0 {
		if err := s.saveTaskPatchProofSpecs(ctx, startRes.TaskID, req.PatchProofSpecs); err != nil {
			return nil, err
		}
	}
	if err := s.launchAuditStages(ctx, startRes.TaskID, req.Plan.ProjectID, startRes.RevisionID, req.Model, hunterBase, verifierModel, verifierBase, req.RunPatchProof, req.PoCImage, req.PatchProofSpecs); err != nil {
		return nil, err
	}
	return startRes, nil
}

// ResumeAudit 续跑 paused、queued 或 partial 状态的六阶段审计任务（跳过已完成工作项、已完成轮次与已完成种子，并恢复/合并持久化阶段 4 验证材料）。
func (s *AuditService) ResumeAudit(ctx context.Context, taskID string, model ModelConfig, verifierModel *ModelConfig, runPatchProof bool, pocImage string, patchProofSpecs map[string]audit.PatchProofSpec) error {
	if s.rt.Scheduler == nil {
		return errors.New("app: scanflow scheduler is unavailable")
	}
	if _, wildcard := patchProofSpecs["*"]; wildcard {
		return errors.New("app: wildcard '*' patch_proof_specs is forbidden; bind each spec to a specific occurrence_id")
	}
	task, err := s.db.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task.SessionID != nil {
		return errors.New("app: chat task cannot be resumed as formal audit pipeline")
	}
	if task.State != "paused" && task.State != "queued" && task.State != "partial" {
		return fmt.Errorf("app: audit task %s in state %s cannot resume", taskID, task.State)
	}
	hunterBase, err := s.validateModel(model)
	if err != nil {
		return err
	}
	savedVerifier := s.readTaskVerifierModel(ctx, taskID)
	effectiveVerifier := verifierModel
	if effectiveVerifier == nil {
		effectiveVerifier = savedVerifier
	}
	vModel, vBase := model, hunterBase
	if effectiveVerifier != nil {
		vBase, err = s.validateModel(*effectiveVerifier)
		if err != nil {
			return err
		}
		vModel = *effectiveVerifier
	}
	if verifierModel != nil {
		if err := s.saveTaskConfigFields(ctx, taskID, map[string]any{"verifier_model": *verifierModel}); err != nil {
			return err
		}
	}
	savedRunProof, savedImage := s.readTaskRunOptions(ctx, taskID)
	effectiveRunProof := runPatchProof || savedRunProof
	effectiveImage := cmp.Or(strings.TrimSpace(pocImage), savedImage)
	if runPatchProof != savedRunProof || (pocImage != "" && pocImage != savedImage) {
		if err := s.saveTaskConfigFields(ctx, taskID, map[string]any{
			"run_patch_proof": effectiveRunProof,
			"poc_image":       effectiveImage,
		}); err != nil {
			return err
		}
	}
	mergedSpecs := s.readTaskPatchProofSpecs(ctx, taskID)
	if len(patchProofSpecs) > 0 {
		if mergedSpecs == nil {
			mergedSpecs = map[string]audit.PatchProofSpec{}
		}
		for k, v := range patchProofSpecs {
			mergedSpecs[k] = v
		}
		if err := s.saveTaskPatchProofSpecs(ctx, taskID, mergedSpecs); err != nil {
			return err
		}
	}
	return s.launchAuditStages(ctx, taskID, task.ProjectID, task.RevisionID, model, hunterBase, vModel, vBase, effectiveRunProof, effectiveImage, mergedSpecs)
}

// PauseAudit 请求优雅暂停正在运行的六阶段审计任务并保留全部已完成检查点。
func (s *AuditService) PauseAudit(ctx context.Context, taskID, reason string) error {
	if s.rt.Scheduler == nil {
		return errors.New("app: scanflow scheduler is unavailable")
	}
	s.mu.Lock()
	run, ok := s.active[taskID]
	if ok {
		run.paused = true
		run.reason = cmp.Or(strings.TrimSpace(reason), "user_paused")
		run.cancel()
	}
	s.mu.Unlock()
	return s.rt.Scheduler.Pause(ctx, taskID, reason)
}

// CancelAudit 取消正在运行或排队中的六阶段审计任务。
func (s *AuditService) CancelAudit(ctx context.Context, taskID string) error {
	if s.rt.Scheduler == nil {
		return errors.New("app: scanflow scheduler is unavailable")
	}
	s.mu.Lock()
	run, ok := s.active[taskID]
	s.mu.Unlock()
	if ok {
		run.cancel()
	}
	return s.rt.Scheduler.Cancel(ctx, taskID)
}

// Close 在桌面应用退出时优雅暂停（而非取消）全部在途审计编排并等待后台 goroutine 退出，确保重启后可续跑。
//
//wails:ignore
func (s *AuditService) Close() {
	s.mu.Lock()
	s.closed = true
	ids := make([]string, 0, len(s.active))
	for id, run := range s.active {
		run.paused = true
		run.reason = "app_closed"
		run.cancel()
		ids = append(ids, id)
	}
	s.mu.Unlock()
	if s.rt.Scheduler != nil {
		for _, id := range ids {
			if err := s.rt.Scheduler.Pause(context.Background(), id, "app_closed"); err != nil {
				log.Printf("app: pause audit task %s on close failed: %v", id, err)
			}
		}
	}
	s.wg.Wait()
}

func (s *AuditService) launchAuditStages(
	ctx context.Context,
	taskID, projectID, revisionID string,
	hunterModel ModelConfig, hunterBase *url.URL,
	verifierModel ModelConfig, verifierBase *url.URL,
	runPatchProof bool, pocImage string,
	patchSpecs map[string]audit.PatchProofSpec,
) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("app: audit service is closed")
	}
	if _, exists := s.active[taskID]; exists {
		s.mu.Unlock()
		return fmt.Errorf("app: audit task %s is already running", taskID)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	entry := &activeAuditRun{cancel: cancel}
	s.active[taskID] = entry
	s.mu.Unlock()

	// 在返回给前端或调用方之前同步置为 running，消除 ResumeAudit 后立刻读到旧 partial/paused 状态的时序竞态。
	if err := s.rt.Scheduler.MarkTaskRunning(ctx, taskID); err != nil {
		cancel()
		s.mu.Lock()
		delete(s.active, taskID)
		s.mu.Unlock()
		return err
	}

	s.wg.Go(func() {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("app: PANIC in audit task %s: %v\n%s", taskID, rec, debug.Stack())
				if fErr := s.db.WriteTx(context.Background(), func(tx *sql.Tx) error {
					_, uErr := tx.ExecContext(context.Background(),
						`UPDATE tasks SET state = 'failed', pause_reason = 'internal_panic', updated_at = ?, ended_at = ?
						 WHERE task_id = ? AND state NOT IN ('completed','cancelled','failed')`,
						time.Now().UTC().UnixMilli(), time.Now().UTC().UnixMilli(), taskID)
					return uErr
				}); fErr != nil {
					log.Printf("app: mark panicked audit task %s failed: %v", taskID, fErr)
				}
			}
			cancel()
			s.mu.Lock()
			delete(s.active, taskID)
			s.mu.Unlock()
		}()
		s.runFullAuditStages(runCtx, entry, taskID, projectID, revisionID, hunterModel, hunterBase, verifierModel, verifierBase, runPatchProof, pocImage, patchSpecs)
	})
	return nil
}

func (s *AuditService) runFullAuditStages(
	ctx context.Context,
	entry *activeAuditRun,
	taskID, projectID, revisionID string,
	hunterModel ModelConfig, hunterBase *url.URL,
	verifierModel ModelConfig, verifierBase *url.URL,
	runPatchProof bool, pocImage string,
	patchSpecs map[string]audit.PatchProofSpec,
) {
	var partialReasons []string
	hunterFn := func(hctx context.Context, inv audit.HunterInvocation) ([]audit.CandidateFinding, error) {
		return s.spawnAuditHunter(hctx, taskID, inv, hunterModel, hunterBase)
	}
	verifierToolFn := func(vctx context.Context, pkg audit.BlindReviewPackage, round int, sessionID string, callTool audit.HunterToolExec) (audit.VerifierVerdict, string, error) {
		return s.spawnAuditVerifier(vctx, taskID, projectID, pkg, round, sessionID, callTool, verifierModel, verifierBase)
	}
	runPendingBlindReviews := func() bool {
		e1Occs, err := s.listUnreviewedE1Occurrences(ctx, taskID)
		if err != nil {
			partialReasons = append(partialReasons, "stage3_query:"+err.Error())
			return true
		}
		if len(e1Occs) == 0 {
			return true
		}
		if err := s.rt.Scheduler.SetTaskStage(ctx, taskID, "stage3"); err != nil {
			log.Printf("app: audit task %s set stage3: %v", taskID, err)
		}
		for _, occID := range e1Occs {
			if ctx.Err() != nil {
				s.handleAuditInterrupt(taskID, entry)
				return false
			}
			_, vErr := audit.RunBlindReview(ctx, s.db, audit.BlindReviewRequest{
				OccurrenceID: occID, DataDir: s.rt.DataDir,
				HunterModel: hunterModel.Model, VerifierModel: verifierModel.Model,
				MaxRounds: 1, RunVerifierWithTools: verifierToolFn,
			})
			if vErr != nil {
				if reason := scanflow.IsLimitReachedError(vErr); reason != "" {
					_ = s.rt.Scheduler.Pause(context.Background(), taskID, reason)
					return false
				}
				log.Printf("app: audit task %s blind review %s failed: %v", taskID, occID, vErr)
				partialReasons = append(partialReasons, "stage3:"+vErr.Error())
			}
		}
		return !s.shouldStopAfterStage(taskID, ctx, entry)
	}

	// 阶段 2–3（A 档优先分层流水线）：先完成 A 档高危狩猎并立即触发盲复核，再执行 B/C 档狩猎与剩余复核，
	// 避免低优档位耗尽预算饿死高危候选验证。
	l4Memories, lErr := audit.LoadActiveL4Memories(ctx, s.db, projectID, 10)
	if lErr != nil {
		log.Printf("app: audit task %s load active L4 memories failed: %v", taskID, lErr)
	}
	runHunterItem := func(wctx context.Context, tid string, item scanflow.WorkItem) error {
		_, runErr := audit.RunHunter(wctx, s.db, s.rt.DataDir, projectID, revisionID, tid, item, l4Memories, hunterFn)
		return runErr
	}
	if err := s.rt.Scheduler.RunWorkItemsByTiers(ctx, taskID, []string{"A"}, runHunterItem); err != nil {
		log.Printf("app: audit task %s stage2(tier A) finished with error: %v", taskID, err)
		partialReasons = append(partialReasons, "stage2_a:"+err.Error())
	}
	if s.shouldStopAfterStage(taskID, ctx, entry) {
		return
	}
	if !runPendingBlindReviews() {
		return
	}
	if err := s.rt.Scheduler.RunWorkItemsByTiers(ctx, taskID, []string{"B", "C"}, runHunterItem); err != nil {
		log.Printf("app: audit task %s stage2(tier B/C) finished with error: %v", taskID, err)
		partialReasons = append(partialReasons, "stage2_bc:"+err.Error())
	}
	if s.shouldStopAfterStage(taskID, ctx, entry) {
		return
	}
	if err := s.rt.Scheduler.SetTaskStage(ctx, taskID, "stage3"); err != nil {
		log.Printf("app: audit task %s set stage3: %v", taskID, err)
	}
	if !runPendingBlindReviews() {
		return
	}

	// 阶段 4：无论容器是否可用，均须为每一条有效 E2 与 E3（复现后中断/补丁未过）实例执行或显式记录 blocked/缺材料原因（禁止跳过冒充 completed）。
	if runPatchProof {
		if err := s.rt.Scheduler.SetTaskStage(ctx, taskID, "stage4"); err != nil {
			log.Printf("app: audit task %s set stage4: %v", taskID, err)
		}
		e23Occs, qErr := s.listOccurrencesByLevels(ctx, taskID, []string{"E2", "E3"})
		if qErr != nil {
			partialReasons = append(partialReasons, "stage4_query:"+qErr.Error())
		} else {
			runtimeReady := s.runner != nil && sandbox.DetectRuntime(ctx, "").Backend != sandbox.BackendNone
			for _, occID := range e23Occs {
				if ctx.Err() != nil {
					s.handleAuditInterrupt(taskID, entry)
					return
				}
				if !runtimeReady {
					_, _ = audit.RunPatchProof(ctx, s.db, s.runner, audit.PatchProofSpec{
						OccurrenceID: occID, ProjectID: projectID, TaskID: taskID, RevisionID: revisionID, Image: pocImage,
					})
					partialReasons = append(partialReasons, sandbox.ReasonRuntimeUnavailable)
					continue
				}
				// 严格按精确 occurrence_id 匹配验证材料，严禁通配符复用导致无关问题虚升 E4。
				spec, hasSpec := patchSpecs[occID]
				if !hasSpec || (spec.OccurrenceID != "" && spec.OccurrenceID != occID) ||
					strings.TrimSpace(spec.ExpectedPoCMarker) == "" || len(spec.PoCCommand) == 0 {
					audit.RecordSkippedPatchProof(ctx, s.db, taskID, revisionID, occID, "missing_patch_proof_spec")
					partialReasons = append(partialReasons, "stage4_missing_spec:"+occID)
					continue
				}
				spec.OccurrenceID, spec.ProjectID, spec.TaskID, spec.RevisionID = occID, projectID, taskID, revisionID
				if spec.Image == "" {
					spec.Image = pocImage
				}
				pRes, pErr := audit.RunPatchProof(ctx, s.db, s.runner, spec)
				if pErr != nil {
					partialReasons = append(partialReasons, "stage4:"+pErr.Error())
				} else if pRes.Status != "proved" {
					partialReasons = append(partialReasons, fmt.Sprintf("stage4_%s:%s", pRes.Status, occID))
				}
			}
		}
	}
	if s.shouldStopAfterStage(taskID, ctx, entry) {
		return
	}

	// 阶段 5：沉淀 L4 机制记忆候选，并对未完成过的 E2+ 种子执行最多 3 轮变体狩猎（恢复时跳过已完成种子）。
	if err := s.rt.Scheduler.SetTaskStage(ctx, taskID, "stage5"); err != nil {
		log.Printf("app: audit task %s set stage5: %v", taskID, err)
	}
	doneSeeds := s.readStage5DoneSeeds(ctx, taskID)
	e2Plus, err := s.listOccurrencesAtLeast(ctx, taskID, "E2")
	if err != nil {
		partialReasons = append(partialReasons, "stage5_query:"+err.Error())
	}
	for _, occID := range e2Plus {
		if ctx.Err() != nil {
			s.handleAuditInterrupt(taskID, entry)
			return
		}
		if doneSeeds[occID] {
			continue
		}
		if _, mErr := audit.ExtractMechanismMemory(ctx, s.db, s.rt.DataDir, projectID, occID); mErr != nil {
			log.Printf("app: audit task %s extract L4 for %s: %v", taskID, occID, mErr)
		}
		if _, vhErr := audit.RunVariantHuntingWithTools(ctx, s.db, s.rt.DataDir, projectID, revisionID, taskID, occID, hunterFn, nil, verifierToolFn, hunterModel.Model, verifierModel.Model); vhErr != nil {
			if reason := scanflow.IsLimitReachedError(vhErr); reason != "" {
				_ = s.rt.Scheduler.Pause(context.Background(), taskID, reason)
				return
			}
			log.Printf("app: audit task %s variant hunting for %s: %v", taskID, occID, vhErr)
			partialReasons = append(partialReasons, "stage5:"+vhErr.Error())
			continue
		}
		s.markStage5SeedDone(context.Background(), taskID, occID)
	}
	// 最后一项变体执行完后再次核验是否收到暂停/取消，绝不覆盖 paused 状态。
	if s.shouldStopAfterStage(taskID, ctx, entry) {
		return
	}

	if err := s.rt.Scheduler.CompleteTask(context.Background(), taskID, strings.Join(partialReasons, "; ")); err != nil {
		log.Printf("app: audit task %s complete failed: %v", taskID, err)
	}
}

func (s *AuditService) shouldStopAfterStage(taskID string, ctx context.Context, entry *activeAuditRun) bool {
	if ctx.Err() != nil {
		s.handleAuditInterrupt(taskID, entry)
		return true
	}
	task, err := s.db.GetTask(context.Background(), taskID)
	if err != nil {
		return true
	}
	return task.State == "paused" || task.State == "cancelled" || task.State == "failed" || task.State == "completed" || task.State == "partial"
}

func (s *AuditService) handleAuditInterrupt(taskID string, entry *activeAuditRun) {
	s.mu.Lock()
	paused, reason := entry.paused, entry.reason
	s.mu.Unlock()
	if paused {
		if err := s.rt.Scheduler.Pause(context.Background(), taskID, reason); err != nil {
			log.Printf("app: CRITICAL pause audit task %s failed: %v", taskID, err)
		}
		return
	}
	if err := s.rt.Scheduler.Cancel(context.Background(), taskID); err != nil {
		log.Printf("app: CRITICAL cancel audit task %s failed: %v", taskID, err)
	}
}

func (s *AuditService) listUnreviewedE1Occurrences(ctx context.Context, taskID string) ([]string, error) {
	// 选出仍停留在 E1 的有效实例（含尚未复核，或高危/分歧仅跑过 1 轮需要续跑第 2 轮的条目；RunBlindReview 内部幂等跳过已完成轮次）。
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT o.occurrence_id FROM finding_occurrences o
		WHERE o.task_id = ? AND o.validity = 'valid' AND o.evidence_level = 'E1'
		AND (
			(SELECT COUNT(*) FROM finding_reviews r WHERE r.occurrence_id = o.occurrence_id) = 0
			OR (
				(SELECT COUNT(*) FROM finding_reviews r WHERE r.occurrence_id = o.occurrence_id) = 1
				AND (
					o.severity IN ('critical','high')
					OR EXISTS (SELECT 1 FROM finding_reviews r WHERE r.occurrence_id = o.occurrence_id AND r.verdict != 'support')
				)
			)
		)
		ORDER BY CASE o.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END, o.updated_at`, taskID)
	if err != nil {
		return nil, err
	}
	return scanStringColumn(rows)
}

func (s *AuditService) listOccurrencesByLevels(ctx context.Context, taskID string, levels []string) ([]string, error) {
	if len(levels) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(levels)), ",")
	args := make([]any, 0, 1+len(levels))
	args = append(args, taskID)
	for _, lv := range levels {
		args = append(args, lv)
	}
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT occurrence_id FROM finding_occurrences
		WHERE task_id = ? AND validity = 'valid' AND evidence_level IN (`+placeholders+`) ORDER BY updated_at`, args...)
	if err != nil {
		return nil, err
	}
	return scanStringColumn(rows)
}

func (s *AuditService) listOccurrencesAtLeast(ctx context.Context, taskID, minLevel string) ([]string, error) {
	levels := []string{"E2", "E3", "E4"}
	if minLevel == "E3" {
		levels = []string{"E3", "E4"}
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(levels)), ",")
	args := make([]any, 0, 1+len(levels))
	args = append(args, taskID)
	for _, lv := range levels {
		args = append(args, lv)
	}
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT occurrence_id FROM finding_occurrences
		WHERE task_id = ? AND validity = 'valid' AND evidence_level IN (`+placeholders+`) ORDER BY updated_at`, args...)
	if err != nil {
		return nil, err
	}
	return scanStringColumn(rows)
}

func scanStringColumn(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *AuditService) readTaskPatchProofSpecs(ctx context.Context, taskID string) map[string]audit.PatchProofSpec {
	var cfgRaw string
	if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
		return nil
	}
	var cfg struct {
		Specs map[string]audit.PatchProofSpec `json:"patch_proof_specs"`
	}
	if json.Unmarshal([]byte(cfgRaw), &cfg) != nil || len(cfg.Specs) == 0 {
		return nil
	}
	delete(cfg.Specs, "*")
	return cfg.Specs
}

func (s *AuditService) readTaskVerifierModel(ctx context.Context, taskID string) *ModelConfig {
	var cfgRaw string
	if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
		return nil
	}
	var cfg struct {
		VerifierModel *ModelConfig `json:"verifier_model"`
	}
	if json.Unmarshal([]byte(cfgRaw), &cfg) != nil || cfg.VerifierModel == nil {
		return nil
	}
	return cfg.VerifierModel
}

func (s *AuditService) readTaskRunOptions(ctx context.Context, taskID string) (bool, string) {
	var cfgRaw string
	if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
		return false, ""
	}
	var cfg struct {
		RunPatchProof bool   `json:"run_patch_proof"`
		PoCImage      string `json:"poc_image"`
	}
	if json.Unmarshal([]byte(cfgRaw), &cfg) != nil {
		return false, ""
	}
	return cfg.RunPatchProof, cfg.PoCImage
}

func (s *AuditService) saveTaskPatchProofSpecs(ctx context.Context, taskID string, specs map[string]audit.PatchProofSpec) error {
	return s.saveTaskConfigFields(ctx, taskID, map[string]any{"patch_proof_specs": specs})
}

func (s *AuditService) saveTaskConfigFields(ctx context.Context, taskID string, fields map[string]any) error {
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var cfgRaw string
		if err := tx.QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
			return err
		}
		cfg := map[string]any{}
		if strings.TrimSpace(cfgRaw) != "" {
			if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
				return fmt.Errorf("app: corrupt task config_json for %s: %w", taskID, err)
			}
		}
		for k, v := range fields {
			cfg[k] = v
		}
		next, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET config_json = ?, updated_at = ? WHERE task_id = ?`, string(next), time.Now().UTC().UnixMilli(), taskID)
		return err
	})
}

func (s *AuditService) readStage5DoneSeeds(ctx context.Context, taskID string) map[string]bool {
	out := map[string]bool{}
	var cfgRaw string
	if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
		return out
	}
	var cfg struct {
		Done []string `json:"stage5_done_seeds"`
	}
	if json.Unmarshal([]byte(cfgRaw), &cfg) == nil {
		for _, id := range cfg.Done {
			out[id] = true
		}
	}
	return out
}

func (s *AuditService) markStage5SeedDone(ctx context.Context, taskID, occID string) {
	if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var cfgRaw string
		if err := tx.QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
			return err
		}
		cfg := map[string]any{}
		if strings.TrimSpace(cfgRaw) != "" {
			if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
				return fmt.Errorf("corrupt config_json: %w", err)
			}
		}
		var list []string
		if rawList, ok := cfg["stage5_done_seeds"].([]any); ok {
			for _, item := range rawList {
				if str, ok := item.(string); ok && str != "" {
					list = append(list, str)
				}
			}
		}
		if !slices.Contains(list, occID) {
			list = append(list, occID)
		}
		cfg["stage5_done_seeds"] = list
		next, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET config_json = ?, updated_at = ? WHERE task_id = ?`, string(next), time.Now().UTC().UnixMilli(), taskID)
		return err
	}); err != nil {
		log.Printf("app: mark stage5 seed %s done for task %s failed: %v", occID, taskID, err)
	}
}

func (s *AuditService) spawnAuditHunter(ctx context.Context, taskID string, inv audit.HunterInvocation, model ModelConfig, base *url.URL) ([]audit.CandidateFinding, error) {
	token := rand.Text()
	// 保留 TaskID 归属（用于关单查 unknown 与任务状态），并开启 LimitBySession 按独立 Hunter SessionID 计步。
	proxyURL, err := s.rt.Proxy.RegisterRun(modelproxy.RunGuard{
		RunToken: token, TaskID: taskID, SessionID: inv.SessionID, LimitBySession: true,
		Provider: model.Provider, UpstreamBase: base.Scheme + "://" + base.Host,
		MaxSteps: inv.MaxSteps + 2, MaxDuration: auditHunterTimeout,
	})
	if err != nil {
		return nil, err
	}
	defer s.rt.Proxy.RevokeRun(token)

	sessionFile := filepath.Join(s.rt.DataDir, "sessions", inv.SessionID+".jsonl")
	var out strings.Builder
	worker, err := piworker.Spawn(ctx, piworker.SpawnConfig{
		NodePath: s.rt.NodePath, RunnerPath: s.rt.RunnerPath,
		SessionDir: filepath.Dir(sessionFile), PISessionFile: sessionFile,
		ProjectID: inv.ProjectID, SessionID: inv.SessionID, Role: "hunter",
		Model: model.Model, API: model.API,
		ProxyURL: proxyURL + strings.TrimRight(base.EscapedPath(), "/"), RunToken: token,
		SystemPrompt: `You are an autonomous read-only security auditor (Hunter). Inspect the assigned work item using the provided read-only tools.
Requirements:
1. Reuse pre-extracted brief.shared_security_hubs, brief.cross_file_context, brief.related_files, and brief.audit_objectives first to avoid redundant file reads and inspect cross-file auth/business-logic flows.
2. Incorporate the project's business context (read_business_doc / brief.business_doc) when analyzing trust boundaries, roles, and invariants.
3. Verify real reachability from external/attacker entrypoints using get_callers / read_code_slice; explicitly state the entry path and any guards/middleware along the way.
4. Explain the concrete business impact if exploited (e.g. cross-tenant data leak, unauthorized fund transfer, RCE scope), not vague generic risk.
5. Record your step-by-step analysis process in analysis_steps and reasoning.
6. Do NOT assign evidence_level. If no real vulnerability exists, return {"candidates":[]}.
Return ONLY one JSON object: {"candidates":[{"title":"","vuln_class":"","cwe_id":"","file_path":"","start_line":1,"end_line":1,"symbol_ref":"","source_expr":"","sink_expr":"","trace":[],"business_context":"","reachability":"","business_impact":"","analysis_steps":[],"preconditions":"","exploit_idea":"","reasoning":"","severity":"high|medium|low|critical","confidence":0.8}]}.`,
		AllowedTools: slices.Clone(audit.HunterAllowedTools),
	}, s.db, func(tctx context.Context, tool string, args json.RawMessage) (string, error) {
		return inv.CallTool(tctx, tool, args)
	}, func(ev piworker.RunnerEvent) {
		if ev.Type == piworker.EventTextDelta {
			out.WriteString(ev.Delta)
		}
	})
	if err != nil {
		return nil, err
	}
	briefJSON, _ := json.Marshal(inv.Brief)
	prompt := fmt.Sprintf("Audit file %s (tier %s, entry %s). Static brief:\n%s\nL4 hints: %s",
		inv.WorkItem.FilePath, inv.WorkItem.Tier, inv.WorkItem.EntrySymbol, string(briefJSON), strings.Join(inv.L4Memories, "; "))
	turnRes, promptErr := worker.Prompt(ctx, prompt, inv.MaxSteps)
	closeErr := errors.Join(worker.Close(), worker.ExitError())
	if promptErr != nil {
		return nil, errors.Join(promptErr, closeErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	cands, err := parseHunterCandidates(out.String())
	if err != nil && turnRes != nil && turnRes.StopReason == "max_tokens" {
		return nil, fmt.Errorf("app: hunter truncated at max_tokens: %w", err)
	}
	return cands, err
}

func (s *AuditService) spawnAuditVerifier(ctx context.Context, taskID, projectID string, pkg audit.BlindReviewPackage, round int, sessionID string, callTool audit.HunterToolExec, model ModelConfig, base *url.URL) (audit.VerifierVerdict, string, error) {
	token := rand.Text()
	// 保留 TaskID 归属（用于关单查 unknown 与任务状态），并开启 LimitBySession 按独立 Verifier SessionID 计步。
	proxyURL, err := s.rt.Proxy.RegisterRun(modelproxy.RunGuard{
		RunToken: token, TaskID: taskID, SessionID: sessionID, LimitBySession: true,
		Provider: model.Provider, UpstreamBase: base.Scheme + "://" + base.Host,
		MaxSteps: audit.MaxVerifierSteps + 2, MaxDuration: auditVerifierTimeout,
	})
	if err != nil {
		return audit.VerifierVerdict{}, "", err
	}
	defer s.rt.Proxy.RevokeRun(token)

	sessionFile := filepath.Join(s.rt.DataDir, "sessions", sessionID+".jsonl")
	var out strings.Builder
	allowedTools := slices.Clone(audit.VerifierAllowedTools)
	toolHandler := func(tctx context.Context, tool string, args json.RawMessage) (string, error) {
		if callTool == nil {
			return "", errToolUnavailable
		}
		return callTool(tctx, tool, args)
	}
	worker, err := piworker.Spawn(ctx, piworker.SpawnConfig{
		NodePath: s.rt.NodePath, RunnerPath: s.rt.RunnerPath,
		SessionDir: filepath.Dir(sessionFile), PISessionFile: sessionFile,
		ProjectID: projectID, SessionID: sessionID, Role: "verifier",
		Model: model.Model, API: model.API,
		ProxyURL: proxyURL + strings.TrimRight(base.EscapedPath(), "/"), RunToken: token,
		SystemPrompt: `You are an adversarial blind security verifier. Independently inspect the codebase using the provided read-only tools (get_callers, get_callees, read_code_slice, find_symbol, search_code, read_business_doc) to gather BOTH supporting evidence and counter-evidence (upstream auth/middleware/validation/unreachable paths).
Evaluate ALL 5 proof obligations with verified file:line code_refs:
- reachability: Is the target truly reachable from an attacker-controlled entrypoint? (Note: static call graph may miss dynamic dispatch; verify in code.)
- input_control: Can the attacker control the security-critical input or business state?
- guard_absence: Are upstream & local authentication, authorization, sanitization, or bounds checks truly missing or bypassable?
- flaw_trigger: Does the sink or business-logic violation actually trigger under realistic conditions?
- business_impact: Does triggering it cause concrete, material business/security impact under business_context?
If evidence is insufficient or contradictory, mark the obligation "unknown" and verdict "insufficient" rather than guessing.
Return ONLY one JSON object: {"verdict":"support|reject|insufficient","obligations":[{"id":"reachability","label":"外部入口真实可达性","status":"proven|disproven|unknown","code_refs":["path:line"],"note":""},{"id":"input_control","label":"关键输入或业务状态可控性","status":"proven|disproven|unknown","code_refs":[],"note":""},{"id":"guard_absence","label":"上下游缺失有效鉴权或防护","status":"proven|disproven|unknown","code_refs":[],"note":""},{"id":"flaw_trigger","label":"缺陷触发条件或逻辑违背成立","status":"proven|disproven|unknown","code_refs":[],"note":""},{"id":"business_impact","label":"对业务造成具体可评估影响","status":"proven|disproven|unknown","code_refs":[],"note":""}],"reachability_check":"","business_impact_check":"","analysis_process":"","supporting_refs":[],"counter_evidence":[],"missing_info":[]}.`,
		AllowedTools: allowedTools,
	}, s.db, toolHandler, func(ev piworker.RunnerEvent) {
		if ev.Type == piworker.EventTextDelta {
			out.WriteString(ev.Delta)
		}
	})
	if err != nil {
		return audit.VerifierVerdict{}, "", err
	}
	pkgJSON, _ := json.Marshal(pkg)
	turnRes, promptErr := worker.Prompt(ctx, fmt.Sprintf("Blind review round %d.\n%s", round, string(pkgJSON)), audit.MaxVerifierSteps)
	closeErr := errors.Join(worker.Close(), worker.ExitError())
	if promptErr != nil {
		return audit.VerifierVerdict{}, "", errors.Join(promptErr, closeErr)
	}
	if closeErr != nil {
		return audit.VerifierVerdict{}, "", closeErr
	}
	verdict, err := parseVerifierVerdict(out.String())
	if err != nil {
		if turnRes != nil && turnRes.StopReason == "max_tokens" {
			return audit.VerifierVerdict{}, "", fmt.Errorf("app: verifier truncated at max_tokens: %w", err)
		}
		return audit.VerifierVerdict{}, "", err
	}
	return verdict, model.Model, nil
}

func isValidCandidate(c audit.CandidateFinding) bool {
	return strings.TrimSpace(c.FilePath) != "" &&
		(strings.TrimSpace(c.Title) != "" || strings.TrimSpace(c.VulnClass) != "")
}

func parseHunterCandidates(raw string) ([]audit.CandidateFinding, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("app: hunter returned empty response")
	}
	candidates := extractJSONCandidates(raw)
	// 第一轮优先匹配带 {"candidates": [...]} 契约键的顶层对象，避免正文中的无关数组抢占。
	for _, cand := range candidates {
		var wrapped struct {
			Candidates []audit.CandidateFinding `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(cand), &wrapped); err != nil || wrapped.Candidates == nil {
			continue
		}
		if len(wrapped.Candidates) == 0 {
			return wrapped.Candidates, nil
		}
		valid := make([]audit.CandidateFinding, 0, len(wrapped.Candidates))
		for _, item := range wrapped.Candidates {
			if isValidCandidate(item) {
				valid = append(valid, item)
			}
		}
		if len(valid) > 0 {
			return valid, nil
		}
	}
	// 第二轮兜底裸数组，但非空数组要求全部元素具备有效 file_path 及 title/vuln_class，杜绝空记录入库。
	for _, cand := range candidates {
		var direct []audit.CandidateFinding
		if err := json.Unmarshal([]byte(cand), &direct); err != nil {
			continue
		}
		if len(direct) == 0 {
			return direct, nil
		}
		allValid := true
		for _, item := range direct {
			if !isValidCandidate(item) {
				allValid = false
				break
			}
		}
		if allValid {
			return direct, nil
		}
	}
	return nil, errors.New("app: hunter response is not valid candidates JSON")
}

func parseVerifierVerdict(raw string) (audit.VerifierVerdict, error) {
	if strings.TrimSpace(raw) == "" {
		return audit.VerifierVerdict{}, errors.New("app: verifier returned empty response")
	}
	var lastErr error
	for _, cand := range extractJSONCandidates(raw) {
		var v audit.VerifierVerdict
		if err := json.Unmarshal([]byte(cand), &v); err != nil {
			lastErr = err
			continue
		}
		verdict := strings.ToLower(strings.TrimSpace(v.Verdict))
		if verdict == "support" || verdict == "reject" || verdict == "insufficient" || len(v.Obligations) > 0 {
			v.Verdict = verdict
			return v, nil
		}
		lastErr = fmt.Errorf("app: invalid verifier verdict %q", v.Verdict)
	}
	if lastErr != nil {
		return audit.VerifierVerdict{}, fmt.Errorf("app: decode verifier JSON: %w", lastErr)
	}
	return audit.VerifierVerdict{}, errors.New("app: verifier response is not valid verdict JSON")
}

// extractJSONCandidates 从模型文本中依次提取整段 JSON、逆序全部 fenced 代码块、以及逆序顶层 JSON 值，
// 避免前后夹带自然语言说明、工具调用前示例或代码片段中的 `{label}` 抢占最终输出。
func extractJSONCandidates(s string) []string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	var out []string
	add := func(v string) {
		t := strings.TrimSpace(v)
		if t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	add(trimmed)
	var fenced []string
	rest := trimmed
	for {
		_, afterOpen, ok := strings.Cut(rest, "```")
		if !ok {
			break
		}
		block, afterClose, ok := strings.Cut(afterOpen, "```")
		if !ok {
			break
		}
		rest = afterClose
		if nl := strings.IndexByte(block, '\n'); nl >= 0 {
			header := strings.TrimSpace(block[:nl])
			if header == "" || strings.EqualFold(header, "json") {
				block = block[nl+1:]
			}
		}
		fenced = append(fenced, block)
	}
	for i := len(fenced) - 1; i >= 0; i-- {
		add(fenced[i])
	}
	var topLevel []string
	for i := 0; i < len(trimmed); {
		if trimmed[i] != '{' && trimmed[i] != '[' {
			i++
			continue
		}
		dec := json.NewDecoder(strings.NewReader(trimmed[i:]))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == nil && dec.InputOffset() > 0 {
			topLevel = append(topLevel, string(raw))
			i += int(dec.InputOffset())
			continue
		}
		i++
	}
	for i := len(topLevel) - 1; i >= 0; i-- {
		add(topLevel[i])
	}
	return out
}
