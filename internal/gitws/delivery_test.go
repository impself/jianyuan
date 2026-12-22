package gitws

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func setupGateRepo(t *testing.T) (gitBin, repoDir, remoteDir string, db *store.DB, project *store.Project) {
	t.Helper()
	ctx := t.Context()
	var err error
	gitBin, err = ResolveGitBin()
	if err != nil {
		t.Fatalf("ResolveGitBin: %v", err)
	}
	dataDir := t.TempDir()
	remoteDir = filepath.Join(t.TempDir(), "remote.git")
	repoDir = filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGit(ctx, gitBin, t.TempDir(), "init", "--bare", remoteDir); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGit(ctx, gitBin, repoDir, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGit(ctx, gitBin, repoDir, "remote", "add", "origin", remoteDir); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	project = &store.Project{RootPath: repoDir, Name: "git-gate", IsGitRepo: true, GatePreset: "personal"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	return gitBin, repoDir, remoteDir, db, project
}

func insertFindingOccurrence(t *testing.T, db *store.DB, projectID, revID, occID, filePath, disposition, severity string) {
	t.Helper()
	ctx := t.Context()
	art, err := db.PutArtifact(ctx, projectID, "brief", []byte(`{"detail":"x"}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		task := &store.Task{ProjectID: projectID, RevisionID: revID, Kind: "audit_full", State: "completed"}
		if err := db.CreateTask(ctx, tx, task); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO findings (finding_id, project_id, title, vuln_class, created_at) VALUES (?, ?, 'SQLi', 'sql_injection', 1)`, "f_"+occID, projectID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO finding_occurrences
			(occurrence_id, finding_id, task_id, revision_id, file_path, start_line, end_line, file_hash, disposition, severity, detail_art_id, updated_at)
			VALUES (?, ?, ?, ?, ?, 1, 1, 'sha256:x', ?, ?, ?, 1)`,
			occID, "f_"+occID, task.TaskID, revID, filePath, disposition, severity, art.ArtifactID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryGatesScopePresetsAndOneShotWaiver(t *testing.T) {
	ctx := t.Context()
	gitBin, repoDir, remoteDir, db, project := setupGateRepo(t)

	// 刻意不配置仓库级 user.name / user.email，验证 Commit 在隔离全局 gitconfig 下仍使用操作者署名成功提交。
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stage(ctx, gitBin, repoDir, []string{"app.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Commit(ctx, db, CommitRequest{GitBin: gitBin, RepoDir: repoDir, ProjectID: project.ProjectID, Actor: "alice", Message: "init"}); err != nil {
		t.Fatalf("commit without local git identity failed: %v", err)
	}
	if _, err := Push(ctx, db, PushRequest{GitBin: gitBin, RepoDir: repoDir, Remote: "origin", Branch: "main", ProjectID: project.ProjectID, Actor: "alice"}); err != nil {
		t.Fatal(err)
	}

	rev, err := workspace.CreateRevision(ctx, db, project)
	if err != nil {
		t.Fatal(err)
	}
	// app.txt 存在 confirmed high；other.txt 存在 pending high（未确认候选，不得拦截）。
	insertFindingOccurrence(t, db, project.ProjectID, rev.RevisionID, "occ_confirmed", "app.txt", "confirmed", "high")
	insertFindingOccurrence(t, db, project.ProjectID, rev.RevisionID, "occ_pending", "other.txt", "pending", "high")

	// 1) 修改普通文档 README.md：不在 app.txt 范围内，personal Commit 与 Push 均应放行；other.txt 的 pending 候选不拦截。
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "other.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stage(ctx, gitBin, repoDir, []string{"README.md", "other.txt"}); err != nil {
		t.Fatal(err)
	}
	if dec, _, err := Commit(ctx, db, CommitRequest{GitBin: gitBin, RepoDir: repoDir, ProjectID: project.ProjectID, Actor: "alice", Message: "docs"}); err != nil || !dec.Allowed {
		t.Fatalf("docs commit should pass scope gate: dec=%+v err=%v", dec, err)
	}
	if dec, err := Push(ctx, db, PushRequest{GitBin: gitBin, RepoDir: repoDir, Remote: "origin", Branch: "main", ProjectID: project.ProjectID, Actor: "alice"}); err != nil || !dec.Allowed {
		t.Fatalf("docs push should not be blocked by unrelated file finding: dec=%+v err=%v", dec, err)
	}
	baseRemoteOID, err := RunGit(ctx, gitBin, remoteDir, "rev-parse", "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}

	// 2) 修改 app.txt：personal 本地 Commit 仅提示不拦截！
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stage(ctx, gitBin, repoDir, []string{"app.txt"}); err != nil {
		t.Fatal(err)
	}
	commitDec, _, err := Commit(ctx, db, CommitRequest{GitBin: gitBin, RepoDir: repoDir, ProjectID: project.ProjectID, Actor: "alice", Message: "v2"})
	if err != nil || !commitDec.Allowed || len(commitDec.Warnings) == 0 {
		t.Fatalf("personal local commit should warn and allow: dec=%+v err=%v", commitDec, err)
	}

	// 3) strict 模式 Push 硬拦截且禁豁免，远端指针不变。
	if _, err := Push(ctx, db, PushRequest{GitBin: gitBin, RepoDir: repoDir, Remote: "origin", Branch: "main", ProjectID: project.ProjectID, Actor: "alice", Preset: "strict"}); !errors.Is(err, ErrGateBlocked) {
		t.Fatalf("strict push = %v, want ErrGateBlocked", err)
	}
	target, err := InspectDeliveryTarget(ctx, gitBin, repoDir, "git_push", "origin", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordWaiver(ctx, db, WaiverRequest{ProjectID: project.ProjectID, Action: "git_push", Remote: "origin", Branch: "main", CommitOID: target.CommitOID, DiffHash: target.DiffHash, Preset: "strict", Actor: "alice", Reason: "try"}); !errors.Is(err, ErrWaiverDenied) {
		t.Fatalf("strict waiver = %v, want ErrWaiverDenied", err)
	}
	afterBlockedOID, _ := RunGit(ctx, gitBin, remoteDir, "rev-parse", "refs/heads/main")
	if strings.TrimSpace(string(afterBlockedOID)) != strings.TrimSpace(string(baseRemoteOID)) {
		t.Fatalf("remote moved while blocked: %s -> %s", baseRemoteOID, afterBlockedOID)
	}

	// 4) 切分支后 Push 显式目标分支 main 仍基于 refs/heads/main 计算并推送锁定 commit，不会误推当前分支。
	if _, err := RunGit(ctx, gitBin, repoDir, "checkout", "-b", "scratch"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "scratch.txt"), []byte("tmp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGit(ctx, gitBin, repoDir, "add", "scratch.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGit(ctx, gitBin, repoDir, "-c", "user.name=alice", "-c", "user.email=a@local", "commit", "-m", "scratch"); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordWaiver(ctx, db, WaiverRequest{
		ProjectID: project.ProjectID, Action: "git_push", Remote: "origin", Branch: "main",
		CommitOID: target.CommitOID, DiffHash: target.DiffHash, Actor: "alice", Reason: "one-shot approved",
	}); err != nil {
		t.Fatal(err)
	}
	dec, err := Push(ctx, db, PushRequest{
		GitBin: gitBin, RepoDir: repoDir, Remote: "origin", Branch: "main",
		ProjectID: project.ProjectID, Actor: "alice", ExpectedCommitOID: target.CommitOID, ExpectedDiffHash: target.DiffHash,
	})
	if err != nil || !dec.Allowed || dec.WaivedByApprovalID == "" {
		t.Fatalf("push with matching waiver failed: %+v err=%v", dec, err)
	}
	remoteMain, err := RunGit(ctx, gitBin, remoteDir, "rev-parse", "refs/heads/main")
	if err != nil || strings.TrimSpace(string(remoteMain)) != target.CommitOID {
		t.Fatalf("remote main = %q, want locked commit %q (err=%v)", remoteMain, target.CommitOID, err)
	}

	// 5) 同一豁免第二次使用必须被拒绝！
	if _, err := EvaluateAndConsumeGate(ctx, db, GateRequest{
		ProjectID: project.ProjectID, Action: "git_push", Remote: "origin", Branch: "main",
		CommitOID: target.CommitOID, DiffHash: target.DiffHash, ChangedFiles: target.ChangedFiles,
	}, "alice"); err != nil {
		t.Fatal(err)
	}
	secondDec, err := EvaluateGate(ctx, db, GateRequest{
		ProjectID: project.ProjectID, Action: "git_push", Remote: "origin", Branch: "main",
		CommitOID: target.CommitOID, DiffHash: target.DiffHash, ChangedFiles: target.ChangedFiles,
	})
	if err != nil || secondDec.Allowed || secondDec.WaivedByApprovalID != "" {
		t.Fatalf("consumed waiver must not be reusable: %+v err=%v", secondDec, err)
	}

	// 原漏洞状态必须保持 confirmed 不变！
	var disp string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT disposition FROM finding_occurrences WHERE occurrence_id = 'occ_confirmed'`).Scan(&disp); err != nil || disp != "confirmed" {
		t.Fatalf("waiver altered disposition: %q (%v)", disp, err)
	}

	// 6) strict 模式下修改高风险文件（无漏洞记录、无检查覆盖）必须被拦截且禁豁免！
	if err := os.MkdirAll(filepath.Join(repoDir, "auth"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "auth", "login.go"), []byte("package auth\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stage(ctx, gitBin, repoDir, []string{"auth/login.go"}); err != nil {
		t.Fatal(err)
	}
	project.GatePreset = "strict"
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.UpdateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	if dec, _, err := Commit(ctx, db, CommitRequest{GitBin: gitBin, RepoDir: repoDir, ProjectID: project.ProjectID, Actor: "alice", Message: "auth"}); !errors.Is(err, ErrGateBlocked) || dec == nil || len(dec.UncoveredHighRiskFiles) != 1 || dec.WaiverAllowed {
		t.Fatalf("strict uncovered high-risk commit must block without waiver: dec=%+v err=%v", dec, err)
	}
	project.GatePreset = "team"
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.UpdateProject(ctx, tx, project) }); err != nil {
		t.Fatal(err)
	}
	req := CommitRequest{GitBin: gitBin, RepoDir: repoDir, ProjectID: project.ProjectID, Actor: "alice", Message: "auth"}
	if dec, _, err := Commit(ctx, db, req); !errors.Is(err, ErrGateBlocked) || dec == nil || !dec.RequiresConfirm {
		t.Fatalf("missing confirmation: %+v %v", dec, err)
	}
	req.ConfirmUncovered = true
	if _, _, err := Commit(ctx, db, req); err != nil {
		t.Fatal(err)
	}
}
