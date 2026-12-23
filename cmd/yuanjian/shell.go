package main

import (
	"github.com/wailsapp/wails/v3/pkg/application"

	"yuanjian/internal/app"
)

// ShellService 把只有桌面壳才需要的能力交给前端：系统目录选择框、事件流令牌与应用版本。
type ShellService struct {
	events *app.EventServer
	wails  *application.App
	window application.Window
}

func (s *ShellService) attach(wailsApp *application.App, window application.Window) {
	s.wails, s.window = wailsApp, window
}

// AppVersion 返回应用版本，显示在顶部状态栏。
func (s *ShellService) AppVersion() string { return appVersion }

// EventToken 返回回环事件流的会话令牌。
func (s *ShellService) EventToken() string { return s.events.Token }

// EventURL 提供可实时发送数据的 HTTP 入口；Windows 的资源处理器会等待整个响应完成。
func (s *ShellService) EventURL() string { return s.events.URL }

// ChooseFolder 弹出系统目录选择框并返回选中的路径；用户取消时返回空字符串。
func (s *ShellService) ChooseFolder() (string, error) {
	return s.wails.Dialog.OpenFile().
		CanChooseFiles(false).
		CanChooseDirectories(true).
		SetTitle("选择要打开的项目文件夹").
		AttachToWindow(s.window).
		PromptForSingleSelection()
}

// ChooseSaveFile 弹出系统文件保存对话框并返回目标路径；用户取消时返回空字符串。
func (s *ShellService) ChooseSaveFile(defaultName, format string) (string, error) {
	dlg := s.wails.Dialog.SaveFile().
		SetFilename(defaultName).
		CanCreateDirectories(true).
		AttachToWindow(s.window)
	switch format {
	case "json":
		dlg.AddFilter("JSON 报告 (*.json)", "*.json")
	case "sarif":
		dlg.AddFilter("SARIF 2.1.0 报告 (*.sarif;*.json)", "*.sarif;*.json")
	case "markdown":
		dlg.AddFilter("Markdown 报告 (*.md)", "*.md")
	case "html":
		dlg.AddFilter("HTML 报告 (*.html)", "*.html")
	case "pdf":
		dlg.AddFilter("PDF 报告 (*.pdf)", "*.pdf")
	}
	return dlg.PromptForSingleSelection()
}
