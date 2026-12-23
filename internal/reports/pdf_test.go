package reports

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportPDFViaWebView2ChineseAndMultipage(t *testing.T) {
	ctx := t.Context()
	f := setupFixture(t, true)
	rep, err := PublishReport(ctx, f.db, f.taskID, "local-operator")
	if err != nil {
		t.Fatal(err)
	}
	// 追加多条长说明正式问题，确认多页分页渲染与中文输出均真实生成 PDF。
	manifest := rep.Manifest
	for i := range 12 {
		item := manifest.FormalFindings[0]
		item.OccurrenceID = item.OccurrenceID + "-PAGE-" + strings.Repeat("A", 1) + string(rune('0'+(i%10)))
		item.Title = "中文安全漏洞分页测试标题：缓冲区越界与命令注入风险说明"
		item.CodeSnippet = strings.Repeat("line: 检查输入长度与参数化调用 // 中文注释\n", 18)
		manifest.FormalFindings = append(manifest.FormalFindings, item)
	}

	htmlBytes, err := RenderReport(manifest, FormatHTML, AudienceDev, false)
	if err != nil {
		t.Fatal(err)
	}

	outPDF := filepath.Join(t.TempDir(), "审计报告-开发视图.pdf")
	if err := ExportPDFViaWebView2(ctx, htmlBytes, outPDF); err != nil {
		t.Fatalf("ExportPDFViaWebView2: %v", err)
	}
	data, err := os.ReadFile(outPDF)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		t.Fatalf("expected %%PDF- header, got %q", string(data[:min(16, len(data))]))
	}
	pages := countPDFPages(data)
	if pages < 2 {
		t.Fatalf("expected multipage PDF (>=2 pages), got %d (size=%d bytes)", pages, len(data))
	}
	if !bytes.Contains(data, []byte("/Font")) {
		t.Fatal("expected embedded/referenced /Font objects in generated PDF")
	}
	t.Logf("WebView2 PDF OK: %d bytes, %d pages", len(data), pages)

	// 验证经 ExportReport 走同一脱敏 HTML -> PDF 链路，且失败路径不损原报告。
	policy := RedactionPolicy{MaskLocalPaths: true, MaskCodeSnippets: true, MaskSensitiveIDs: true}
	goodPDF := filepath.Join(t.TempDir(), "redacted.pdf")
	rec, err := ExportReport(ctx, f.db, ExportRequest{
		ProjectID: f.projID, ReportID: rep.ReportID, Format: FormatPDF, Audience: AudienceExec,
		OutPath: goodPDF, Redaction: policy, PDFRenderer: ExportPDFViaWebView2,
	})
	if err != nil || rec.Status != "succeeded" || rec.Bytes == 0 {
		t.Fatalf("ExportReport pdf failed: rec=%+v err=%v", rec, err)
	}

	// 目标是目录时必须安全报错并记入 exports_json(status='failed')，原报告和其他格式不受影响。
	badPDF := t.TempDir()
	failRec, err := ExportReport(ctx, f.db, ExportRequest{
		ProjectID: f.projID, ReportID: rep.ReportID, Format: FormatPDF, Audience: AudienceDev,
		OutPath: badPDF, PDFRenderer: ExportPDFViaWebView2,
	})
	if err == nil || failRec == nil || failRec.Status != "failed" {
		t.Fatalf("expected failed pdf record for dir path, got rec=%+v err=%v", failRec, err)
	}

	// 验证 model_calls 仍为 0。
	var calls int
	if err := f.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls`).Scan(&calls); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("expected 0 model_calls, got %d", calls)
	}
}

func countPDFPages(data []byte) int {
	// 统计 "/Type /Page" 或 "/Type/Page"，排除 "/Type /Pages"。
	count := 0
	for _, needle := range [][]byte{[]byte("/Type /Page"), []byte("/Type/Page")} {
		rest := data
		for {
			idx := bytes.Index(rest, needle)
			if idx < 0 {
				break
			}
			after := idx + len(needle)
			if after >= len(rest) || (rest[after] != 's' && (rest[after] == '\n' || rest[after] == '\r' || rest[after] == ' ' || rest[after] == '/' || rest[after] == '>')) {
				count++
			}
			rest = rest[after:]
		}
	}
	return count
}
