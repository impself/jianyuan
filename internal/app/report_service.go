package app

import (
	"context"

	"yuanjian/internal/reports"
	"yuanjian/internal/store"
)

// ReportService 向桌面端暴露不可变冻结报告发布、版本列表、脱敏预览与五格式同源导出（含 WebView2 PDF）。
type ReportService struct {
	db *store.DB
}

func NewReportService(db *store.DB) *ReportService {
	return &ReportService{db: db}
}

func (s *ReportService) PublishReport(ctx context.Context, auditTaskID, actor string) (*reports.PublishedReport, error) {
	return reports.PublishReport(ctx, s.db, auditTaskID, actor)
}

func (s *ReportService) ListReports(ctx context.Context, projectID string) ([]reports.ReportSummary, error) {
	return reports.ListReports(ctx, s.db, projectID)
}

func (s *ReportService) GetReport(ctx context.Context, projectID, reportID string) (*reports.PublishedReport, error) {
	return reports.GetReport(ctx, s.db, projectID, reportID)
}

func (s *ReportService) PreviewRedaction(ctx context.Context, projectID, reportID string, policy reports.RedactionPolicy) (*reports.RedactionPreview, error) {
	return reports.PreviewRedactionForReport(ctx, s.db, projectID, reportID, policy)
}

func (s *ReportService) ExportReport(ctx context.Context, req reports.ExportRequest) (*reports.ExportRecord, error) {
	req.PDFRenderer = reports.ExportPDFViaWebView2
	return reports.ExportReport(ctx, s.db, req)
}
