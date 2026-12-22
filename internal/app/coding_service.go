package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/coding"
	"yuanjian/internal/gitws"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// CodingService 为前端编码工作台提供上下文排序预览与用户忽略路径管理。
// 内部 FeatureFlags 仅保留在 Go 端，不暴露给普通用户界面。
type CodingService struct {
	db      *store.DB
	flags   coding.FeatureFlags
	signals *coding.SignalStore
	gitMgr  *gitws.Manager
	vault   *secrets.Vault
}

func NewCodingService(db *store.DB, flags coding.FeatureFlags) *CodingService {
	return &CodingService{db: db, flags: flags, signals: coding.NewSignalStore()}
}

// SetSignalStore 让 CodingService 与 ChatService 共享同一份内存覆盖率信号存储。
//
//wails:ignore
func (s *CodingService) SetSignalStore(signals *coding.SignalStore) {
	if signals != nil {
		s.signals = signals
	}
}

// SetWorktreeManager 注入 Worktree 管理器以创建大扫除隔离清理任务。
//
//wails:ignore
func (s *CodingService) SetWorktreeManager(gitMgr *gitws.Manager) {
	s.gitMgr = gitMgr
}

// SetVault 注入 Windows DPAPI 密钥库以加密托管托管平台 PR Token。
//
//wails:ignore
func (s *CodingService) SetVault(vault *secrets.Vault) {
	s.vault = vault
}

// ContextFilterPreview 是上下文净化状态条所需的脱敏统计与清单。
type ContextFilterPreview struct {
	ProjectID          string                `json:"project_id"`
	RevisionID         string                `json:"revision_id"`
	ActiveFiles        []coding.FileSlice    `json:"active_files"`
	DeprioritizedItems []coding.FilteredItem `json:"deprioritized_items"`
	IgnoredByUser      []string              `json:"ignored_by_user"`
	FilteredDenied     []string              `json:"filtered_denied"`
	DeniedPaths        []string              `json:"denied_paths"`
	ContextIgnorePaths []string              `json:"context_ignore_paths"`
	TotalEstTokens     int                   `json:"total_est_tokens"`
	Bypassed           bool                  `json:"bypassed"`
}

// PreviewContextFilter 返回当前项目最新版本的排序降权、忽略路径与禁读目录预览。
func (s *CodingService) PreviewContextFilter(ctx context.Context, projectID, query string, mentionedPaths []string) (*ContextFilterPreview, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	preview := &ContextFilterPreview{
		ProjectID:          project.ProjectID,
		ActiveFiles:        []coding.FileSlice{},
		DeprioritizedItems: []coding.FilteredItem{},
		IgnoredByUser:      []string{},
		FilteredDenied:     []string{},
		DeniedPaths:        nonNilSlice(project.DeniedPaths),
		ContextIgnorePaths: nonNilSlice(project.ContextIgnorePaths),
		Bypassed:           !s.flags.EnableContextRanking,
	}
	revision, err := s.db.LatestRevision(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return preview, nil
	}
	if err != nil {
		return nil, err
	}
	preview.RevisionID = revision.RevisionID
	if s.flags.EnableContextRanking {
		if err := analyzer.EnsureCallGraph(ctx, s.db, projectID, revision.RevisionID); err != nil {
			return nil, err
		}
	}
	bundle, err := coding.BuildContext(ctx, coding.ContextRequest{
		DB:             s.db,
		ProjectID:      projectID,
		RevisionID:     revision.RevisionID,
		Query:          query,
		MentionedPaths: mentionedPaths,
		Flags:          s.flags,
		Signals:        s.signals.Get(projectID),
	})
	if err != nil {
		return nil, err
	}
	preview.ActiveFiles = bundle.ActiveFiles
	preview.DeprioritizedItems = bundle.DeprioritizedItems
	preview.IgnoredByUser = bundle.IgnoredByUser
	preview.FilteredDenied = bundle.FilteredDenied
	preview.TotalEstTokens = bundle.TotalEstTokens
	preview.Bypassed = bundle.Bypassed
	return preview, nil
}

// CoverageSignalSummary 描述当前项目已导入的覆盖率正向加权信息。
type CoverageSignalSummary struct {
	Source      string `json:"source"`
	FileCount   int    `json:"file_count"`
	SymbolCount int    `json:"symbol_count"`
}

// ImportCoverageSignals 从当前项目工作区安全路径读取覆盖率文件（json/pytest-cov/gocover/lcov）并设为正向加权。
func (s *CodingService) ImportCoverageSignals(ctx context.Context, projectID, relPath string) (*CoverageSignalSummary, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	safePath, err := workspace.ResolveSafePath(scope, relPath)
	if err != nil {
		return nil, err
	}
	sig, err := coding.ImportCoverageSignals(safePath)
	if err != nil {
		return nil, err
	}
	s.signals.Set(projectID, sig)
	return &CoverageSignalSummary{
		Source:      sig.Source,
		FileCount:   len(sig.Files),
		SymbolCount: len(sig.Symbols),
	}, nil
}

// ClearCoverageSignals 清除当前项目已导入的内存覆盖率加权。
func (s *CodingService) ClearCoverageSignals(projectID string) {
	s.signals.Set(projectID, nil)
}

// GetCoverageSignalSummary 返回当前项目已导入的覆盖率加权摘要（未导入则返回 nil）。
func (s *CodingService) GetCoverageSignalSummary(projectID string) *CoverageSignalSummary {
	sig := s.signals.Get(projectID)
	if sig == nil {
		return nil
	}
	return &CoverageSignalSummary{
		Source:      sig.Source,
		FileCount:   len(sig.Files),
		SymbolCount: len(sig.Symbols),
	}
}

// UpdateContextIgnorePaths 校验并持久化用户手工忽略的检索路径（不影响安全禁读红线）。
func (s *CodingService) UpdateContextIgnorePaths(ctx context.Context, projectID string, ignorePaths []string) ([]string, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	cleaned := cleanPathList(ignorePaths)
	if _, err := workspace.NewScope(project.RootPath, []string{"."}, cleaned); err != nil {
		return nil, err
	}
	project.ContextIgnorePaths = cleaned
	if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		return s.db.UpdateProject(ctx, tx, project)
	}); err != nil {
		return nil, err
	}
	return slices.Clone(cleaned), nil
}

// ScanTechnicalDebt 对当前项目最新版本执行只读代码库大扫除（绝不自动删改文件）。
func (s *CodingService) ScanTechnicalDebt(ctx context.Context, projectID string) (*coding.CleanupReport, error) {
	rev, err := s.db.LatestRevision(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if err := analyzer.EnsureCallGraph(ctx, s.db, projectID, rev.RevisionID); err != nil {
		return nil, err
	}
	return coding.ScanTechnicalDebt(ctx, s.db, projectID, rev.RevisionID)
}

// CreateCleanupTask 按用户勾选的大扫除线索创建单个隔离 Worktree 清理任务（绝不直接修改原目录）。
func (s *CodingService) CreateCleanupTask(ctx context.Context, projectID string, clues []coding.CleanupClue) (id string, err error) {
	if s.gitMgr == nil {
		return "", errors.New("app: worktree manager is unavailable")
	}
	if len(clues) == 0 {
		return "", errors.New("app: select at least one cleanup clue")
	}
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return "", err
	}
	report, err := s.ScanTechnicalDebt(ctx, projectID)
	if err != nil {
		return "", err
	}
	selected := make(map[string][]coding.CleanupClue)
	for _, clue := range clues {
		if !slices.Contains(report.Clues, clue) {
			return "", fmt.Errorf("app: 请重新扫描并选择当前版本的清理线索: %s", clue.Path)
		}
		selected[clue.Path] = append(selected[clue.Path], clue)
	}
	rev, err := s.db.GetRevision(ctx, report.RevisionID)
	if err != nil {
		return "", err
	}
	cfgBytes, err := json.Marshal(map[string]any{"cleanup_clues": clues})
	if err != nil {
		return "", err
	}
	task := &store.Task{
		ProjectID:  projectID,
		RevisionID: rev.RevisionID,
		BaseRevID:  &rev.RevisionID,
		Kind:       "deadcode_cleanup",
		State:      "running",
		ConfigJSON: cfgBytes,
	}
	if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		return s.db.CreateTask(ctx, tx, task)
	}); err != nil {
		return "", err
	}
	lease, err := s.gitMgr.AcquireLease(ctx, projectID, task.TaskID, rev.RevisionID)
	defer func() {
		if err == nil {
			return
		}
		cleanup := context.WithoutCancel(ctx)
		if lease != nil {
			err = errors.Join(err, s.gitMgr.ReleaseLease(cleanup, projectID, task.TaskID))
		}
		now := time.Now().UnixMilli()
		task.State, task.EndedAt = "failed", &now
		err = errors.Join(err, s.db.WriteTx(cleanup, func(tx *sql.Tx) error {
			return s.db.UpdateTask(cleanup, tx, task)
		}))
	}()
	if err != nil {
		return "", err
	}
	if err := s.prepareCleanup(ctx, project, rev, lease.WorktreePath, selected); err != nil {
		return "", err
	}
	diff, err := s.gitMgr.WorktreeDiff(ctx, projectID, task.TaskID)
	if err != nil {
		return "", err
	}
	if len(diff) == 0 {
		return "", errors.New("app: 所选线索未产生清理差异")
	}
	task.State = "waiting_approval"
	if err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := s.db.UpdateTask(ctx, tx, task); err != nil {
			return err
		}
		payload, mErr := json.Marshal(fmt.Sprintf("已登记 %d 条大扫除待审批线索（仅隔离 Worktree）", len(clues)))
		if mErr != nil {
			return mErr
		}
		return s.db.AppendTaskEvent(ctx, tx, &store.TaskEvent{
			TaskID: task.TaskID, Seq: 1, Kind: "approval_needed", PayloadJSON: payload,
		})
	}); err != nil {
		return "", err
	}
	return task.TaskID, nil
}

func (s *CodingService) prepareCleanup(ctx context.Context, project *store.Project, rev *store.Revision, root string, selected map[string][]coding.CleanupClue) error {
	manifest, err := workspace.ReadManifest(ctx, s.db, rev)
	if err != nil {
		return err
	}
	files := make(map[string]string, len(manifest))
	for _, f := range manifest {
		files[f.Path] = f.SHA256
	}
	scope, err := workspace.NewScope(root, project.AllowedPaths, project.DeniedPaths)
	if err != nil {
		return err
	}
	wtRoot, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer wtRoot.Close()
	for path, clues := range selected {
		raw, err := workspace.ReadAllowedFile(scope.WithRevisionFiles(files), path, 2<<20)
		if err != nil {
			return err
		}
		rel := filepath.FromSlash(path)
		if slices.ContainsFunc(clues, func(c coding.CleanupClue) bool { return c.Category == "orphan_file" }) {
			if err := wtRoot.Remove(rel); err != nil {
				return err
			}
			continue
		}
		lines := slices.Collect(strings.Lines(string(raw)))
		for _, clue := range clues {
			var start, end int
			if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT start_line, end_line FROM symbols
				WHERE revision_id=? AND path=? AND symbol_ref=?`, rev.RevisionID, path, clue.SymbolRef).Scan(&start, &end); err != nil {
				return err
			}
			if start < 1 || end < start || end > len(lines) {
				return workspace.ErrRevisionMismatch
			}
			clear(lines[start-1 : end])
		}
		if err := wtRoot.WriteFile(rel, []byte(strings.Join(lines, "")), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func cleanPathList(entries []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, raw := range entries {
		norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out
}

func nonNilSlice(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return slices.Clone(in)
}

var mentionPattern = regexp.MustCompile(`@([^\s@,，。；;：:！!？?（）()\[\]{}"'` + "`" + `]+)`)

func extractMentions(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, match := range mentionPattern.FindAllStringSubmatch(text, -1) {
		rel := strings.TrimRight(match[1], ".")
		if rel == "" || seen[rel] {
			continue
		}
		seen[rel] = true
		out = append(out, rel)
	}
	return out
}

func formatContextMap(bundle *coding.ContextBundle) string {
	if bundle == nil || bundle.Bypassed || len(bundle.ActiveFiles) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nRanked context map (read_file remains authoritative; lower-ranked symbols remain searchable):")
	const maxFiles = 20
	for i, file := range bundle.ActiveFiles {
		if i >= maxFiles {
			break
		}
		b.WriteString("\n- ")
		b.WriteString(file.Path)
		if file.Reason != "" {
			b.WriteString(" [")
			b.WriteString(file.Reason)
			b.WriteString("]")
		}
		if len(file.Symbols) > 0 {
			b.WriteString(": ")
			const maxSyms = 6
			for j, sym := range file.Symbols {
				if j >= maxSyms {
					break
				}
				if j > 0 {
					b.WriteString(", ")
				}
				_, short, ok := strings.Cut(sym.SymbolRef, "::")
				if ok {
					b.WriteString(short)
				} else {
					b.WriteString(sym.SymbolRef)
				}
			}
		}
	}
	return b.String()
}

func formatKnowledgeBlock(l2, l3l4 []coding.KnowledgeSnippet) string {
	if len(l2) == 0 && len(l3l4) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nActive project knowledge:")
	for _, item := range l2 {
		b.WriteString("\n- [")
		b.WriteString(item.Layer)
		b.WriteString("] ")
		b.WriteString(item.Title)
		b.WriteString(": ")
		b.WriteString(item.Content)
	}
	for _, item := range l3l4 {
		b.WriteString("\n- [")
		b.WriteString(item.Layer)
		b.WriteString("] ")
		b.WriteString(item.Title)
		b.WriteString(": ")
		b.WriteString(item.Content)
	}
	return b.String()
}
