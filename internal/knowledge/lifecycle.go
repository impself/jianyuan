package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// Entry 对应 knowledge_entries 表的一条知识元数据。
type Entry struct {
	EntryID       string    `json:"entry_id"`
	ProjectID     *string   `json:"project_id,omitempty"`
	Layer         string    `json:"layer"`
	Title         string    `json:"title"`
	MarkdownPath  string    `json:"markdown_path"`
	ContentSHA256 string    `json:"content_sha256"`
	Status        string    `json:"status"`
	Bindings      []Binding `json:"bindings"`
	UpdatedAt     int64     `json:"updated_at"`
}

// Decision 描述侧边批量待办卡对单条知识的处理决定。
type Decision struct {
	EntryID string `json:"entry_id"`
	Action  string `json:"action"` // accept | archive | stale
}

// RefreshResult 记录一次版本刷新后的失效条目 ID。
type RefreshResult struct {
	InvalidatedIDs []string `json:"invalidated_ids"`
}

// PromotionPreview 是提升至全局目录前的脱敏预览（不含原项目路径与 bindings）。
type PromotionPreview struct {
	EntryID   string `json:"entry_id"`
	Layer     string `json:"layer"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Sanitized string `json:"sanitized_markdown"`
}

// SaveEntry 将 Markdown 原件原子写入 baseDir，并登记至 knowledge_entries（status='active' 时同步入 FTS5）。
func SaveEntry(ctx context.Context, db *store.DB, baseDir string, projectID *string, doc *Document, status string) (*Entry, error) {
	if db == nil {
		return nil, errors.New("knowledge: db is required")
	}
	if doc == nil {
		return nil, errors.New("knowledge: document is nil")
	}
	if status == "" {
		status = "candidate"
	}
	if status != "candidate" && status != "active" && status != "stale" && status != "archived" {
		return nil, fmt.Errorf("knowledge: invalid status %q", status)
	}
	if strings.TrimSpace(doc.ID) == "" {
		doc.ID = "kn_" + ulid.Make().String()
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("knowledge: create dir: %w", err)
	}
	raw, digest, err := FormatMarkdown(doc)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fileName := doc.Layer + "-" + doc.ID + ".md"
	if err := workspace.WriteRootAtomic(root, fileName, raw, 0o600); err != nil {
		return nil, err
	}
	fullPath := filepath.Join(baseDir, fileName)
	bindJSON, err := json.Marshal(doc.Bindings)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().UnixMilli()
	entry := &Entry{
		EntryID:       doc.ID,
		ProjectID:     projectID,
		Layer:         doc.Layer,
		Title:         doc.Title,
		MarkdownPath:  fullPath,
		ContentSHA256: digest,
		Status:        status,
		Bindings:      slices.Clone(doc.Bindings),
		UpdatedAt:     now,
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		var pid any
		if projectID != nil && *projectID != "" {
			pid = *projectID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_entries
			(entry_id, project_id, layer, title, markdown_path, content_sha256, status, bindings_json, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(entry_id) DO UPDATE SET
				layer = excluded.layer, title = excluded.title, markdown_path = excluded.markdown_path,
				content_sha256 = excluded.content_sha256, status = excluded.status,
				bindings_json = excluded.bindings_json, updated_at = excluded.updated_at`,
			entry.EntryID, pid, entry.Layer, entry.Title, entry.MarkdownPath,
			entry.ContentSHA256, entry.Status, string(bindJSON), entry.UpdatedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts WHERE entry_id = ?`, entry.EntryID); err != nil {
			return err
		}
		if status == "active" {
			_, err = tx.ExecContext(ctx, `INSERT INTO knowledge_fts (entry_id, project_id, layer, title, body) VALUES (?, ?, ?, ?, ?)`,
				entry.EntryID, pid, entry.Layer, doc.Title, doc.Body)
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return entry, nil
}

// ListEntries 列出某项目（含或不含全局）指定状态的知识元数据。
func ListEntries(ctx context.Context, db *store.DB, projectID string, statuses []string) ([]Entry, error) {
	if db == nil {
		return nil, errors.New("knowledge: db is required")
	}
	query := `SELECT entry_id, project_id, layer, title, markdown_path, content_sha256, status, bindings_json, updated_at
		FROM knowledge_entries WHERE (project_id = ? OR project_id IS NULL)`
	args := []any{projectID}
	if len(statuses) > 0 {
		placeholders := make([]string, len(statuses))
		for i, st := range statuses {
			placeholders[i] = "?"
			args = append(args, st)
		}
		query += ` AND status IN (` + strings.Join(placeholders, ",") + `)`
	}
	query += ` ORDER BY updated_at DESC, entry_id`
	rows, err := db.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("knowledge: list entries: %w", err)
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		entry, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// InvalidateOnRevision 对比新版本文件清单与 bindings_json 中的 file_hash，
// 任一绑定文件修改或删除即标为 stale 并移出 knowledge_fts。
func InvalidateOnRevision(ctx context.Context, db *store.DB, projectID, revisionID string) (*RefreshResult, error) {
	if db == nil {
		return nil, errors.New("knowledge: db is required")
	}
	rev, err := db.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	if rev.ProjectID != projectID {
		return nil, fmt.Errorf("knowledge: revision does not belong to project: %w", workspace.ErrPathDenied)
	}
	digests, err := revisionDigests(ctx, db, rev)
	if err != nil {
		return nil, err
	}
	entries, err := ListEntries(ctx, db, projectID, []string{"active", "candidate"})
	if err != nil {
		return nil, err
	}
	var staleIDs []string
	for _, entry := range entries {
		if entry.ProjectID == nil || *entry.ProjectID != projectID || len(entry.Bindings) == 0 {
			continue
		}
		if !bindingsCurrent(entry.Bindings, digests) {
			staleIDs = append(staleIDs, entry.EntryID)
		}
	}
	result := &RefreshResult{InvalidatedIDs: staleIDs}
	if len(staleIDs) == 0 {
		result.InvalidatedIDs = []string{}
		return result, nil
	}
	now := time.Now().UTC().UnixMilli()
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range staleIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE knowledge_entries SET status = 'stale', updated_at = ? WHERE entry_id = ?`, now, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts WHERE entry_id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return result, nil
}

// BatchDecide 批量执行 accept / archive / stale 决定并同步维护 FTS5 索引与原件元数据。
// 强制校验每条知识均归属于 projectID，禁止跨项目操作或误改全局知识。
func BatchDecide(ctx context.Context, db *store.DB, projectID string, decisions []Decision) error {
	if db == nil {
		return errors.New("knowledge: db is required")
	}
	if strings.TrimSpace(projectID) == "" {
		return errors.New("knowledge: project_id is required")
	}
	if len(decisions) == 0 {
		return nil
	}
	type loaded struct {
		dec      Decision
		entry    Entry
		doc      *Document
		bindJSON string
	}
	items := make([]loaded, 0, len(decisions))
	var digests map[string]string
	for _, d := range decisions {
		if d.Action != "accept" && d.Action != "archive" && d.Action != "stale" {
			return fmt.Errorf("knowledge: invalid decision action %q", d.Action)
		}
		entry, err := getOwnedEntry(ctx, db, projectID, d.EntryID)
		if err != nil {
			return err
		}
		var doc *Document
		bindJSON := "[]"
		if d.Action == "accept" {
			if entry.Status == "stale" {
				return fmt.Errorf("知识《%s》已过期，请核对绑定并保存原件后再接受", entry.Title)
			}
			raw, err := os.ReadFile(entry.MarkdownPath)
			if err != nil {
				return fmt.Errorf("knowledge: read %s: %w", entry.MarkdownPath, err)
			}
			doc, err = ParseMarkdown(raw)
			if err != nil {
				return err
			}
			if doc.ID != entry.EntryID || doc.SHA256 != entry.ContentSHA256 {
				return fmt.Errorf("知识《%s》原件已变更，请重新扫描并核对", entry.Title)
			}
			if len(doc.Bindings) > 0 && digests == nil {
				rev, err := db.LatestRevision(ctx, projectID)
				if err != nil {
					return err
				}
				digests, err = revisionDigests(ctx, db, rev)
				if err != nil {
					return err
				}
			}
			if !bindingsCurrent(doc.Bindings, digests) {
				return fmt.Errorf("知识《%s》的绑定与当前版本不符，请更新文件摘要", entry.Title)
			}
			encoded, err := json.Marshal(doc.Bindings)
			if err != nil {
				return err
			}
			bindJSON = string(encoded)
		}
		items = append(items, loaded{dec: d, entry: entry, doc: doc, bindJSON: bindJSON})
	}
	now := time.Now().UTC().UnixMilli()
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, it := range items {
			nextStatus := map[string]string{"accept": "active", "archive": "archived", "stale": "stale"}[it.dec.Action]
			if nextStatus == "active" && it.doc != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE knowledge_entries
					SET layer = ?, title = ?, content_sha256 = ?, bindings_json = ?, status = 'active', updated_at = ?
					WHERE entry_id = ? AND project_id = ?`,
					it.doc.Layer, it.doc.Title, it.doc.SHA256, it.bindJSON, now, it.entry.EntryID, projectID); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `UPDATE knowledge_entries SET status = ?, updated_at = ? WHERE entry_id = ? AND project_id = ?`,
					nextStatus, now, it.entry.EntryID, projectID); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts WHERE entry_id = ?`, it.entry.EntryID); err != nil {
				return err
			}
			if nextStatus == "active" && it.doc != nil {
				if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_fts (entry_id, project_id, layer, title, body) VALUES (?, ?, ?, ?, ?)`,
					it.entry.EntryID, projectID, it.doc.Layer, it.doc.Title, it.doc.Body); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func revisionDigests(ctx context.Context, db *store.DB, rev *store.Revision) (map[string]string, error) {
	files, err := workspace.ReadManifest(ctx, db, rev)
	if err != nil {
		return nil, err
	}
	digests := make(map[string]string, len(files))
	for _, f := range files {
		digests[f.Path] = f.SHA256
	}
	return digests, nil
}

func bindingsCurrent(bindings []Binding, digests map[string]string) bool {
	for _, b := range bindings {
		if hash, ok := digests[b.Path]; !ok || hash != b.FileHash {
			return false
		}
	}
	return true
}

// DiscoverProjectMarkdown 扫描项目 .yuanjian/knowledge 与 docs 目录中带合法 Frontmatter 的 Markdown 原件，
// 将新发现条目登记为 candidate（须经人工核对接受才入检索），并把内容已变的既有条目退回 candidate。
func DiscoverProjectMarkdown(ctx context.Context, db *store.DB, projectID string) ([]Entry, error) {
	if db == nil {
		return nil, errors.New("knowledge: db is required")
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		return nil, err
	}
	defer root.Close()

	scanRoots := []string{".yuanjian/knowledge", "docs"}
	discovered := []Entry{}
	for _, sub := range scanRoots {
		if scope.Allows(sub, true) != nil {
			continue
		}
		fullSub := filepath.Join(scope.RootPath(), filepath.FromSlash(sub))
		info, statErr := os.Lstat(fullSub)
		if statErr != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			continue
		}
		err = fs.WalkDir(root.FS(), sub, func(rel string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				if scope.Allows(rel, true) != nil {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || !strings.EqualFold(filepath.Ext(rel), ".md") || scope.Allows(rel, false) != nil {
				return nil
			}
			raw, readErr := workspace.ReadAllowedFile(scope, filepath.ToSlash(rel), 1<<20)
			if readErr != nil {
				return nil
			}
			doc, parseErr := ParseMarkdown(raw)
			if parseErr != nil {
				return nil
			}
			fullPath := filepath.Join(scope.RootPath(), filepath.FromSlash(rel))
			bindJSON, err := json.Marshal(doc.Bindings)
			if err != nil {
				return err
			}
			now := time.Now().UTC().UnixMilli()
			var existingProj sql.NullString
			var existingHash, existingPath string
			lookupErr := db.ReadDB().QueryRowContext(ctx,
				`SELECT project_id, content_sha256, markdown_path FROM knowledge_entries WHERE entry_id = ?`, doc.ID).
				Scan(&existingProj, &existingHash, &existingPath)
			if lookupErr == nil {
				// 严禁跨项目抢占同 ID 条目。
				if !existingProj.Valid || existingProj.String != projectID {
					return nil
				}
				if existingHash == doc.SHA256 {
					if existingPath != fullPath {
						return db.WriteTx(ctx, func(tx *sql.Tx) error {
							_, err := tx.ExecContext(ctx, `UPDATE knowledge_entries SET markdown_path = ? WHERE project_id = ? AND entry_id = ?`, fullPath, projectID, doc.ID)
							return err
						})
					}
					return nil
				}
			} else if !errors.Is(lookupErr, sql.ErrNoRows) {
				return lookupErr
			}
			entry := Entry{
				EntryID:       doc.ID,
				ProjectID:     &projectID,
				Layer:         doc.Layer,
				Title:         doc.Title,
				MarkdownPath:  fullPath,
				ContentSHA256: doc.SHA256,
				Status:        "candidate",
				Bindings:      slices.Clone(doc.Bindings),
				UpdatedAt:     now,
			}
			if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_entries
					(entry_id, project_id, layer, title, markdown_path, content_sha256, status, bindings_json, updated_at)
					VALUES (?, ?, ?, ?, ?, ?, 'candidate', ?, ?)
					ON CONFLICT(entry_id) DO UPDATE SET
						layer = excluded.layer, title = excluded.title, markdown_path = excluded.markdown_path,
						content_sha256 = excluded.content_sha256, status = 'candidate',
						bindings_json = excluded.bindings_json, updated_at = excluded.updated_at
					WHERE knowledge_entries.project_id = excluded.project_id`,
					entry.EntryID, projectID, entry.Layer, entry.Title, entry.MarkdownPath,
					entry.ContentSHA256, string(bindJSON), now); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts WHERE entry_id = ?`, entry.EntryID)
				return err
			}); err != nil {
				return err
			}
			discovered = append(discovered, entry)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	entries, err := ListEntries(ctx, db, projectID, []string{"active", "candidate", "stale"})
	if err != nil {
		return nil, err
	}
	var missing []Decision
	for _, entry := range entries {
		if entry.ProjectID == nil {
			continue
		}
		if _, err := os.Stat(entry.MarkdownPath); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, Decision{EntryID: entry.EntryID, Action: "archive"})
		} else if err != nil {
			return nil, err
		}
	}
	return discovered, BatchDecide(ctx, db, projectID, missing)
}

// EntryDetail 返回单条知识元数据及其磁盘 Markdown 原文，供人工编辑核对。
type EntryDetail struct {
	Entry
	Markdown string `json:"markdown"`
}

// GetEntryDetail 读取属于 projectID 的知识原件详情。
func GetEntryDetail(ctx context.Context, db *store.DB, projectID, entryID string) (*EntryDetail, error) {
	entry, err := getOwnedEntry(ctx, db, projectID, entryID)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(entry.MarkdownPath)
	if err != nil {
		return nil, fmt.Errorf("knowledge: read entry %s: %w", entryID, err)
	}
	return &EntryDetail{Entry: entry, Markdown: string(raw)}, nil
}

// UpdateEntryMarkdown 校验项目归属与 YAML Frontmatter 后覆盖原件并退回 candidate 待核对。
func UpdateEntryMarkdown(ctx context.Context, db *store.DB, projectID, entryID string, content []byte) (*Entry, error) {
	entry, err := getOwnedEntry(ctx, db, projectID, entryID)
	if err != nil {
		return nil, err
	}
	doc, err := ParseMarkdown(content)
	if err != nil {
		return nil, err
	}
	if doc.ID != entryID {
		return nil, fmt.Errorf("knowledge: frontmatter id %q must match entry id %q", doc.ID, entryID)
	}
	baseDir := filepath.Dir(entry.MarkdownPath)
	fileName := filepath.Base(entry.MarkdownPath)
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := workspace.WriteRootAtomic(root, fileName, content, 0o600); err != nil {
		return nil, err
	}
	bindJSON, err := json.Marshal(doc.Bindings)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().UnixMilli()
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE knowledge_entries
			SET layer = ?, title = ?, content_sha256 = ?, bindings_json = ?, status = 'candidate', updated_at = ?
			WHERE entry_id = ? AND project_id = ?`,
			doc.Layer, doc.Title, doc.SHA256, string(bindJSON), now, entryID, projectID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts WHERE entry_id = ?`, entryID)
		return err
	}); err != nil {
		return nil, err
	}
	updated, err := getOwnedEntry(ctx, db, projectID, entryID)
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// PreviewGlobalPromotion 生成脱敏预览：校验归属于 projectID，并强制剥离原项目根路径与 bindings。
func PreviewGlobalPromotion(ctx context.Context, db *store.DB, projectID, entryID string) (*PromotionPreview, error) {
	doc, err := buildSanitizedGlobalDoc(ctx, db, projectID, entryID)
	if err != nil {
		return nil, err
	}
	raw, _, err := FormatMarkdown(doc)
	if err != nil {
		return nil, err
	}
	return &PromotionPreview{
		EntryID:   entryID,
		Layer:     doc.Layer,
		Title:     doc.Title,
		Body:      doc.Body,
		Sanitized: string(raw),
	}, nil
}

// PromoteToGlobal 将属于 projectID 的条目脱敏复制至全局目录并入库为 project_id=NULL 的 active 全局知识。
func PromoteToGlobal(ctx context.Context, db *store.DB, projectID, globalDir, entryID string) (*Entry, error) {
	doc, err := buildSanitizedGlobalDoc(ctx, db, projectID, entryID)
	if err != nil {
		return nil, err
	}
	doc.ID = "kn_g_" + ulid.Make().String()
	return SaveEntry(ctx, db, globalDir, nil, doc, "active")
}

func buildSanitizedGlobalDoc(ctx context.Context, db *store.DB, projectID, entryID string) (*Document, error) {
	entry, err := getOwnedEntry(ctx, db, projectID, entryID)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(entry.MarkdownPath)
	if err != nil {
		return nil, fmt.Errorf("knowledge: read entry %s: %w", entryID, err)
	}
	doc, err := ParseMarkdown(raw)
	if err != nil {
		return nil, err
	}
	title, body := doc.Title, doc.Body
	if entry.ProjectID != nil && *entry.ProjectID != "" {
		if project, err := db.GetProject(ctx, *entry.ProjectID); err == nil {
			title = redactRoot(title, project.RootPath)
			body = redactRoot(body, project.RootPath)
		}
	}
	return &Document{
		ID:       doc.ID,
		Layer:    doc.Layer,
		Scope:    "global",
		Title:    title,
		Bindings: []Binding{},
		Body:     body,
	}, nil
}

func redactRoot(text, rootPath string) string {
	clean := filepath.Clean(rootPath)
	for _, variant := range []string{clean, filepath.ToSlash(clean), strings.ReplaceAll(clean, `\`, `\\`)} {
		if variant != "" {
			text = replaceFold(text, variant, "<PROJECT_ROOT>")
		}
	}
	return text
}

func replaceFold(text, old, repl string) string {
	lowerText := strings.ToLower(text)
	lowerOld := strings.ToLower(old)
	var b strings.Builder
	pos := 0
	for {
		idx := strings.Index(lowerText[pos:], lowerOld)
		if idx < 0 {
			b.WriteString(text[pos:])
			break
		}
		b.WriteString(text[pos : pos+idx])
		b.WriteString(repl)
		pos += idx + len(old)
	}
	return b.String()
}

func getOwnedEntry(ctx context.Context, db *store.DB, projectID, entryID string) (Entry, error) {
	if strings.TrimSpace(projectID) == "" {
		return Entry{}, errors.New("knowledge: project_id is required")
	}
	entry, err := getEntry(ctx, db, entryID)
	if err != nil {
		return Entry{}, err
	}
	if entry.ProjectID == nil || *entry.ProjectID != projectID {
		return Entry{}, fmt.Errorf("knowledge: entry %s does not belong to project %s: %w", entryID, projectID, workspace.ErrPathDenied)
	}
	return entry, nil
}

func getEntry(ctx context.Context, db *store.DB, entryID string) (Entry, error) {
	row := db.ReadDB().QueryRowContext(ctx, `SELECT entry_id, project_id, layer, title, markdown_path, content_sha256, status, bindings_json, updated_at
		FROM knowledge_entries WHERE entry_id = ?`, entryID)
	return scanEntry(row)
}

func scanEntry(row interface{ Scan(...any) error }) (Entry, error) {
	var e Entry
	var pid sql.NullString
	var bindJSON string
	err := row.Scan(&e.EntryID, &pid, &e.Layer, &e.Title, &e.MarkdownPath, &e.ContentSHA256, &e.Status, &bindJSON, &e.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, store.ErrNotFound
	}
	if err != nil {
		return Entry{}, fmt.Errorf("knowledge: scan entry: %w", err)
	}
	if pid.Valid {
		s := pid.String
		e.ProjectID = &s
	}
	if err := json.Unmarshal([]byte(bindJSON), &e.Bindings); err != nil {
		return Entry{}, fmt.Errorf("knowledge: decode bindings: %w", err)
	}
	if e.Bindings == nil {
		e.Bindings = []Binding{}
	}
	return e, nil
}
