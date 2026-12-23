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
	if len(req.PatchProofSpecs) > 0 {
		if err := s.saveTaskPatchProofSpecs(ctx, startRes.TaskID, req.PatchProofSpecs); err != nil {
			return nil, err
		}
	}
	s.launchAuditStages(startRes.TaskID, req.Plan.ProjectID, startRes.RevisionID, req.Model, hunterBase, verifierModel, verifierBase, req.RunPatchProof, req.PoCImage, req.PatchProofSpecs)
	return startRes, nil
}

// ResumeAudit 续跑 paused 或 queued 状态的六阶段审计任务（跳过已完成工作项、已完成轮次与已完成种子，并恢复持久化阶段 4 验证材料）。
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
	if task.State != "paused" && task.State != "queued" {
		return fmt.Errorf("app: audit task %s in state %s cannot resume", taskID, task.State)
	}
	hunterBase, err := s.validateModel(model)
	if err != nil {
		return err
	}
	vModel, vBase := model, hunterBase
	if verifierModel != nil {
		vBase, err = s.validateModel(*verifierModel)
		if err != nil {
			return err
		}
		vModel = *verifierModel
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
	s.launchAuditStages(taskID, task.ProjectID, task.RevisionID, model, hunterBase, vModel, vBase, runPatchProof, pocImage, mergedSpecs)
	return nil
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

// Close 在桌面应用退出时取消全部在途审计编排并等待后台 goroutine 退出。
//
//wails:ignore
func (s *AuditService) Close() {
	s.mu.Lock()
	s.closed = true
	for _, run := range s.active {
		run.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *AuditService) launchAuditStages(
	taskID, projectID, revisionID string,
	hunterModel ModelConfig, hunterBase *url.URL,
	verifierModel ModelConfig, verifierBase *url.URL,
	runPatchProof bool, pocImage string,
	patchSpecs map[string]audit.PatchProofSpec,
) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if _, exists := s.active[taskID]; exists {
		s.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(context.Background())
	entry := &activeAuditRun{cancel: cancel}
	s.active[taskID] = entry
	s.mu.Unlock()

	s.wg.Go(func() {
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.active, taskID)
			s.mu.Unlock()
		}()
		s.runFullAuditStages(runCtx, entry, taskID, projectID, revisionID, hunterModel, hunterBase, verifierModel, verifierBase, runPatchProof, pocImage, patchSpecs)
	})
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
	verifierFn := func(vctx context.Context, pkg audit.BlindReviewPackage, round int, sessionID string) (audit.VerifierVerdict, string, error) {
		return s.spawnAuditVerifier(vctx, taskID, projectID, pkg, round, sessionID, verifierModel, verifierBase)
	}

	// 阶段 2：ScanFlow 共享并发池（默认 8）调度 Hunter 工作项。
	if err := s.rt.Scheduler.RunWorkItems(ctx, taskID, func(wctx context.Context, tid string, item scanflow.WorkItem) error {
		_, runErr := audit.RunHunter(wctx, s.db, s.rt.DataDir, projectID, revisionID, tid, item, nil, hunterFn)
		return runErr
	}); err != nil {
		log.Printf("app: audit task %s stage2 finished with error: %v", taskID, err)
		partialReasons = append(partialReasons, "stage2:"+err.Error())
	}
	if s.shouldStopAfterStage(taskID, ctx, entry) {
		return
	}

	// 阶段 3：对抗独立盲复核（对本任务全部有效 E1 实例运行全新 Verifier 会话）。
	if err := s.rt.Scheduler.SetTaskStage(ctx, taskID, "stage3"); err != nil {
		log.Printf("app: audit task %s set stage3: %v", taskID, err)
	}
	e1Occs, err := s.listOccurrencesByLevel(ctx, taskID, "E1")
	if err != nil {
		partialReasons = append(partialReasons, "stage3_query:"+err.Error())
	}
	for _, occID := range e1Occs {
		if ctx.Err() != nil {
			s.handleAuditInterrupt(taskID, entry)
			return
		}
		_, vErr := audit.RunBlindReview(ctx, s.db, audit.BlindReviewRequest{
			OccurrenceID: occID, DataDir: s.rt.DataDir,
			HunterModel: hunterModel.Model, VerifierModel: verifierModel.Model,
			MaxRounds: 1, RunVerifier: verifierFn,
		})
		if vErr != nil {
			if reason := scanflow.IsLimitReachedError(vErr); reason != "" {
				_ = s.rt.Scheduler.Pause(context.Background(), taskID, reason)
				return
			}
			log.Printf("app: audit task %s blind review %s failed: %v", taskID, occID, vErr)
			partialReasons = append(partialReasons, "stage3:"+vErr.Error())
		}
	}
	if s.shouldStopAfterStage(taskID, ctx, entry) {
		return
	}

	// 阶段 4：无论容器是否可用，均须为每一条有效 E2 实例执行或显式记录 blocked/缺材料原因（禁止跳过冒充 completed）。
	if runPatchProof {
		if err := s.rt.Scheduler.SetTaskStage(ctx, taskID, "stage4"); err != nil {
			log.Printf("app: audit task %s set stage4: %v", taskID, err)
		}
		e2Occs, qErr := s.listOccurrencesByLevel(ctx, taskID, "E2")
		if qErr != nil {
			partialReasons = append(partialReasons, "stage4_query:"+qErr.Error())
		} else {
			runtimeReady := s.runner != nil && sandbox.DetectRuntime(ctx, "").Backend != sandbox.BackendNone
			for _, occID := range e2Occs {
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
		if _, vhErr := audit.RunVariantHunting(ctx, s.db, s.rt.DataDir, projectID, revisionID, taskID, occID, hunterFn, verifierFn, hunterModel.Model, verifierModel.Model); vhErr != nil {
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
		_ = s.rt.Scheduler.Pause(context.Background(), taskID, reason)
		return
	}
	_ = s.rt.Scheduler.Cancel(context.Background(), taskID)
}

func (s *AuditService) listOccurrencesByLevel(ctx context.Context, taskID, level string) ([]string, error) {
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT occurrence_id FROM finding_occurrences
		WHERE task_id = ? AND evidence_level = ? AND validity = 'valid' ORDER BY updated_at`, taskID, level)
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

func (s *AuditService) saveTaskPatchProofSpecs(ctx context.Context, taskID string, specs map[string]audit.PatchProofSpec) error {
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var cfgRaw string
		if err := tx.QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
			return err
		}
		cfg := map[string]any{}
		if strings.TrimSpace(cfgRaw) != "" {
			_ = json.Unmarshal([]byte(cfgRaw), &cfg)
		}
		cfg["patch_proof_specs"] = specs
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
	_ = s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var cfgRaw string
		if err := tx.QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
			return err
		}
		cfg := map[string]any{}
		if strings.TrimSpace(cfgRaw) != "" {
			_ = json.Unmarshal([]byte(cfgRaw), &cfg)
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
	})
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
		SystemPrompt: `You are an autonomous read-only security auditor (Hunter). Inspect the assigned work item using the provided read-only tools. Do NOT assign evidence_level. Return ONLY one JSON object: {"candidates":[{"title":"","vuln_class":"","cwe_id":"","file_path":"","start_line":1,"end_line":1,"symbol_ref":"","source_expr":"","sink_expr":"","trace":[],"preconditions":"","exploit_idea":"","reasoning":"","severity":"high|medium|low|critical","confidence":0.8}]}.`,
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
	_, promptErr := worker.Prompt(ctx, prompt, inv.MaxSteps)
	closeErr := errors.Join(worker.Close(), worker.ExitError())
	if promptErr != nil {
		return nil, errors.Join(promptErr, closeErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return parseHunterCandidates(out.String())
}

func (s *AuditService) spawnAuditVerifier(ctx context.Context, taskID, projectID string, pkg audit.BlindReviewPackage, round int, sessionID string, model ModelConfig, base *url.URL) (audit.VerifierVerdict, string, error) {
	token := rand.Text()
	// 保留 TaskID 归属（用于关单查 unknown 与任务状态），并开启 LimitBySession 按独立 Verifier SessionID 计步。
	proxyURL, err := s.rt.Proxy.RegisterRun(modelproxy.RunGuard{
		RunToken: token, TaskID: taskID, SessionID: sessionID, LimitBySession: true,
		Provider: model.Provider, UpstreamBase: base.Scheme + "://" + base.Host,
		MaxSteps: 2, MaxDuration: auditVerifierTimeout,
	})
	if err != nil {
		return audit.VerifierVerdict{}, "", err
	}
	defer s.rt.Proxy.RevokeRun(token)

	sessionFile := filepath.Join(s.rt.DataDir, "sessions", sessionID+".jsonl")
	var out strings.Builder
	worker, err := piworker.Spawn(ctx, piworker.SpawnConfig{
		NodePath: s.rt.NodePath, RunnerPath: s.rt.RunnerPath,
		SessionDir: filepath.Dir(sessionFile), PISessionFile: sessionFile,
		ProjectID: projectID, SessionID: sessionID, Role: "verifier",
		Model: model.Model, API: model.API,
		ProxyURL: proxyURL + strings.TrimRight(base.EscapedPath(), "/"), RunToken: token,
		SystemPrompt: `You are an adversarial blind security verifier. Try to disprove the claimed vulnerability using only the provided neutral package and code slice. Return ONLY one JSON object: {"verdict":"support|reject|insufficient","supporting_refs":[],"counter_evidence":[],"missing_info":[]}.`,
		AllowedTools: []string{},
	}, s.db, func(context.Context, string, json.RawMessage) (string, error) {
		return "", errToolUnavailable
	}, func(ev piworker.RunnerEvent) {
		if ev.Type == piworker.EventTextDelta {
			out.WriteString(ev.Delta)
		}
	})
	if err != nil {
		return audit.VerifierVerdict{}, "", err
	}
	pkgJSON, _ := json.Marshal(pkg)
	_, promptErr := worker.Prompt(ctx, fmt.Sprintf("Blind review round %d.\n%s", round, string(pkgJSON)), 2)
	closeErr := errors.Join(worker.Close(), worker.ExitError())
	if promptErr != nil {
		return audit.VerifierVerdict{}, "", errors.Join(promptErr, closeErr)
	}
	if closeErr != nil {
		return audit.VerifierVerdict{}, "", closeErr
	}
	verdict, err := parseVerifierVerdict(out.String())
	if err != nil {
		return audit.VerifierVerdict{}, "", err
	}
	return verdict, model.Model, nil
}

func parseHunterCandidates(raw string) ([]audit.CandidateFinding, error) {
	cleaned := stripJSONFence(raw)
	if cleaned == "" {
		return nil, errors.New("app: hunter returned empty response")
	}
	var wrapped struct {
		Candidates []audit.CandidateFinding `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(cleaned), &wrapped); err == nil && wrapped.Candidates != nil {
		return wrapped.Candidates, nil
	}
	var direct []audit.CandidateFinding
	if err := json.Unmarshal([]byte(cleaned), &direct); err == nil {
		return direct, nil
	}
	return nil, errors.New("app: hunter response is not valid candidates JSON")
}

func parseVerifierVerdict(raw string) (audit.VerifierVerdict, error) {
	cleaned := stripJSONFence(raw)
	if cleaned == "" {
		return audit.VerifierVerdict{}, errors.New("app: verifier returned empty response")
	}
	var v audit.VerifierVerdict
	if err := json.Unmarshal([]byte(cleaned), &v); err != nil {
		return audit.VerifierVerdict{}, fmt.Errorf("app: decode verifier JSON: %w", err)
	}
	if v.Verdict != "support" && v.Verdict != "reject" && v.Verdict != "insufficient" {
		return audit.VerifierVerdict{}, fmt.Errorf("app: invalid verifier verdict %q", v.Verdict)
	}
	return v, nil
}

func stripJSONFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "```") {
		if _, rest, ok := strings.Cut(trimmed, "\n"); ok {
			trimmed = rest
		}
		if idx := strings.LastIndex(trimmed, "```"); idx >= 0 {
			trimmed = trimmed[:idx]
		}
		trimmed = strings.TrimSpace(trimmed)
	}
	if start := strings.IndexAny(trimmed, "{["); start > 0 {
		trimmed = trimmed[start:]
	}
	return strings.TrimSpace(trimmed)
}
