// 发给 runner 的文本的尺寸与编码约束：过大的工具结果转存成 Artifact 只发预览，工具失败的错误文本
// 整理成一定能编码的形式，pi-runner 的 stderr 只留末尾若干字节。进程与轮次的状态机在 worker.go。

package piworker

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	toolResultInlineMax = 256 << 10 // 工具结果超过它就转存 Artifact，只给模型发预览
	toolResultPreview   = 8 << 10   // 转存时随 tool_result 发给模型的预览上限
	artifactKindLog     = "log"     // 规格 04 中 artifacts.kind 的取值
	stderrTailBytes     = 8 << 10
)

// offload 把过大的工具结果原样存成 Artifact 并返回 artifact_id；绝不把超长内容写进协议帧。
func (w *Worker) offload(ctx context.Context, content string) (string, error) {
	meta, err := w.db.PutArtifact(ctx, w.cfg.ProjectID, artifactKindLog, []byte(content), false)
	if err != nil {
		return "", fmt.Errorf("piworker: store oversized tool result: %w", err)
	}
	return meta.ArtifactID, nil
}

// preview 截取 toolResultPreview 字节以内的前缀，并保证不切断多字节字符。
func preview(s string) string {
	if len(s) <= toolResultPreview {
		return s
	}
	return fmt.Sprintf("%s\n[truncated: %d bytes in total, full output saved as an artifact]", prefix(s, toolResultPreview), len(s))
}

// failureText 把工具失败的错误文本整理成一定能发出去的形式：非法 UTF-8 换成 U+FFFD（否则这帧编码失败、
// 模型那一侧的工具调用永远等不到结果），过长则截断。
func failureText(err error) string {
	const note = "\n[truncated]"
	msg := strings.ToValidUTF8(err.Error(), "\uFFFD")
	if len(msg) <= toolResultPreview {
		return msg
	}
	return prefix(msg, toolResultPreview-len(note)) + note
}

// prefix 返回不超过 max 字节、且不切断多字节字符的前缀。
func prefix(s string, max int) string {
	cut := s[:min(len(s), max)]
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

// tailBuffer 是只保留末尾若干字节的 io.Writer，用来在错误信息里附上 pi-runner 的 stderr 末尾。
// pi-runner 的 stderr 只有诊断信息：供应商密钥从不进入它的进程。
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
