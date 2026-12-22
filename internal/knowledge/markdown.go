// Package knowledge 实现 L2–L4 Markdown 知识原件解析、离线 FTS5 检索、变更自动失效与脱敏全局提升。
package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Binding 描述知识条目绑定的源码位置与内容摘要，用于代码变更时自动标为 stale。
type Binding struct {
	Path     string `json:"path" yaml:"path"`
	Symbol   string `json:"symbol,omitempty" yaml:"symbol,omitempty"`
	FileHash string `json:"file_hash" yaml:"file_hash"`
}

// Document 是单个 L2–L4 Markdown 知识原件的结构化表示。
type Document struct {
	ID        string    `json:"id" yaml:"id"`
	Layer     string    `json:"layer" yaml:"layer"`
	Scope     string    `json:"scope" yaml:"scope"`
	Title     string    `json:"title" yaml:"title"`
	Bindings  []Binding `json:"bindings" yaml:"bindings"`
	UpdatedAt string    `json:"updated_at" yaml:"updated_at"`
	Body      string    `json:"body" yaml:"-"`
	SHA256    string    `json:"sha256" yaml:"-"`
}

// ParseMarkdown 使用标准 YAML 解析库解析带 Frontmatter 的 L2–L4 Markdown 原件。
func ParseMarkdown(raw []byte) (*Document, error) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return nil, errors.New("knowledge: missing YAML frontmatter opening delimiter")
	}
	rest := text[4:]
	header, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		if trimmed, found := strings.CutSuffix(rest, "\n---"); found {
			header, body, ok = trimmed, "", true
		}
	}
	if !ok {
		return nil, errors.New("knowledge: missing YAML frontmatter closing delimiter")
	}

	var doc Document
	if err := yaml.Unmarshal([]byte(header), &doc); err != nil {
		return nil, fmt.Errorf("knowledge: parse YAML frontmatter: %w", err)
	}
	if doc.Bindings == nil {
		doc.Bindings = []Binding{}
	}
	doc.Body = strings.TrimSpace(body)
	doc.SHA256 = sha256Digest(raw)
	if err := validateDocument(&doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

// FormatMarkdown 把结构化知识条目序列化为带标准 YAML Frontmatter 的 Markdown 并返回内容 SHA-256。
func FormatMarkdown(doc *Document) ([]byte, string, error) {
	if doc == nil {
		return nil, "", errors.New("knowledge: document is nil")
	}
	if doc.UpdatedAt == "" {
		doc.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if doc.Bindings == nil {
		doc.Bindings = []Binding{}
	}
	if err := validateDocument(doc); err != nil {
		return nil, "", err
	}
	header, err := yaml.Marshal(doc)
	if err != nil {
		return nil, "", fmt.Errorf("knowledge: marshal YAML frontmatter: %w", err)
	}
	var b strings.Builder
	b.WriteString("---\n")
	b.Write(header)
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(doc.Body))
	b.WriteString("\n")
	raw := []byte(b.String())
	return raw, sha256Digest(raw), nil
}

func validateDocument(doc *Document) error {
	if strings.TrimSpace(doc.ID) == "" || strings.TrimSpace(doc.Title) == "" {
		return errors.New("knowledge: id and title are required")
	}
	switch doc.Layer {
	case "L2", "L3", "L4":
	default:
		return fmt.Errorf("knowledge: invalid layer %q (expected L2|L3|L4)", doc.Layer)
	}
	switch doc.Scope {
	case "project", "global":
	default:
		return fmt.Errorf("knowledge: invalid scope %q (expected project|global)", doc.Scope)
	}
	for i := range doc.Bindings {
		rawPath := strings.TrimSpace(doc.Bindings[i].Path)
		clean := path.Clean(strings.ReplaceAll(rawPath, "\\", "/"))
		if rawPath == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || filepath.IsAbs(rawPath) {
			return fmt.Errorf("knowledge: invalid binding path %q", doc.Bindings[i].Path)
		}
		doc.Bindings[i].Path = clean
	}
	return nil
}

func sha256Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}
