package audit

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/gitws"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// 四大 P1 安全审计场景（直接对应 tasks.kind CHECK 约束）。
const (
	SceneChange   = "audit_change"
	SceneBusiness = "audit_business"
	SceneFull     = "audit_full"
	SceneRecheck  = "audit_recheck"

	LargeFileLineLimit  = 400
	LargeFileEntryLimit = 6
)

var (
	// ErrEmptyAuditScope 表示授权范围或筛选后有效文件数为 0，拒绝生成假阴性结论。
	ErrEmptyAuditScope = errors.New("audit: effective scope has zero files")
	// ErrInvalidScene 表示传入了非法的审计场景标识。
	ErrInvalidScene = errors.New("audit: invalid audit scene")
	// ErrNoRevision 表示项目尚未锁定版本快照，前端应引导用户创建版本后再预览/启动。
	ErrNoRevision = errors.New("audit: project has no locked revision yet")
)

// AuditPlanRequest 描述一次零 LLM 审计预览或阶段 0–1 初始化请求。
type AuditPlanRequest struct {
	ProjectID      string   `json:"project_id"`
	RevisionID     string   `json:"revision_id,omitempty"`
	Scene          string   `json:"scene"`
	TargetPaths    []string `json:"target_paths,omitempty"`
	BaseRef        string   `json:"base_ref,omitempty"`
	HeadRef        string   `json:"head_ref,omitempty"`
	FindingIDs     []string `json:"finding_ids,omitempty"`
	BusinessDoc    string   `json:"business_doc,omitempty"`
	BusinessPaths  []string `json:"business_paths,omitempty"`
	EnableSemgrep  bool     `json:"enable_semgrep,omitempty"`
	SemgrepRuleset string   `json:"semgrep_ruleset,omitempty"`
	SkipTierC      bool     `json:"skip_tier_c,omitempty"`
}

// RiskBreakdown 保存透明可查的 RiskScore 每一分项得分与原始计数。
type RiskBreakdown struct {
	ReachabilityScore float64 `json:"reachability_score"`
	TaintScore        float64 `json:"taint_score"`
	SinkScore         float64 `json:"sink_score"`
	SemgrepScore      float64 `json:"semgrep_score"`
	BusinessScore     float64 `json:"business_score"`
	Total             float64 `json:"total"`
	MinEntryDistance  int     `json:"min_entry_distance"`
	AttackerReachable bool    `json:"attacker_reachable"`
	UnsanitizedTaints int     `json:"unsanitized_taints"`
	DangerousSinks    int     `json:"dangerous_sinks"`
	SemgrepHighs      int     `json:"semgrep_highs"`
	BusinessWeight    float64 `json:"business_weight"`
}

// RecheckTarget 保存历史复查目标的精确定位与类别，防止同文件多历史问题相互覆盖或误认领新问题。
type RecheckTarget struct {
	FindingID string `json:"finding_id"`
	FilePath  string `json:"file_path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	VulnClass string `json:"vuln_class"`
	SymbolRef string `json:"symbol_ref,omitempty"`
}

// WorkItemBrief 是写入 artifacts(kind='brief') 的阶段 0 静态简报 JSON。
type WorkItemBrief struct {
	FilePath           string                 `json:"file_path"`
	FileHash           string                 `json:"file_hash"`
	Language           string                 `json:"language"`
	Lines              int                    `json:"lines"`
	EntrySymbol        string                 `json:"entry_symbol,omitempty"`
	ClusterSymbols     []string               `json:"cluster_symbols,omitempty"`
	CrossFileContext   []CrossFileSymbolRef   `json:"cross_file_context,omitempty"`
	SharedSecurityHubs []SecurityHubSummary   `json:"shared_security_hubs,omitempty"`
	RelatedFiles       []string               `json:"related_files,omitempty"`
	AuditObjectives    []string               `json:"audit_objectives,omitempty"`
	Entrypoints        []analyzer.SymbolLoc   `json:"entrypoints"`
	DangerousSinks     []analyzer.SinkHit     `json:"dangerous_sinks"`
	TaintPaths         []analyzer.TaintPath   `json:"taint_paths"`
	SemgrepHits        []sandbox.StaticSignal `json:"semgrep_hits"`
	RegexHits          []sandbox.StaticSignal `json:"regex_hits"`
	BusinessDoc        string                 `json:"business_doc,omitempty"`
	Risk               RiskBreakdown          `json:"risk"`
	Tier               string                 `json:"tier"`
	RecheckFindingID   string                 `json:"recheck_finding_id,omitempty"`
	RecheckTargets     []RecheckTarget        `json:"recheck_targets,omitempty"`
	SplitFromLarge     bool                   `json:"split_from_large,omitempty"`
	SplitFallbackMsg   string                 `json:"split_fallback_msg,omitempty"`
}

// WorkItemPlan 是阶段 1 输出的切片计划项。
type WorkItemPlan struct {
	FilePath    string        `json:"file_path"`
	EntrySymbol string        `json:"entry_symbol,omitempty"`
	Tier        string        `json:"tier"`
	RiskScore   float64       `json:"risk_score"`
	Risk        RiskBreakdown `json:"risk"`
	SkipReason  string        `json:"skip_reason,omitempty"`
	Brief       WorkItemBrief `json:"brief"`
}

// AuditPreview 是启动前零 LLM 展示给用户的预览单。
type AuditPreview struct {
	ProjectID               string         `json:"project_id"`
	RevisionID              string         `json:"revision_id"`
	Scene                   string         `json:"scene"`
	FileCount               int            `json:"file_count"`
	SkippedFiles            int            `json:"skipped_files"`
	TotalEntrypoints        int            `json:"total_entrypoints"`
	TotalUnsanitized        int            `json:"total_unsanitized"`
	TotalSinks              int            `json:"total_sinks"`
	TotalSemgrepHits        int            `json:"total_semgrep_hits"`
	TierACount              int            `json:"tier_a_count"`
	TierBCount              int            `json:"tier_b_count"`
	TierCCount              int            `json:"tier_c_count"`
	SemgrepSkippedReason    string         `json:"semgrep_skipped_reason,omitempty"`
	ChangedFiles            []string       `json:"changed_files,omitempty"`
	UncheckableChangedFiles []string       `json:"uncheckable_changed_files,omitempty"`
	HeadMismatch            string         `json:"head_mismatch,omitempty"`
	Warnings                []string       `json:"warnings"`
	Items                   []WorkItemPlan `json:"items"`
}

// AuditStartResult 返回阶段 0–1 初始化落库后的任务 ID 与工作项数量。
type AuditStartResult struct {
	TaskID     string         `json:"task_id"`
	RevisionID string         `json:"revision_id"`
	Scene      string         `json:"scene"`
	Preview    *AuditPreview  `json:"preview"`
	WorkItems  []WorkItemView `json:"work_items"`
}

// WorkItemView 是供前端看板展示的 work_items 视图（附阶段 0 风险明细）。
type WorkItemView struct {
	ItemID      string         `json:"item_id"`
	TaskID      string         `json:"task_id"`
	FilePath    string         `json:"file_path"`
	EntrySymbol string         `json:"entry_symbol,omitempty"`
	Tier        string         `json:"tier"`
	RiskScore   float64        `json:"risk_score"`
	State       string         `json:"state"`
	BriefArtID  string         `json:"brief_art_id,omitempty"`
	SessionID   string         `json:"session_id,omitempty"`
	SkipReason  string         `json:"skip_reason,omitempty"`
	UpdatedAt   int64          `json:"updated_at"`
	Brief       *WorkItemBrief `json:"brief,omitempty"`
}

// AuditTaskSummary 是审计任务列表条目。
type AuditTaskSummary struct {
	TaskID       string `json:"task_id"`
	ProjectID    string `json:"project_id"`
	RevisionID   string `json:"revision_id"`
	Kind         string `json:"kind"`
	State        string `json:"state"`
	CurrentStage string `json:"current_stage"`
	PauseReason  string `json:"pause_reason,omitempty"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
	TotalItems   int    `json:"total_items"`
	DoneItems    int    `json:"done_items"`
}

func validateScene(scene string) (string, error) {
	s := strings.TrimSpace(scene)
	switch s {
	case SceneChange, SceneBusiness, SceneFull, SceneRecheck:
		return s, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidScene, scene)
	}
}

// PreviewAudit 执行阶段 0（零 LLM）分析与阶段 1 风险打分切片，不写入 tasks / work_items。
func PreviewAudit(ctx context.Context, db *store.DB, req AuditPlanRequest, opts analyzer.AnalyzeOpts) (*AuditPreview, error) {
	scene, err := validateScene(req.Scene)
	if err != nil {
		return nil, err
	}
	revID := strings.TrimSpace(req.RevisionID)
	if revID == "" {
		rev, err := db.LatestRevision(ctx, req.ProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, ErrNoRevision
			}
			return nil, err
		}
		revID = rev.RevisionID
	}
	bundle, err := analyzer.AnalyzeRevision(ctx, db, req.ProjectID, revID, opts)
	if err != nil {
		return nil, err
	}
	project, err := db.GetProject(ctx, req.ProjectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	targetFiles, recheckTargets, rawChanged, uncheckableChanged, headMismatch, warnings := resolveSceneTargets(ctx, db, project, req, scene, scope, bundle)
	if len(targetFiles) == 0 {
		return nil, ErrEmptyAuditScope
	}
	effectiveBizDoc := mergeBusinessContext(req.BusinessDoc, func() string {
		l3, _ := LoadActiveL3BusinessContext(ctx, db, req.ProjectID, 6)
		return l3
	}())
	bizPrefixes := extractBusinessPrefixes(req.BusinessPaths, effectiveBizDoc)
	graphCache := loadRevisionGraphCache(ctx, db, project, revID, bundle.Files)
	items := buildWorkItems(ctx, db, bundle, graphCache, targetFiles, recheckTargets, bizPrefixes, effectiveBizDoc, scene, req.SkipTierC)
	if len(items) == 0 {
		return nil, ErrEmptyAuditScope
	}
	preview := assemblePreview(bundle, scene, targetFiles, warnings, items)
	preview.ChangedFiles = rawChanged
	preview.UncheckableChangedFiles = uncheckableChanged
	preview.HeadMismatch = headMismatch
	return preview, nil
}

// StartStage01 运行零 LLM 阶段 0–1，并在 SQLite 中创建审计任务、简报 Artifact 与 A/B/C work_items。
func StartStage01(ctx context.Context, db *store.DB, req AuditPlanRequest, opts analyzer.AnalyzeOpts) (*AuditStartResult, error) {
	preview, err := PreviewAudit(ctx, db, req, opts)
	if err != nil {
		return nil, err
	}
	// 先在事务外落盘所有阶段 0 静态简报 Artifact，避免长事务阻塞单写通道。
	briefArtIDs := make([]string, len(preview.Items))
	for i, item := range preview.Items {
		raw, err := json.Marshal(item.Brief)
		if err != nil {
			return nil, err
		}
		art, err := db.PutArtifact(ctx, req.ProjectID, "brief", raw, false)
		if err != nil {
			return nil, err
		}
		briefArtIDs[i] = art.ArtifactID
	}

	effectiveBizDoc := ""
	if len(preview.Items) > 0 {
		effectiveBizDoc = strings.TrimSpace(preview.Items[0].Brief.BusinessDoc)
	}
	bizDocArtID := ""
	if effectiveBizDoc != "" {
		art, err := db.PutArtifact(ctx, req.ProjectID, "brief", []byte(effectiveBizDoc), false)
		if err != nil {
			return nil, err
		}
		bizDocArtID = art.ArtifactID
	}

	cfgBytes, err := json.Marshal(map[string]any{
		"scene":                     preview.Scene,
		"target_paths":              req.TargetPaths,
		"changed_files":             preview.ChangedFiles,
		"uncheckable_changed_files": preview.UncheckableChangedFiles,
		"head_mismatch":             preview.HeadMismatch,
		"finding_ids":               req.FindingIDs,
		"business_paths":            req.BusinessPaths,
		"has_biz_doc":               effectiveBizDoc != "",
		"business_doc_art_id":       bizDocArtID,
		"semgrep_skip":              preview.SemgrepSkippedReason,
	})
	if err != nil {
		return nil, err
	}
	task := &store.Task{
		ProjectID:    req.ProjectID,
		RevisionID:   preview.RevisionID,
		Kind:         preview.Scene,
		State:        "queued",
		CurrentStage: "stage1",
		ConfigJSON:   cfgBytes,
	}
	now := time.Now().UTC().UnixMilli()
	views := make([]WorkItemView, 0, len(preview.Items))
	err = db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateTask(ctx, tx, task); err != nil {
			return err
		}
		for i, plan := range preview.Items {
			id := ulid.Make().String()
			state := "queued"
			if plan.SkipReason != "" {
				state = "skipped"
			}
			var entrySym, skipReason any
			if plan.EntrySymbol != "" {
				entrySym = plan.EntrySymbol
			}
			if plan.SkipReason != "" {
				skipReason = plan.SkipReason
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO work_items
				(item_id, task_id, file_path, entry_symbol, tier, risk_score, state, brief_art_id, skip_reason, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, task.TaskID, plan.FilePath, entrySym, plan.Tier, plan.RiskScore, state, briefArtIDs[i], skipReason, now); err != nil {
				return err
			}
			briefCopy := plan.Brief
			views = append(views, WorkItemView{
				ItemID: id, TaskID: task.TaskID, FilePath: plan.FilePath,
				EntrySymbol: plan.EntrySymbol, Tier: plan.Tier, RiskScore: plan.RiskScore,
				State: state, BriefArtID: briefArtIDs[i], SkipReason: plan.SkipReason,
				UpdatedAt: now, Brief: &briefCopy,
			})
		}
		payload, err := json.Marshal(map[string]any{
			"stage": "stage1", "tier_a": preview.TierACount, "tier_b": preview.TierBCount, "tier_c": preview.TierCCount,
		})
		if err != nil {
			return err
		}
		return db.AppendTaskEvent(ctx, tx, &store.TaskEvent{
			TaskID: task.TaskID, Seq: 1, Kind: "stage_changed", PayloadJSON: payload,
		})
	})
	if err != nil {
		return nil, err
	}
	return &AuditStartResult{
		TaskID: task.TaskID, RevisionID: preview.RevisionID, Scene: preview.Scene,
		Preview: preview, WorkItems: views,
	}, nil
}

// BuildWorkItems 暴露纯阶段 1 打分与切片函数（方便单元测试与外部复用）。
func BuildWorkItems(bundle *analyzer.StaticAnalysisBundle, businessPaths []string, businessDoc, scene string, skipTierC bool) ([]WorkItemPlan, error) {
	if bundle == nil || len(bundle.Files) == 0 {
		return nil, ErrEmptyAuditScope
	}
	s, err := validateScene(cmp.Or(scene, SceneFull))
	if err != nil {
		return nil, err
	}
	return buildWorkItems(context.Background(), nil, bundle, nil, bundle.Files, nil, extractBusinessPrefixes(businessPaths, businessDoc), businessDoc, s, skipTierC), nil
}

// ListAuditTasks 返回指定项目的安全审计任务列表。
func ListAuditTasks(ctx context.Context, db *store.DB, projectID string) ([]AuditTaskSummary, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT t.task_id, t.project_id, t.revision_id, t.kind, t.state, t.current_stage,
		COALESCE(t.pause_reason, ''), t.created_at, t.updated_at,
		COUNT(w.item_id),
		COALESCE(SUM(CASE WHEN w.state IN ('completed','skipped','failed') THEN 1 ELSE 0 END), 0)
		FROM tasks t
		LEFT JOIN work_items w ON w.task_id = t.task_id
		WHERE t.project_id = ? AND t.session_id IS NULL AND t.kind IN ('audit_change','audit_business','audit_full','audit_recheck')
		GROUP BY t.task_id
		ORDER BY t.created_at DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditTaskSummary{}
	for rows.Next() {
		var s AuditTaskSummary
		if err := rows.Scan(&s.TaskID, &s.ProjectID, &s.RevisionID, &s.Kind, &s.State, &s.CurrentStage,
			&s.PauseReason, &s.CreatedAt, &s.UpdatedAt, &s.TotalItems, &s.DoneItems); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListWorkItems 查询任务下按 A->B->C 与风险分降序排列的全部工作项（并加载 Brief 明细）。
func ListWorkItems(ctx context.Context, db *store.DB, taskID string) ([]WorkItemView, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT item_id, task_id, file_path, COALESCE(entry_symbol,''), tier, risk_score,
		state, COALESCE(brief_art_id,''), COALESCE(session_id,''), COALESCE(skip_reason,''), updated_at
		FROM work_items WHERE task_id = ?
		ORDER BY CASE tier WHEN 'A' THEN 0 WHEN 'B' THEN 1 ELSE 2 END, risk_score DESC, file_path, entry_symbol`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkItemView{}
	for rows.Next() {
		var v WorkItemView
		if err := rows.Scan(&v.ItemID, &v.TaskID, &v.FilePath, &v.EntrySymbol, &v.Tier, &v.RiskScore,
			&v.State, &v.BriefArtID, &v.SessionID, &v.SkipReason, &v.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].BriefArtID == "" {
			continue
		}
		if raw, _, rErr := db.ReadArtifact(ctx, out[i].BriefArtID); rErr == nil {
			var b WorkItemBrief
			if json.Unmarshal(raw, &b) == nil {
				out[i].Brief = &b
			}
		}
	}
	return out, nil
}

func resolveSceneTargets(ctx context.Context, db *store.DB, project *store.Project, req AuditPlanRequest, scene string, scope workspace.Scope, bundle *analyzer.StaticAnalysisBundle) ([]analyzer.FileProfile, map[string][]RecheckTarget, []string, []string, string, []string) {
	warnings := []string{}
	allowedSet := map[string]bool{}
	recheckTargets := map[string][]RecheckTarget{}
	var rawChanged, uncheckableChanged []string
	headMismatch := ""
	explicit := cleanPrefixes(req.TargetPaths)
	switch scene {
	case SceneChange:
		if len(explicit) == 0 && project.IsGitRepo {
			if gitChanged, err := detectGitChangedFiles(ctx, project.RootPath, req.BaseRef, req.HeadRef); err == nil {
				explicit = cleanPrefixes(gitChanged)
			}
		}
		rawChanged = slices.Clone(explicit)
		for _, p := range explicit {
			if scope.Allows(p, false) == nil {
				allowedSet[p] = true
			}
		}
		if project.IsGitRepo && strings.TrimSpace(req.BaseRef) != "" {
			headMismatch = verifyRevisionMatchesHeadRef(ctx, project.RootPath, req.HeadRef, bundle.Files)
			if headMismatch != "" {
				warnings = append(warnings, headMismatch)
			}
		}
	case SceneRecheck:
		for _, fid := range req.FindingIDs {
			var fp, vulnClass, symRef string
			var startLine, endLine int
			err := db.ReadDB().QueryRowContext(ctx, `SELECT o.file_path, o.start_line, o.end_line, f.vuln_class, COALESCE(o.symbol_ref,'')
				FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
				WHERE f.finding_id = ? AND f.project_id = ?
				ORDER BY o.updated_at DESC LIMIT 1`, fid, project.ProjectID).Scan(&fp, &startLine, &endLine, &vulnClass, &symRef)
			if err != nil {
				continue
			}
			if scope.Allows(fp, false) == nil {
				allowedSet[fp] = true
				recheckTargets[fp] = append(recheckTargets[fp], RecheckTarget{
					FindingID: fid, FilePath: fp, StartLine: startLine, EndLine: endLine,
					VulnClass: vulnClass, SymbolRef: symRef,
				})
			}
		}
	default:
		if len(explicit) > 0 {
			for _, f := range bundle.Files {
				if matchesAnyPrefix(f.Path, explicit) {
					allowedSet[f.Path] = true
				}
			}
		}
	}
	if scene == SceneChange && len(explicit) == 0 {
		warnings = append(warnings, "变更审计未发现有效的变更文件")
		return nil, recheckTargets, rawChanged, uncheckableChanged, headMismatch, warnings
	}
	if scene == SceneRecheck && len(allowedSet) == 0 {
		warnings = append(warnings, "历史问题复查未匹配到本项目的授权文件")
		return nil, recheckTargets, rawChanged, uncheckableChanged, headMismatch, warnings
	}
	var out []analyzer.FileProfile
	present := map[string]bool{}
	for _, f := range bundle.Files {
		if scope.Allows(f.Path, false) != nil {
			continue
		}
		if (scene == SceneChange || scene == SceneRecheck || len(explicit) > 0) && !allowedSet[f.Path] && !matchesAnyPrefix(f.Path, explicit) {
			continue
		}
		out = append(out, f)
		present[f.Path] = true
	}
	if scene == SceneChange {
		// 将目录目标展开为当前版本实际匹配到的授权文件清单；无任何匹配的条目（如已删除文件）原样保留在 rawChanged 与 uncheckableChanged。
		expandedSeen := map[string]bool{}
		expanded := []string{}
		for _, p := range rawChanged {
			matched := false
			for fp := range present {
				if fp == p || matchesAnyPrefix(fp, []string{p}) {
					matched = true
					if !expandedSeen[fp] {
						expandedSeen[fp] = true
						expanded = append(expanded, fp)
					}
				}
			}
			if !matched {
				if !expandedSeen[p] {
					expandedSeen[p] = true
					expanded = append(expanded, p)
				}
				uncheckableChanged = append(uncheckableChanged, p)
			}
		}
		slices.Sort(expanded)
		rawChanged = expanded
		if len(uncheckableChanged) > 0 {
			warnings = append(warnings, fmt.Sprintf("变更含 %d 个已删除或不可分析文件：%s", len(uncheckableChanged), strings.Join(uncheckableChanged, ", ")))
		}
	}
	if bundle.SemgrepSkippedReason != "" {
		warnings = append(warnings, "Semgrep 旁路未执行："+bundle.SemgrepSkippedReason)
	}
	return out, recheckTargets, rawChanged, uncheckableChanged, headMismatch, warnings
}

func verifyRevisionMatchesHeadRef(ctx context.Context, rootPath, headRef string, files []analyzer.FileProfile) string {
	if len(files) == 0 {
		return ""
	}
	ref := cmp.Or(strings.TrimSpace(headRef), "HEAD")
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return ""
	}
	// 使用单次 git diff 避免逐文件启动子进程，并忽略 Windows CRLF/LF 行尾差异误报。
	out, err := gitws.RunGit(ctx, gitBin, rootPath, "diff", "--ignore-cr-at-eol", "--name-only", ref)
	if err != nil {
		return fmt.Sprintf("revision_head_mismatch: failed to diff against %s", ref)
	}
	changed := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		p := normPath(strings.TrimRight(line, "\r"))
		if p != "" {
			changed[p] = true
		}
	}
	// 仅对已在 headRef 中跟踪但内容变更的文件报 mismatch，未纳入 Git 的新文件不再误报与 HEAD 不一致。
	for _, f := range files {
		if changed[normPath(f.Path)] {
			return fmt.Sprintf("revision_head_mismatch: %s content differs from %s", f.Path, ref)
		}
	}
	return ""
}

func detectGitChangedFiles(ctx context.Context, rootPath, baseRef, headRef string) ([]string, error) {
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return nil, err
	}
	var args []string
	if strings.TrimSpace(baseRef) != "" {
		head := cmp.Or(strings.TrimSpace(headRef), "HEAD")
		args = []string{"diff", "--name-only", strings.TrimSpace(baseRef) + "..." + head}
	} else {
		args = []string{"status", "--porcelain", "-uall"}
	}
	out, err := gitws.RunGit(ctx, gitBin, rootPath, args...)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		raw := strings.TrimRight(line, "\r")
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if strings.TrimSpace(baseRef) == "" && len(raw) > 3 {
			raw = strings.Trim(raw[3:], `"`)
			if _, after, ok := strings.Cut(raw, " -> "); ok {
				raw = strings.Trim(after, `"`)
			}
		}
		raw = strings.TrimSpace(raw)
		if raw != "" {
			files = append(files, raw)
		}
	}
	return files, nil
}

func buildWorkItems(ctx context.Context, db *store.DB, bundle *analyzer.StaticAnalysisBundle, graphCache *revisionGraphCache, files []analyzer.FileProfile, recheckTargets map[string][]RecheckTarget, bizPrefixes []string, bizDoc, scene string, skipTierC bool) []WorkItemPlan {
	objectives := extractAuditObjectives(bizDoc)
	bizFiles := map[string]bool{}
	for _, f := range files {
		if matchesAnyPrefix(f.Path, bizPrefixes) {
			bizFiles[normPath(f.Path)] = true
		}
	}
	var sharedHubs []SecurityHubSummary
	if graphCache != nil {
		sharedHubs = graphCache.securityHubs
	}

	var out []WorkItemPlan
	for _, f := range files {
		bizWeight := 0.0
		if bizFiles[normPath(f.Path)] {
			bizWeight = 1.0
		}
		targets := recheckTargets[f.Path]
		firstRecheckID := ""
		if len(targets) > 0 {
			firstRecheckID = targets[0].FindingID
		}
		isLarge := f.Lines > LargeFileLineLimit || len(f.Entrypoints) > LargeFileEntryLimit
		if !isLarge || len(f.Entrypoints) == 0 {
			risk := computeRiskScore(f, f.TaintPaths, f.DangerousSinks, f.SemgrepHits, bizWeight)
			tier := classifyTier(risk, bizWeight, scene)
			skip := ""
			if skipTierC && tier == "C" {
				skip = "low_risk_tier_c_skipped"
			}
			fallback := ""
			if isLarge && len(f.Entrypoints) == 0 {
				fallback = "large_file_without_entrypoints"
			}
			var crossRefs []CrossFileSymbolRef
			var related []string
			if graphCache != nil {
				crossRefs = graphCache.crossFileContextFor(f.Path, nil)
				if scene == SceneBusiness || bizWeight > 0 {
					related = graphCache.businessRelatedFiles(f.Path, bizFiles, crossRefs)
				}
			}
			out = append(out, WorkItemPlan{
				FilePath: f.Path, Tier: tier, RiskScore: risk.Total, Risk: risk, SkipReason: skip,
				Brief: WorkItemBrief{
					FilePath: f.Path, FileHash: f.FileHash, Language: f.Language, Lines: f.Lines,
					CrossFileContext: crossRefs, SharedSecurityHubs: sharedHubs,
					RelatedFiles: related, AuditObjectives: objectives,
					Entrypoints: f.Entrypoints, DangerousSinks: f.DangerousSinks, TaintPaths: f.TaintPaths,
					SemgrepHits: f.SemgrepHits, RegexHits: f.RegexHits, BusinessDoc: bizDoc,
					Risk: risk, Tier: tier, RecheckFindingID: firstRecheckID, RecheckTargets: targets, SplitFallbackMsg: fallback,
				},
			})
			continue
		}

		// 大文件按入口函数 + 同文件直接调用子函数簇二次切片，保证所有入口均被覆盖，并附带跨文件 1 跳上下文。
		for _, ep := range f.Entrypoints {
			cluster := loadLocalCalleeCluster(ctx, db, bundle.RevisionID, f.Path, ep.SymbolRef)
			subTaints := filterTaintsForCluster(f.TaintPaths, cluster)
			subSinks := filterSinksForCluster(f.DangerousSinks, cluster)
			subRisk := computeRiskScore(f, subTaints, subSinks, f.SemgrepHits, bizWeight)
			tier := classifyTier(subRisk, bizWeight, scene)
			skip := ""
			if skipTierC && tier == "C" {
				skip = "low_risk_tier_c_skipped"
			}
			clusterNames := slices.Collect(func(yield func(string) bool) {
				for sym := range cluster {
					if !yield(sym) {
						return
					}
				}
			})
			slices.Sort(clusterNames)
			var crossRefs []CrossFileSymbolRef
			var related []string
			if graphCache != nil {
				crossRefs = graphCache.crossFileContextFor(f.Path, cluster)
				if scene == SceneBusiness || bizWeight > 0 {
					related = graphCache.businessRelatedFiles(f.Path, bizFiles, crossRefs)
				}
			}
			out = append(out, WorkItemPlan{
				FilePath: f.Path, EntrySymbol: ep.SymbolRef, Tier: tier, RiskScore: subRisk.Total, Risk: subRisk, SkipReason: skip,
				Brief: WorkItemBrief{
					FilePath: f.Path, FileHash: f.FileHash, Language: f.Language, Lines: f.Lines,
					EntrySymbol: ep.SymbolRef, ClusterSymbols: clusterNames,
					CrossFileContext: crossRefs, SharedSecurityHubs: sharedHubs,
					RelatedFiles: related, AuditObjectives: objectives,
					Entrypoints: []analyzer.SymbolLoc{ep}, DangerousSinks: subSinks, TaintPaths: subTaints,
					SemgrepHits: f.SemgrepHits, RegexHits: f.RegexHits, BusinessDoc: bizDoc,
					Risk: subRisk, Tier: tier, RecheckFindingID: firstRecheckID, RecheckTargets: targets, SplitFromLarge: true,
				},
			})
		}
	}
	slices.SortFunc(out, func(a, b WorkItemPlan) int {
		if ta, tb := tierRank(a.Tier), tierRank(b.Tier); ta != tb {
			return ta - tb
		}
		if a.RiskScore != b.RiskScore {
			if a.RiskScore > b.RiskScore {
				return -1
			}
			return 1
		}
		if a.FilePath != b.FilePath {
			return strings.Compare(a.FilePath, b.FilePath)
		}
		return strings.Compare(a.EntrySymbol, b.EntrySymbol)
	})
	return out
}

func computeRiskScore(f analyzer.FileProfile, taints []analyzer.TaintPath, sinks []analyzer.SinkHit, semgrep []sandbox.StaticSignal, bizWeight float64) RiskBreakdown {
	unsan := 0
	for _, t := range taints {
		if !t.Sanitized {
			unsan++
		}
	}
	semHigh := 0
	for _, s := range semgrep {
		sev := strings.ToUpper(s.Severity)
		if sev == "ERROR" || sev == "HIGH" || sev == "CRITICAL" {
			semHigh++
		}
	}
	reachScore := 0.0
	if f.AttackerReachable {
		dist := max(f.MinEntryDistance, 0)
		reachScore = 30.0 / (1.0 + float64(dist)*0.3)
	}
	taintScore := 25.0 * float64(min(unsan, 3)) / 3.0
	sinkScore := 15.0 * float64(min(len(sinks), 5)) / 5.0
	semScore := 15.0 * float64(min(semHigh, 3)) / 3.0
	bizScore := 15.0 * bizWeight
	total := math.Round((reachScore+taintScore+sinkScore+semScore+bizScore)*100) / 100
	return RiskBreakdown{
		ReachabilityScore: math.Round(reachScore*100) / 100,
		TaintScore:        math.Round(taintScore*100) / 100,
		SinkScore:         math.Round(sinkScore*100) / 100,
		SemgrepScore:      math.Round(semScore*100) / 100,
		BusinessScore:     math.Round(bizScore*100) / 100,
		Total:             total,
		MinEntryDistance:  f.MinEntryDistance,
		AttackerReachable: f.AttackerReachable,
		UnsanitizedTaints: unsan,
		DangerousSinks:    len(sinks),
		SemgrepHighs:      semHigh,
		BusinessWeight:    bizWeight,
	}
}

func classifyTier(r RiskBreakdown, bizWeight float64, scene string) string {
	if r.Total >= 50 || r.UnsanitizedTaints > 0 || r.SemgrepHighs > 0 {
		return "A"
	}
	// 规格 02：C 档必须不可达且低分；任何攻击者可达或入口文件至少入 B 档。
	if r.Total >= 20 || r.AttackerReachable || bizWeight > 0 || scene == SceneChange {
		return "B"
	}
	return "C"
}

func loadLocalCalleeCluster(ctx context.Context, db *store.DB, revisionID, filePath, entryRef string) map[string]bool {
	cluster := map[string]bool{entryRef: true}
	if db == nil {
		return cluster
	}
	edges, err := analyzer.GetCallees(ctx, db, revisionID, entryRef, 2)
	if err != nil {
		return cluster
	}
	for _, e := range edges {
		if e.CalleePath == filePath {
			cluster[e.CalleeRef] = true
		}
	}
	return cluster
}

func filterTaintsForCluster(in []analyzer.TaintPath, cluster map[string]bool) []analyzer.TaintPath {
	out := []analyzer.TaintPath{}
	for _, t := range in {
		if cluster[t.FuncSymbol] {
			out = append(out, t)
		}
	}
	return out
}

func filterSinksForCluster(in []analyzer.SinkHit, cluster map[string]bool) []analyzer.SinkHit {
	out := []analyzer.SinkHit{}
	for _, s := range in {
		if cluster[s.FuncSymbol] {
			out = append(out, s)
		}
	}
	return out
}

var businessPathRE = regexp.MustCompile(`[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+/?|\b[A-Za-z][A-Za-z0-9_.-]+/`)

func mergeBusinessContext(explicitDoc, l3Doc string) string {
	exp := strings.TrimSpace(explicitDoc)
	l3 := strings.TrimSpace(l3Doc)
	switch {
	case exp != "" && l3 != "":
		return exp + "\n\n[项目已激活 L3 业务知识]\n" + l3
	case exp != "":
		return exp
	default:
		return l3
	}
}

func extractBusinessPrefixes(explicit []string, doc string) []string {
	out := cleanPrefixes(explicit)
	for _, match := range businessPathRE.FindAllString(doc, -1) {
		norm := strings.ReplaceAll(strings.TrimPrefix(match, "./"), "\\", "/")
		lower := strings.ToLower(norm)
		if norm == "" || strings.HasPrefix(lower, "http") || lower == "ftp/" || slices.Contains(out, norm) {
			continue
		}
		out = append(out, norm)
	}
	return out
}

func cleanPrefixes(in []string) []string {
	out := []string{}
	for _, raw := range in {
		norm := strings.ReplaceAll(strings.TrimPrefix(strings.TrimSpace(raw), "./"), "\\", "/")
		if norm != "" && !slices.Contains(out, norm) {
			out = append(out, norm)
		}
	}
	return out
}

func matchesAnyPrefix(path string, prefixes []string) bool {
	norm := strings.ReplaceAll(path, "\\", "/")
	for _, p := range prefixes {
		clean := strings.TrimSuffix(p, "/")
		if clean != "" && (norm == clean || strings.HasPrefix(norm, clean+"/")) {
			return true
		}
	}
	return false
}

func assemblePreview(bundle *analyzer.StaticAnalysisBundle, scene string, targetFiles []analyzer.FileProfile, warnings []string, items []WorkItemPlan) *AuditPreview {
	p := &AuditPreview{
		ProjectID: bundle.ProjectID, RevisionID: bundle.RevisionID, Scene: scene,
		FileCount: len(targetFiles), SkippedFiles: bundle.SkippedFiles,
		SemgrepSkippedReason: bundle.SemgrepSkippedReason,
		Warnings:             warnings, Items: items,
	}
	// 局部审计统计严格取实际选中的 targetFiles，绝不混入全项目计数。
	for _, f := range targetFiles {
		p.TotalEntrypoints += len(f.Entrypoints)
		p.TotalSinks += len(f.DangerousSinks)
		p.TotalSemgrepHits += len(f.SemgrepHits)
		for _, tp := range f.TaintPaths {
			if !tp.Sanitized {
				p.TotalUnsanitized++
			}
		}
	}
	for _, item := range items {
		switch item.Tier {
		case "A":
			p.TierACount++
		case "B":
			p.TierBCount++
		default:
			p.TierCCount++
		}
	}
	if p.Warnings == nil {
		p.Warnings = []string{}
	}
	return p
}

func tierRank(tier string) int {
	switch tier {
	case "A":
		return 0
	case "B":
		return 1
	default:
		return 2
	}
}
