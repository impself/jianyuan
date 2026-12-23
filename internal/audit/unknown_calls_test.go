package audit

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yuanjian/internal/analyzer"
	"yuanjian/internal/knowledge"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestResolveUnknownCallReleaseRetryAndSkipItem(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"a.py": "def f(): return 1\n",
		"b.py": "def g(): return 2\n",
	})
	st, err := StartStage01(ctx, db, AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: SceneFull}, analyzer.AnalyzeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	wiA, wiB := st.WorkItems[0], st.WorkItems[1]
	now := time.Now().UTC().UnixMilli()
	seedUnknown := func(itemID, callID string) (string, string) {
		sessID := "sess-" + callID
		if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
			if err := db.CreateSession(ctx, tx, &store.Session{
				SessionID: sessID, ProjectID: proj.ProjectID, RevisionID: rev.RevisionID,
				Mode: "audit", Role: "hunter", PISessionPath: filepath.Join(dataDir, sessID+".jsonl"),
			}); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE work_items SET state='failed', session_id=?, skip_reason='unknown_model_call_requires_human' WHERE item_id=?`, sessID, itemID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, task_id, session_id, provider, model, state, created_at)
				VALUES (?, ?, ?, 'mock', 'm1', 'unknown', ?)`, callID, st.TaskID, sessID, now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return sessID, callID
	}
	_, callA := seedUnknown(wiA.ItemID, "unk-release-1")
	_, callB := seedUnknown(wiB.ItemID, "unk-skip-2")

	list, err := ListUnknownModelCalls(ctx, db, proj.ProjectID)
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 unknown calls, got %+v err=%v", list, err)
	}
	if err := ResolveUnknownCall(ctx, db, proj.ProjectID, callA, "release_retry", "alice", ""); err == nil {
		t.Fatalf("expected empty reason rejected")
	}
	if err := ResolveUnknownCall(ctx, db, "other-proj", callA, "release_retry", "alice", "checked"); err == nil {
		t.Fatalf("expected cross-project resolve rejected")
	}
	// 1) release_retry：标 released 并把阶段 2 工作项复位为 queued。
	if err := ResolveUnknownCall(ctx, db, proj.ProjectID, callA, "release_retry", "alice", "provider confirmed not billed"); err != nil {
		t.Fatal(err)
	}
	var stCallA, stItemA string
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT state FROM model_calls WHERE call_id = ?`, callA).Scan(&stCallA)
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT state FROM work_items WHERE item_id = ?`, wiA.ItemID).Scan(&stItemA)
	if stCallA != "released" || stItemA != "queued" {
		t.Fatalf("expected released/queued, got %s/%s", stCallA, stItemA)
	}
	// 重复处置必须拒绝。
	if err := ResolveUnknownCall(ctx, db, proj.ProjectID, callA, "skip_item", "alice", "again"); err == nil {
		t.Fatalf("expected duplicate resolve rejected")
	}

	// 2) skip_item：保持 model_calls='unknown' 真实账本，将工作项标 skipped，且 countUnresolvedUnknownCallsByTask 归零允许关单。
	if err := ResolveUnknownCall(ctx, db, proj.ProjectID, callB, "skip_item", "alice", "discarded after review"); err != nil {
		t.Fatal(err)
	}
	var stCallB, stItemB string
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT state FROM model_calls WHERE call_id = ?`, callB).Scan(&stCallB)
	_ = db.ReadDB().QueryRowContext(ctx, `SELECT state FROM work_items WHERE item_id = ?`, wiB.ItemID).Scan(&stItemB)
	if stCallB != "unknown" || stItemB != "skipped" {
		t.Fatalf("expected unknown ledger retained and item skipped, got %s/%s", stCallB, stItemB)
	}
	unresolved, err := countUnresolvedUnknownCallsByTask(ctx, db, st.TaskID)
	if err != nil || unresolved != 0 {
		t.Fatalf("expected 0 unresolved unknown calls after human resolution, got %d err=%v", unresolved, err)
	}
	rem, err := ListUnknownModelCalls(ctx, db, proj.ProjectID)
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected empty unresolved list, got %+v err=%v", rem, err)
	}
}

func TestLoadActiveL4MemoriesAndVariantScanHit(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, proj, rev := seedAuditProject(t, map[string]string{
		"cmd_helper.py":  "import subprocess\ndef a(v): subprocess.run(f'printf %s {v}', shell=True)\n",
		"cmd_variant.py": "import subprocess\ndef b(x): subprocess.run(f'printf %s {x}', shell=True)\n",
	})
	kbDir := filepath.Join(dataDir, "knowledge", proj.ProjectID)
	if _, err := knowledge.SaveEntry(ctx, db, kbDir, &proj.ProjectID, &knowledge.Document{
		ID: "l4_active_1", Layer: "L4", Scope: "project", Title: "Active Pattern", Body: "avoid shell=True",
	}, "active"); err != nil {
		t.Fatal(err)
	}
	if _, err := knowledge.SaveEntry(ctx, db, kbDir, &proj.ProjectID, &knowledge.Document{
		ID: "l4_cand_1", Layer: "L4", Scope: "project", Title: "Candidate Pattern", Body: "not approved",
	}, "candidate"); err != nil {
		t.Fatal(err)
	}
	if _, err := knowledge.SaveEntry(ctx, db, kbDir, &proj.ProjectID, &knowledge.Document{
		ID: "l4_stale_1", Layer: "L4", Scope: "project", Title: "Stale Pattern", Body: "outdated",
	}, "stale"); err != nil {
		t.Fatal(err)
	}

	mems, err := LoadActiveL4Memories(ctx, db, proj.ProjectID, 10)
	if err != nil || len(mems) != 1 || !strings.Contains(mems[0], "Active Pattern") {
		t.Fatalf("expected only active L4 memory injected, got %+v err=%v", mems, err)
	}
	other, err := LoadActiveL4Memories(ctx, db, "other-proj", 10)
	if err != nil || len(other) != 0 {
		t.Fatalf("expected cross-project L4 isolation, got %+v err=%v", other, err)
	}

	// 验证提取出的变体关键词能实际在 scanVariantCandidateFiles 中命中 cmd_variant.py。
	scope, _ := workspace.ScopeOf(proj)
	manifest, err := workspace.ReadManifest(ctx, db, rev)
	if err != nil {
		t.Fatal(err)
	}
	kws := buildVariantKeywords("Command Injection", `subprocess.run(f"printf %s {v}", shell=True)`, "param:v")
	hits := scanVariantCandidateFiles(scope, manifest, kws)
	foundVariant := false
	for _, h := range hits {
		if h == "cmd_variant.py" {
			foundVariant = true
		}
	}
	if !foundVariant {
		t.Fatalf("expected cmd_variant.py matched by keywords %v, got hits=%v", kws, hits)
	}
}
