package knowledge

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestMarkdownFrontmatterValidation(t *testing.T) {
	raw := []byte("---\nid: kn_1\nlayer: L2\nscope: project\ntitle: \"禁止拼接 SQL\"\nbindings:\n  - path: pkg/repo.go\n    symbol: OrderRepo\n    file_hash: sha256:abc\nupdated_at: 2026-12-21T00:00:00Z\n---\n\n使用参数化查询。\n")
	doc, err := ParseMarkdown(raw)
	if err != nil {
		t.Fatal(err)
	}
	if doc.ID != "kn_1" || doc.Layer != "L2" || len(doc.Bindings) != 1 || doc.Bindings[0].Symbol != "OrderRepo" {
		t.Fatalf("unexpected parsed doc: %+v", doc)
	}
	encoded, digest, err := FormatMarkdown(doc)
	if err != nil || digest == "" {
		t.Fatalf("FormatMarkdown failed: %v %q", err, digest)
	}
	if _, err := ParseMarkdown(encoded); err != nil {
		t.Fatalf("roundtrip ParseMarkdown failed: %v", err)
	}
	if _, err := ParseMarkdown([]byte("---\nid: x\nlayer: L2\nscope: project\ntitle: bad\nbindings:\n  - path: ../escape.go\n    file_hash: sha256:x\n---\n\nbody\n")); err == nil {
		t.Fatal("expected traversal binding path to be rejected")
	}
	// 标准 YAML flow sequence 写法（如 bindings: [{path: orders.py, file_hash: abc}]）必须解析出绑定列表。
	flowDoc, err := ParseMarkdown([]byte("---\nid: kn_flow\nlayer: L3\nscope: project\ntitle: flow bindings\nbindings: [{path: orders.py, file_hash: sha256:abc}]\n---\n\nrule\n"))
	if err != nil {
		t.Fatalf("flow YAML failed: %v", err)
	}
	if len(flowDoc.Bindings) != 1 || flowDoc.Bindings[0].Path != "orders.py" || flowDoc.Bindings[0].FileHash != "sha256:abc" {
		t.Fatalf("unexpected flow bindings: %+v", flowDoc.Bindings)
	}
}

func TestKnowledgeSearchRebuildInvalidateAndPromote(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	rootA := t.TempDir()
	rootB := t.TempDir()
	globalDir := filepath.Join(dataDir, "knowledge")
	srcPath := filepath.Join(rootA, "order.go")
	if err := os.WriteFile(srcPath, []byte("package order\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootB, "b.go"), []byte("package b\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	projA := &store.Project{RootPath: rootA, Name: "projA"}
	projB := &store.Project{RootPath: rootB, Name: "projB"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateProject(ctx, tx, projA); err != nil {
			return err
		}
		return db.CreateProject(ctx, tx, projB)
	}); err != nil {
		t.Fatal(err)
	}
	rev1, err := workspace.CreateRevision(ctx, db, projA)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := workspace.ReadManifest(ctx, db, rev1)
	if err != nil {
		t.Fatal(err)
	}
	fileHash := manifest[0].SHA256

	dirA := filepath.Join(rootA, ".yuanjian", "knowledge")
	entry, err := SaveEntry(ctx, db, dirA, &projA.ProjectID, &Document{
		ID:       "kn_sql",
		Layer:    "L2",
		Scope:    "project",
		Title:    "禁止在订单层直接拼接SQL条件",
		Bindings: []Binding{{Path: "order.go", Symbol: "FindOrder", FileHash: fileHash}},
		Body:     "详见 " + rootA + "/order.go，所有 authentication 与订单查询必须参数化。",
	}, "active")
	if err != nil {
		t.Fatal(err)
	}

	// 1) 连续中文子串、2字中文与英文大小写均须稳定命中。
	for _, q := range []string{"拼接SQL", "订单层", "认证" /* 未命中应为空 */, "AUTHENTICATION"} {
		hits, err := SearchActive(ctx, db, projA.ProjectID, []string{"L2"}, q, 10)
		if err != nil {
			t.Fatal(err)
		}
		if q == "认证" {
			if len(hits) != 0 {
				t.Fatalf("unexpected hit for %q: %+v", q, hits)
			}
			continue
		}
		if len(hits) != 1 || hits[0].EntryID != entry.EntryID {
			t.Fatalf("query %q hits = %+v, want [%s]", q, hits, entry.EntryID)
		}
	}

	// 2) 跨项目隔离：项目 B 看不到项目 A 的私有知识。
	bHits, err := SearchActive(ctx, db, projB.ProjectID, nil, "拼接SQL", 10)
	if err != nil || len(bHits) != 0 {
		t.Fatalf("project B must not see project A knowledge: %+v (%v)", bHits, err)
	}

	// 3) 断网清空 FTS 后 100% 从 Markdown 原件重建。
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if empty, err := SearchActive(ctx, db, projA.ProjectID, nil, "拼接SQL", 10); err != nil || len(empty) != 0 {
		t.Fatalf("expected empty after FTS clear, got %+v (%v)", empty, err)
	}
	if err := RebuildFTSIndex(ctx, db, projA.ProjectID); err != nil {
		t.Fatal(err)
	}
	if rebuilt, err := SearchActive(ctx, db, projA.ProjectID, nil, "拼接SQL", 10); err != nil || len(rebuilt) != 1 {
		t.Fatalf("expected rebuilt hit, got %+v (%v)", rebuilt, err)
	}

	// 4) 全局提升脱敏预览必须剥离原项目根路径与 bindings，并拒绝跨项目操作。
	if _, err := PreviewGlobalPromotion(ctx, db, projB.ProjectID, entry.EntryID); err == nil {
		t.Fatal("cross-project preview promotion must be rejected")
	}
	if _, err := PromoteToGlobal(ctx, db, projB.ProjectID, globalDir, entry.EntryID); err == nil {
		t.Fatal("cross-project promote must be rejected")
	}
	preview, err := PreviewGlobalPromotion(ctx, db, projA.ProjectID, entry.EntryID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(preview.Sanitized), strings.ToLower(rootA)) || strings.Contains(preview.Sanitized, "order.go\n    symbol:") {
		t.Fatalf("sanitized preview leaked project path or bindings:\n%s", preview.Sanitized)
	}
	globalEntry, err := PromoteToGlobal(ctx, db, projA.ProjectID, globalDir, entry.EntryID)
	if err != nil {
		t.Fatal(err)
	}
	if globalEntry.ProjectID != nil || len(globalEntry.Bindings) != 0 {
		t.Fatalf("global entry must drop project_id and bindings: %+v", globalEntry)
	}
	bGlobal, err := SearchActive(ctx, db, projB.ProjectID, nil, "拼接SQL", 10)
	if err != nil || len(bGlobal) != 1 || bGlobal[0].EntryID != globalEntry.EntryID {
		t.Fatalf("project B should see promoted global entry: %+v (%v)", bGlobal, err)
	}

	// 5) 修改绑定源码并刷新 Revision 后，原项目条目立即变 stale 并退出检索。
	if err := os.WriteFile(srcPath, []byte("package order // changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rev2, err := workspace.CreateRevision(ctx, db, projA)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := InvalidateOnRevision(ctx, db, projA.ProjectID, rev2.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.InvalidatedIDs) != 1 || inv.InvalidatedIDs[0] != entry.EntryID {
		t.Fatalf("invalidated = %+v, want [%s]", inv.InvalidatedIDs, entry.EntryID)
	}
	afterStale, err := SearchActive(ctx, db, projA.ProjectID, nil, "拼接SQL", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range afterStale {
		if hit.EntryID == entry.EntryID {
			t.Fatalf("stale entry must exit SearchActive: %+v", afterStale)
		}
	}

	// 6) 跨项目审批必须拒绝；修改 Markdown 更新 binding 摘要后 accept 须同步 bindings_json！
	if err := BatchDecide(ctx, db, projB.ProjectID, []Decision{{EntryID: entry.EntryID, Action: "accept"}}); err == nil {
		t.Fatal("cross-project batch decide must be rejected")
	}
	accept := []Decision{{EntryID: entry.EntryID, Action: "accept"}}
	if err := BatchDecide(ctx, db, projA.ProjectID, accept); err == nil {
		t.Fatal("stale knowledge accepted")
	}
	oldDoc, err := os.ReadFile(entry.MarkdownPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateEntryMarkdown(ctx, db, projA.ProjectID, entry.EntryID, oldDoc); err != nil {
		t.Fatal(err)
	}
	if err := BatchDecide(ctx, db, projA.ProjectID, accept); err == nil {
		t.Fatal("candidate with outdated binding accepted")
	}
	manifest2, err := workspace.ReadManifest(ctx, db, rev2)
	if err != nil {
		t.Fatal(err)
	}
	var newHash string
	for _, f := range manifest2 {
		if f.Path == "order.go" {
			newHash = f.SHA256
			break
		}
	}
	if newHash == "" {
		t.Fatalf("order.go missing from rev2 manifest: %+v", manifest2)
	}
	rawEdited, _, err := FormatMarkdown(&Document{
		ID:       entry.EntryID,
		Layer:    "L2",
		Scope:    "project",
		Title:    "禁止在订单层直接拼接SQL条件（已复核）",
		Bindings: []Binding{{Path: "order.go", Symbol: "FindOrder", FileHash: newHash}},
		Body:     "详见 " + rootA + "/order.go，所有 authentication 与订单查询必须参数化。",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateEntryMarkdown(ctx, db, projA.ProjectID, entry.EntryID, rawEdited); err != nil {
		t.Fatal(err)
	}
	if err := BatchDecide(ctx, db, projA.ProjectID, []Decision{{EntryID: entry.EntryID, Action: "accept"}}); err != nil {
		t.Fatal(err)
	}
	detail, err := GetEntryDetail(ctx, db, projA.ProjectID, entry.EntryID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Bindings) != 1 || detail.Bindings[0].FileHash != newHash {
		t.Fatalf("accept must sync bindings_json from markdown, got %+v want %s", detail.Bindings, newHash)
	}
	if invCheck, err := InvalidateOnRevision(ctx, db, projA.ProjectID, rev2.RevisionID); err != nil || len(invCheck.InvalidatedIDs) != 0 {
		t.Fatalf("re-accepted entry with updated binding hash must stay active: %+v (%v)", invCheck, err)
	}
	restored, err := SearchActive(ctx, db, projA.ProjectID, nil, "订单层", 10)
	if err != nil || len(restored) < 2 {
		t.Fatalf("expected restored entry + global entry, got %+v (%v)", restored, err)
	}

	// 7) 发现项目 .yuanjian/knowledge 目录内新建的合法 Markdown 原件并登记为 candidate。
	newDocRaw, _, err := FormatMarkdown(&Document{
		ID:    "kn_disc_1",
		Layer: "L3",
		Scope: "project",
		Title: "发现测试知识",
		Body:  "通过扫描发现。",
	})
	if err != nil {
		t.Fatal(err)
	}
	discDir := filepath.Join(rootA, ".yuanjian", "knowledge")
	if err := os.MkdirAll(discDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(discDir, "disc.md"), newDocRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := DiscoverProjectMarkdown(ctx, db, projA.ProjectID)
	if err != nil || len(found) != 1 || found[0].EntryID != "kn_disc_1" || found[0].Status != "candidate" {
		t.Fatalf("DiscoverProjectMarkdown = %+v err=%v", found, err)
	}
	renamed := filepath.Join(discDir, "renamed.md")
	if err := os.Rename(entry.MarkdownPath, renamed); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []bool{false, true} {
		if removed {
			if err := os.Remove(renamed); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := DiscoverProjectMarkdown(ctx, db, projA.ProjectID); err != nil {
			t.Fatal(err)
		}
		if err := RebuildFTSIndex(ctx, db, projA.ProjectID); err != nil {
			t.Fatal(err)
		}
		hits, err := SearchActive(ctx, db, projA.ProjectID, nil, "订单层", 10)
		if err != nil || slices.ContainsFunc(hits, func(hit Snippet) bool { return hit.EntryID == entry.EntryID }) == removed {
			t.Fatalf("removed=%v hits=%v err=%v", removed, hits, err)
		}
	}
}
