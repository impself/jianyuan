package reports

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/audit"
	"yuanjian/internal/store"
)

type fixture struct {
	db      *store.DB
	dataDir string
	projDir string
	projID  string
	revID   string
	taskID  string
	occIDs  map[string]string // label -> occurrence_id
	artIDs  map[string]string // label -> artifact_id
}

func setupFixture(t *testing.T, withFormal bool) *fixture {
	t.Helper()
	ctx := t.Context()
	dataDir := filepath.Join(t.TempDir(), "data")
	projDir := filepath.Join(t.TempDir(), "secret-user-proj")
	if err := os.MkdirAll(filepath.Join(projDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	srcCode := "int handle(const char *u) {\n  // SECRET_SENTINEL_CODE_9988\n  return system(u);\n}\n"
	srcPath := filepath.Join(projDir, "src", "app.c")
	if err := os.WriteFile(srcPath, []byte(srcCode), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(srcCode))
	srcHash := "sha256:" + hex.EncodeToString(sum[:])

	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	proj := &store.Project{
		RootPath:     projDir,
		Name:         "演示审计项目",
		IsGitRepo:    false,
		AllowedPaths: []string{"."},
		DeniedPaths:  []string{".env", ".git", "secrets"},
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		return db.CreateProject(ctx, tx, proj)
	}); err != nil {
		t.Fatal(err)
	}
	manifestBytes, _ := json.Marshal([]map[string]string{{"path": "src/app.c", "sha256": srcHash}})
	revArt, err := db.PutArtifact(ctx, proj.ProjectID, "manifest", manifestBytes, false)
	if err != nil {
		t.Fatal(err)
	}
	rev := &store.Revision{
		ProjectID:     proj.ProjectID,
		CommitOID:     new("abc123def4567890"),
		ManifestHash:  srcHash,
		ManifestArtID: revArt.ArtifactID,
	}
	task := &store.Task{
		ProjectID:  proj.ProjectID,
		Kind:       "audit_full",
		State:      "partial",
		ConfigJSON: json.RawMessage(`{"has_biz_doc":true,"changed_files":["src/app.c"]}`),
	}
	pauseReason := "container_runtime_unavailable"
	task.PauseReason = &pauseReason
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateRevision(ctx, tx, rev); err != nil {
			return err
		}
		task.RevisionID = rev.RevisionID
		if err := db.CreateTask(ctx, tx, task); err != nil {
			return err
		}
		now := time.Now().UTC().UnixMilli()
		_, err := tx.ExecContext(ctx, `INSERT INTO work_items (item_id, task_id, file_path, tier, risk_score, state, updated_at)
			VALUES (?, ?, 'src/app.c', 'A', 80, 'completed', ?), (?, ?, 'src/util.c', 'C', 5, 'skipped', ?)`,
			ulid.Make().String(), task.TaskID, now, ulid.Make().String(), task.TaskID, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	f := &fixture{
		db: db, dataDir: dataDir, projDir: projDir, projID: proj.ProjectID,
		revID: rev.RevisionID, taskID: task.TaskID,
		occIDs: map[string]string{}, artIDs: map[string]string{"rev_manifest": revArt.ArtifactID},
	}

	addOcc := func(label, title, vulnClass, cwe, sev, disp, ck, validity, level, precond, reasoning string, humanApproved, addReview bool, reviewVerdict string, addExecBlocked bool) {
		now := time.Now().UTC().UnixMilli()
		detRaw, _ := json.Marshal(map[string]any{
			"preconditions": precond,
			"source_expr":   "argv[1] at " + filepath.Join(projDir, "src", "app.c"),
			"sink_expr":     "system(u)",
			"trace":         []string{"main -> handle", "路径 C:\\Users\\alice\\work\\secret.c"},
			"reasoning":     reasoning,
			"verify_note":   "verified_e1",
		})
		detArt, err := db.PutArtifact(ctx, proj.ProjectID, "review", detRaw, false)
		if err != nil {
			t.Fatal(err)
		}
		f.artIDs[label+"_detail"] = detArt.ArtifactID
		fid := ulid.Make().String()
		occID := ulid.Make().String()
		f.occIDs[label] = occID

		var sessID string
		if addReview {
			sessID = ulid.Make().String()
		}
		if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO findings (finding_id, project_id, title, vuln_class, cwe_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
				fid, proj.ProjectID, title, vulnClass, cwe, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO finding_occurrences
				(occurrence_id, finding_id, task_id, revision_id, file_path, start_line, end_line, symbol_ref, file_hash,
				 disposition, change_kind, validity, evidence_level, severity, detail_art_id, updated_at)
				VALUES (?, ?, ?, ?, 'src/app.c', 1, 4, 'handle', ?, ?, ?, ?, ?, ?, ?, ?)`,
				occID, fid, task.TaskID, rev.RevisionID, srcHash, disp, ck, validity, level, sev, detArt.ArtifactID, now); err != nil {
				return err
			}
			if humanApproved {
				if _, err := tx.ExecContext(ctx, `INSERT INTO approvals
					(approval_id, project_id, task_id, occurrence_id, action, target_ref, decision, actor, reason, created_at)
					VALUES (?, ?, ?, ?, 'finding_decide', ?, 'approved', 'alice@corp.local', '确认风险', ?)`,
					ulid.Make().String(), proj.ProjectID, task.TaskID, occID, occID, now); err != nil {
					return err
				}
			}
			if addReview {
				if err := db.CreateSession(ctx, tx, &store.Session{
					SessionID: sessID, ProjectID: proj.ProjectID, RevisionID: rev.RevisionID,
					Mode: "audit", Role: "verifier", PISessionPath: filepath.Join(dataDir, "sessions", sessID+".jsonl"),
				}); err != nil {
					return err
				}
			}
			if addExecBlocked {
				if _, err := tx.ExecContext(ctx, `INSERT INTO executions
					(execution_id, task_id, occurrence_id, revision_id, kind, status, command_text, reason, started_at, ended_at)
					VALUES (?, ?, ?, ?, 'patch_proof', 'blocked', '', 'container_runtime_unavailable', ?, ?)`,
					ulid.Make().String(), task.TaskID, occID, rev.RevisionID, now, now); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if addReview {
			pkgArt, _ := db.PutArtifact(ctx, proj.ProjectID, "review", []byte(`{"pkg":"ok"}`), false)
			evArt, _ := db.PutArtifact(ctx, proj.ProjectID, "review", []byte(`{"verdict":"`+reviewVerdict+`","counter_evidence":["需关注 sk-proj1234567890abcdef"]}`), false)
			f.artIDs[label+"_pkg"] = pkgArt.ArtifactID
			f.artIDs[label+"_ev"] = evArt.ArtifactID
			if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO finding_reviews
					(review_id, occurrence_id, round, session_id, model_name, is_heterogeneous, package_art_id, verdict, evidence_art_id, created_at)
					VALUES (?, ?, 1, ?, 'verifier-m', 1, ?, ?, ?, ?)`,
					ulid.Make().String(), occID, sessID, pkgArt.ArtifactID, reviewVerdict, evArt.ArtifactID, now-1000)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	if withFormal {
		addOcc("formal_e4", "命令注入 <script>alert(1)</script>", "command_injection", "CWE-78", "critical",
			"confirmed", "new", "valid", "E4", "可外部触发", "SECRET_SENTINEL_REASON_7766", true, true, "support", false)
		addOcc("formal_e2", "权限校验缺失", "auth_bypass", "CWE-862", "high",
			"confirmed", "new", "valid", "E2", "未校验角色", "内部路径 /home/alice/secrets.txt", true, true, "support", true)
	}
	addOcc("pending_e1", "静态可疑线索", "buffer_overflow", "CWE-120", "medium",
		"pending", "new", "valid", "E1", "", "仅 E1", false, false, "", false)
	addOcc("pending_unaccepted", "E2 但未人工确认", "sql_injection", "CWE-89", "high",
		"pending", "new", "valid", "E2", "", "等待人工", false, true, "support", false)
	addOcc("excluded_item", "已排除误报", "xss", "CWE-79", "low",
		"excluded", "new", "valid", "E2", "", "误报", false, true, "reject", false)
	return f
}

func TestPublishFreezeImmutabilityAndProtection(t *testing.T) {
	ctx := t.Context()
	f := setupFixture(t, true)

	v1, err := PublishReport(ctx, f.db, f.taskID, "alice@corp.local")
	if err != nil {
		t.Fatalf("PublishReport v1: %v", err)
	}
	if v1.Version != 1 || v1.FormalCount != 2 || v1.PendingCount != 2 || v1.ExcludedCount != 1 {
		t.Fatalf("unexpected v1 counts: ver=%d formal=%d pending=%d excl=%d",
			v1.Version, v1.FormalCount, v1.PendingCount, v1.ExcludedCount)
	}
	if v1.ZeroFormalNote != "" {
		t.Fatalf("expected empty zero-formal note when formal=2, got %q", v1.ZeroFormalNote)
	}
	// 验证所有关联原件均被 protected=1 锁定。
	for name, artID := range f.artIDs {
		if strings.HasPrefix(name, "excluded_") {
			continue
		}
		meta, err := f.db.GetArtifact(ctx, artID)
		if err != nil {
			t.Fatalf("GetArtifact %s: %v", name, err)
		}
		if !meta.Protected {
			t.Fatalf("artifact %s (%s) must be protected=1 after publish", name, artID)
		}
	}
	manifestMeta, err := f.db.GetArtifact(ctx, v1.ManifestArtID)
	if err != nil || !manifestMeta.Protected {
		t.Fatalf("manifest artifact must be protected=1, err=%v", err)
	}

	// 导出 v1 初始 JSON。
	out1 := filepath.Join(t.TempDir(), "v1-before.json")
	if _, err := ExportReport(ctx, f.db, ExportRequest{
		ProjectID: f.projID, ReportID: v1.ReportID, Format: FormatJSON, Audience: AudienceDev, OutPath: out1,
	}); err != nil {
		t.Fatalf("export v1 before mutation: %v", err)
	}
	beforeBytes, _ := os.ReadFile(out1)

	// 篡改在线状态：把 formal_e4 改为 resolved，formal_e2 改为 excluded。
	if err := f.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET disposition = 'resolved' WHERE occurrence_id = ?`, f.occIDs["formal_e4"]); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET disposition = 'excluded' WHERE occurrence_id = ?`, f.occIDs["formal_e2"])
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 重导 v1 必须字节级 100% 一致。
	out2 := filepath.Join(t.TempDir(), "v1-after.json")
	if _, err := ExportReport(ctx, f.db, ExportRequest{
		ProjectID: f.projID, ReportID: v1.ReportID, Format: FormatJSON, Audience: AudienceDev, OutPath: out2,
	}); err != nil {
		t.Fatalf("export v1 after mutation: %v", err)
	}
	afterBytes, _ := os.ReadFile(out2)
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("v1 export changed after mutating live finding_occurrences!")
	}

	// 新发布 v2 应反映最新状态。
	v2, err := PublishReport(ctx, f.db, f.taskID, "alice@corp.local")
	if err != nil {
		t.Fatalf("PublishReport v2: %v", err)
	}
	if v2.Version != 2 || v2.FormalCount != 1 || v2.ExcludedCount != 2 {
		t.Fatalf("unexpected v2 counts: ver=%d formal=%d excl=%d", v2.Version, v2.FormalCount, v2.ExcludedCount)
	}
	if v2.Manifest.FormalFindings[0].Disposition != "resolved" || v2.Manifest.FormalFindings[0].VerificationLabel != VerifyLabelPatchProof {
		t.Fatalf("unexpected v2 formal finding: %+v", v2.Manifest.FormalFindings[0])
	}
}

func TestZeroFormalDisclaimerAndFourFormatConsistency(t *testing.T) {
	ctx := t.Context()
	// 先验证零正式收录声明。
	fZero := setupFixture(t, false)
	repZero, err := PublishReport(ctx, fZero.db, fZero.taskID, "local-operator")
	if err != nil {
		t.Fatal(err)
	}
	if repZero.FormalCount != 0 || !strings.Contains(repZero.ZeroFormalNote, "不代表项目无安全漏洞") {
		t.Fatalf("missing zero formal disclaimer: %+v", repZero.ReportSummary)
	}
	for _, fmtName := range []string{FormatJSON, FormatSARIF, FormatMarkdown, FormatHTML} {
		data, err := RenderReport(repZero.Manifest, fmtName, AudienceExec, false)
		if err != nil {
			t.Fatalf("render zero %s: %v", fmtName, err)
		}
		if !strings.Contains(string(data), "不代表项目无安全漏洞") {
			t.Fatalf("%s missing zero formal disclaimer", fmtName)
		}
	}

	// 再验证 4 格式 + HTML 双视图条目编号、数量、版本与 XSS 转义一致性。
	f := setupFixture(t, true)
	rep, err := PublishReport(ctx, f.db, f.taskID, "local-operator")
	if err != nil {
		t.Fatal(err)
	}
	wantIDs := []string{f.occIDs["formal_e4"], f.occIDs["formal_e2"]}
	slices.Sort(wantIDs)

	// JSON
	jsonBytes, err := RenderReport(rep.Manifest, FormatJSON, AudienceDev, false)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ReportManifest
	if err := json.Unmarshal(jsonBytes, &decoded); err != nil {
		t.Fatal(err)
	}
	gotJSON := collectIDs(decoded.FormalFindings)
	if !slices.Equal(gotJSON, wantIDs) || len(decoded.PendingItems) != 2 || decoded.Version != 1 {
		t.Fatalf("json mismatch: got=%v want=%v pending=%d ver=%d", gotJSON, wantIDs, len(decoded.PendingItems), decoded.Version)
	}

	// SARIF 2.1.0
	sarifBytes, err := RenderReport(rep.Manifest, FormatSARIF, AudienceDev, false)
	if err != nil {
		t.Fatal(err)
	}
	var sDoc sarifDoc
	if err := json.Unmarshal(sarifBytes, &sDoc); err != nil {
		t.Fatal(err)
	}
	if sDoc.Version != "2.1.0" || len(sDoc.Runs) != 1 || len(sDoc.Runs[0].Results) != 2 {
		t.Fatalf("invalid sarif: ver=%s runs=%d results=%d", sDoc.Version, len(sDoc.Runs), len(sDoc.Runs[0].Results))
	}
	var gotSARIF []string
	for _, r := range sDoc.Runs[0].Results {
		gotSARIF = append(gotSARIF, r.Properties["occurrence_id"])
	}
	slices.Sort(gotSARIF)
	if !slices.Equal(gotSARIF, wantIDs) || sDoc.Runs[0].Properties.PendingCount != 2 || sDoc.Runs[0].Properties.ExcludedCount != 1 {
		t.Fatalf("sarif mismatch: got=%v want=%v props=%+v", gotSARIF, wantIDs, sDoc.Runs[0].Properties)
	}

	// Markdown / HTML dev / HTML exec
	mdBytes, err := RenderReport(rep.Manifest, FormatMarkdown, AudienceDev, false)
	if err != nil {
		t.Fatal(err)
	}
	htmlDev, err := RenderReport(rep.Manifest, FormatHTML, AudienceDev, false)
	if err != nil {
		t.Fatal(err)
	}
	htmlExec, err := RenderReport(rep.Manifest, FormatHTML, AudienceExec, false)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"markdown":  string(mdBytes),
		"html_dev":  string(htmlDev),
		"html_exec": string(htmlExec),
	} {
		for _, id := range wantIDs {
			if !strings.Contains(body, id) {
				t.Fatalf("%s missing formal occurrence_id %s", name, id)
			}
		}
		if !strings.Contains(body, f.occIDs["pending_e1"]) {
			t.Fatalf("%s missing pending occurrence_id", name)
		}
		if strings.Contains(body, f.occIDs["excluded_item"]) {
			t.Fatalf("%s must not include excluded occurrence_id", name)
		}
		if !strings.Contains(body, "v1") {
			t.Fatalf("%s missing version v1", name)
		}
		if strings.Contains(name, "html") && strings.Contains(body, "<script>alert(1)</script>") {
			t.Fatalf("%s failed to escape XSS payload", name)
		}
	}
	if !strings.Contains(string(htmlDev), VerifyLabelPatchProof) || !strings.Contains(string(htmlDev), VerifyLabelStaticOnly) {
		t.Fatal("html_dev missing verification labels")
	}
}

func TestRedactionZeroLeakageAndOriginalIntact(t *testing.T) {
	ctx := t.Context()
	f := setupFixture(t, true)
	rep, err := PublishReport(ctx, f.db, f.taskID, "alice@corp.local")
	if err != nil {
		t.Fatal(err)
	}
	policy := RedactionPolicy{
		MaskLocalPaths:   true,
		MaskCodeSnippets: true,
		MaskSensitiveIDs: true,
		ExtraPatterns:    []string{"SECRET_SENTINEL_REASON_7766"},
	}
	preview, err := PreviewRedactionForReport(ctx, f.db, f.projID, rep.ReportID, policy)
	if err != nil {
		t.Fatal(err)
	}
	if preview.LocalPathsMasked == 0 || preview.SnippetsMasked == 0 || preview.SecretsMasked == 0 || preview.ExtraPatternsMasked == 0 {
		t.Fatalf("expected non-zero redaction stats, got %+v", preview)
	}

	sentinels := []string{
		f.projDir,
		`C:\Users\alice\work\secret.c`,
		`/home/alice/secrets.txt`,
		"SECRET_SENTINEL_CODE_9988",
		"SECRET_SENTINEL_REASON_7766",
		"sk-proj1234567890abcdef",
		"alice@corp.local",
	}
	dir := t.TempDir()
	for _, spec := range []struct {
		fmt, aud, ext string
	}{
		{FormatJSON, AudienceDev, ".json"},
		{FormatSARIF, AudienceDev, ".sarif"},
		{FormatMarkdown, AudienceDev, ".md"},
		{FormatHTML, AudienceDev, ".dev.html"},
		{FormatHTML, AudienceExec, ".exec.html"},
	} {
		out := filepath.Join(dir, "report"+spec.ext)
		rec, err := ExportReport(ctx, f.db, ExportRequest{
			ProjectID: f.projID, ReportID: rep.ReportID,
			Format: spec.fmt, Audience: spec.aud, OutPath: out, Redaction: policy,
		})
		if err != nil {
			t.Fatalf("export %s: %v", spec.ext, err)
		}
		if !rec.Redacted || rec.Status != "succeeded" {
			t.Fatalf("unexpected export record: %+v", rec)
		}
		bodyBytes, _ := os.ReadFile(out)
		body := string(bodyBytes)
		for _, s := range sentinels {
			if strings.Contains(body, s) {
				t.Fatalf("redaction leaked sentinel %q in %s", s, spec.ext)
			}
		}
	}

	// 确认冻结原件本身未被脱敏覆盖。
	orig, err := GetReport(ctx, f.db, f.projID, rep.ReportID)
	if err != nil {
		t.Fatal(err)
	}
	if orig.Manifest.ProjectRoot != f.projDir || !strings.Contains(orig.Manifest.FormalFindings[0].CodeSnippet, "SECRET_SENTINEL_CODE_9988") {
		t.Fatal("original frozen manifest was mutated by redaction!")
	}
}

func TestExportFailureIsolationAndZeroModelCalls(t *testing.T) {
	ctx := t.Context()
	f := setupFixture(t, true)
	rep, err := PublishReport(ctx, f.db, f.taskID, "local-operator")
	if err != nil {
		t.Fatal(err)
	}

	// 目标是一个已存在的目录，写入必然失败。
	badTarget := t.TempDir()
	recFail, err := ExportReport(ctx, f.db, ExportRequest{
		ProjectID: f.projID, ReportID: rep.ReportID, Format: FormatMarkdown, Audience: AudienceDev, OutPath: badTarget,
	})
	if err == nil || recFail == nil || recFail.Status != "failed" {
		t.Fatalf("expected failed export record, got rec=%+v err=%v", recFail, err)
	}

	// 其他格式仍正常导出。
	goodOut := filepath.Join(t.TempDir(), "ok.json")
	recOK, err := ExportReport(ctx, f.db, ExportRequest{
		ProjectID: f.projID, ReportID: rep.ReportID, Format: FormatJSON, Audience: AudienceDev, OutPath: goodOut,
	})
	if err != nil || recOK.Status != "succeeded" {
		t.Fatalf("good export failed: rec=%+v err=%v", recOK, err)
	}

	// 核实 exports_json 同时保留了失败与成功两条记录，且原报告完整可读。
	reloaded, err := GetReport(ctx, f.db, f.projID, rep.ReportID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Exports) != 2 || reloaded.Exports[0].Status != "failed" || reloaded.Exports[1].Status != "succeeded" {
		t.Fatalf("unexpected exports history: %+v", reloaded.Exports)
	}

	// 篡改 Manifest 原件 1 字节必须被校验拦截。
	meta, _ := f.db.GetArtifact(ctx, rep.ManifestArtID)
	absArt := filepath.Join(f.dataDir, "artifacts", filepath.FromSlash(meta.StoragePath))
	raw, _ := os.ReadFile(absArt)
	_ = os.Chmod(absArt, 0o644)
	raw[len(raw)-1] ^= 0x01
	if err := os.WriteFile(absArt, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportReport(ctx, f.db, ExportRequest{
		ProjectID: f.projID, ReportID: rep.ReportID, Format: FormatJSON, OutPath: filepath.Join(t.TempDir(), "tamper.json"),
	}); !errors.Is(err, store.ErrArtifactCorrupted) {
		t.Fatalf("expected ErrArtifactCorrupted on tampered manifest, got %v", err)
	}

	var calls int
	if err := f.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls`).Scan(&calls); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("expected 0 model_calls, got %d", calls)
	}
}

func TestReportIncludesBusinessImpactObligationsAndRedactsNewFields(t *testing.T) {
	ctx := t.Context()
	f := setupFixture(t, true)
	occID := f.occIDs["formal_e4"]
	secretToken := "sk-secretreporttoken987654"
	absPath := filepath.Join(f.projDir, "src", "app.c")

	// 为已有正式问题写入包含业务背景、可达性、业务影响、分析过程与证明义务的原件，并标记一个提前停止的工作项。
	detRaw, _ := json.Marshal(detailJSON{
		Preconditions:   "外部请求直达",
		BusinessContext: "核心支付网关 " + absPath,
		Reachability:    "HTTP 路由 -> handle_pay -> vuln.c:5",
		BusinessImpact:  "攻击者可越权篡改账单并泄漏 " + secretToken,
		SourceExpr:      "recv",
		SinkExpr:        "strcpy",
		Trace:           []string{"recv", "strcpy"},
		AnalysisSteps:   []string{"定位入口 " + absPath, "确认无长度校验"},
		Reasoning:       "完整污点链未净化",
	})
	detArt, err := f.db.PutArtifact(ctx, f.projID, "review", detRaw, false)
	if err != nil {
		t.Fatal(err)
	}
	revEvRaw, _ := json.Marshal(reviewEvidenceJSON{
		SupportingRefs: []string{"vuln.c:5"},
		Obligations: []audit.ProofObligation{
			{ID: "reachability", Label: "外部入口真实可达性", Status: "proven", CodeRefs: []string{"vuln.c:4"}, Note: "已核验 " + absPath},
			{ID: "business_impact", Label: "对业务造成具体可评估影响", Status: "proven", Note: "可泄露 " + secretToken},
		},
		ReachabilityCheck:   "确认外部可达",
		BusinessImpactCheck: "造成资金与敏感信息泄露",
		AnalysisProcess:     "核查 " + absPath + " 确认无上游校验",
	})
	revEvArt, err := f.db.PutArtifact(ctx, f.projID, "review", revEvRaw, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET detail_art_id = ? WHERE occurrence_id = ?`, detArt.ArtifactID, occID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE finding_reviews SET evidence_art_id = ? WHERE occurrence_id = ?`, revEvArt.ArtifactID, occID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE work_items SET skip_reason = 'stopped:max_steps_reached' WHERE task_id = ? AND state = 'completed'`, f.taskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := PublishReport(ctx, f.db, f.taskID, "alice@corp.local")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(rep.Manifest.Coverage.Limitations, ";"), "提前停止") {
		t.Fatalf("expected early-stop limitation recorded in report, got %+v", rep.Manifest.Coverage.Limitations)
	}

	redacted, _ := ApplyRedaction(rep.Manifest, DefaultRedactionPolicy())
	for _, fmtName := range []string{FormatMarkdown, FormatHTML, FormatJSON, FormatSARIF} {
		aud := AudienceDev
		if fmtName == FormatHTML {
			// 同时验证管理视图包含业务影响与可达性。
			execBytes, err := RenderReport(redacted, FormatHTML, AudienceExec, true)
			if err != nil {
				t.Fatal(err)
			}
			execText := string(execBytes)
			if !strings.Contains(execText, "攻击者可越权篡改账单") || !strings.Contains(execText, "HTTP 路由") {
				t.Fatalf("exec HTML missing business impact or reachability")
			}
		}
		outBytes, err := RenderReport(redacted, fmtName, aud, true)
		if err != nil {
			t.Fatalf("render %s: %v", fmtName, err)
		}
		text := string(outBytes)
		if strings.Contains(text, secretToken) || strings.Contains(text, f.projDir) {
			t.Fatalf("%s leaked sensitive token or root path after redaction", fmtName)
		}
		if fmtName == FormatMarkdown || fmtName == FormatHTML {
			for _, want := range []string{"核心支付网关", "HTTP 路由", "攻击者可越权篡改账单", "外部入口真实可达性", "确认无上游校验"} {
				if !strings.Contains(text, want) {
					t.Fatalf("%s missing expected analysis section %q", fmtName, want)
				}
			}
		}
	}
}

func collectIDs(list []ReportFinding) []string {
	out := make([]string, len(list))
	for i, f := range list {
		out[i] = f.OccurrenceID
	}
	slices.Sort(out)
	return out
}
