//go:build !windows

package reports

import (
	"context"
	"errors"
)

// ExportPDFViaWebView2 仅在 Windows（WebView2 Runtime）下支持。
func ExportPDFViaWebView2(context.Context, []byte, string) error {
	return errors.New("reports: WebView2 PDF export is only supported on Windows")
}
