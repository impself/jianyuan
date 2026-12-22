package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"yuanjian/internal/knowledge"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// KnowledgeService 对外提供 L2–L4 知识库发现、创建、核对、检索、批量待办审批、离线重建与脱敏全局提升。
type KnowledgeService struct {
	db      *store.DB
	dataDir string
}

func NewKnowledgeService(db *store.DB, dataDir string) *KnowledgeService {
	return &KnowledgeService{db: db, dataDir: dataDir}
}

// CreateKnowledgeInput 描述用户手工新增的第一条项目知识草案。
type CreateKnowledgeInput struct {
	ProjectID string              `json:"project_id"`
	Layer     string              `json:"layer"`
	Title     string              `json:"title"`
	Body      string              `json:"body"`
	Bindings  []knowledge.Binding `json:"bindings"`
}

func (s *KnowledgeService) ListPendingKnowledge(ctx context.Context, projectID string) ([]knowledge.Entry, error) {
	return knowledge.ListEntries(ctx, s.db, projectID, []string{"candidate", "stale"})
}

func (s *KnowledgeService) ListActiveKnowledge(ctx context.Context, projectID string) ([]knowledge.Entry, error) {
	return knowledge.ListEntries(ctx, s.db, projectID, []string{"active"})
}

func (s *KnowledgeService) SearchKnowledge(ctx context.Context, projectID string, layers []string, query string, limit int) ([]knowledge.Snippet, error) {
	return knowledge.SearchActive(ctx, s.db, projectID, layers, query, limit)
}

// DiscoverProjectKnowledge 扫描项目 .yuanjian/knowledge 与 docs 目录中带合法 Frontmatter 的 Markdown 原件并登记为候选。
func (s *KnowledgeService) DiscoverProjectKnowledge(ctx context.Context, projectID string) ([]knowledge.Entry, error) {
	return knowledge.DiscoverProjectMarkdown(ctx, s.db, projectID)
}

// CreateProjectKnowledge 在项目 .yuanjian/knowledge 目录写入带 Frontmatter 的 Markdown 原件并登记为 candidate。
func (s *KnowledgeService) CreateProjectKnowledge(ctx context.Context, input CreateKnowledgeInput) (*knowledge.Entry, error) {
	project, err := s.db.GetProject(ctx, input.ProjectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	if scope.Allows(".yuanjian/knowledge", true) != nil {
		return nil, workspace.ErrPathDenied
	}
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return nil, errors.New("app: knowledge title is required")
	}
	baseDir := filepath.Join(scope.RootPath(), ".yuanjian", "knowledge")
	pid := project.ProjectID
	return knowledge.SaveEntry(ctx, s.db, baseDir, &pid, &knowledge.Document{
		Layer:    input.Layer,
		Scope:    "project",
		Title:    title,
		Bindings: input.Bindings,
		Body:     input.Body,
	}, "candidate")
}

func (s *KnowledgeService) GetKnowledgeDetail(ctx context.Context, projectID, entryID string) (*knowledge.EntryDetail, error) {
	return knowledge.GetEntryDetail(ctx, s.db, projectID, entryID)
}

func (s *KnowledgeService) UpdateKnowledgeMarkdown(ctx context.Context, projectID, entryID, markdown string) (*knowledge.Entry, error) {
	return knowledge.UpdateEntryMarkdown(ctx, s.db, projectID, entryID, []byte(markdown))
}

func (s *KnowledgeService) BatchDecideKnowledge(ctx context.Context, projectID string, decisions []knowledge.Decision) error {
	return knowledge.BatchDecide(ctx, s.db, projectID, decisions)
}

// RebuildKnowledgeIndex 先发现项目中新增或已编辑的 Markdown 原件，再离线重建 FTS5 active 索引。
func (s *KnowledgeService) RebuildKnowledgeIndex(ctx context.Context, projectID string) error {
	if _, err := knowledge.DiscoverProjectMarkdown(ctx, s.db, projectID); err != nil {
		return err
	}
	return knowledge.RebuildFTSIndex(ctx, s.db, projectID)
}

func (s *KnowledgeService) PreviewGlobalPromotion(ctx context.Context, projectID, entryID string) (*knowledge.PromotionPreview, error) {
	return knowledge.PreviewGlobalPromotion(ctx, s.db, projectID, entryID)
}

func (s *KnowledgeService) PromoteKnowledgeToGlobal(ctx context.Context, projectID, entryID string) (*knowledge.Entry, error) {
	return knowledge.PromoteToGlobal(ctx, s.db, projectID, filepath.Join(s.dataDir, "knowledge"), entryID)
}
