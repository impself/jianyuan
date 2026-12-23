package app

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"yuanjian/internal/audit"
	"yuanjian/internal/scanflow"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestAuditChatVsFormalAuditIsolation(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "app.py"), []byte("def f(): return 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	proj := &store.Project{RootPath: rootDir, Name: "iso", AllowedPaths: []string{"."}, DeniedPaths: []string{".git"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, proj) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	chatSess := &store.Session{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Mode: "audit", Role: "main", PISessionPath: filepath.Join(dataDir, "c.jsonl")}
	chatTask := &store.Task{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Kind: kindAuditChat, State: "running", CurrentStage: "init"}
	formalTask := &store.Task{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Kind: audit.SceneBusiness, State: "running", CurrentStage: "stage2"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateSession(ctx, tx, chatSess); err != nil {
			return err
		}
		chatTask.SessionID = &chatSess.SessionID
		if err := db.CreateTask(ctx, tx, chatTask); err != nil {
			return err
		}
		return db.CreateTask(ctx, tx, formalTask)
	}); err != nil {
		t.Fatal(err)
	}

	// 1) ChatService.RecoverInterrupted 只能取消聊天任务，不得取消正式 audit_business 任务。
	chatSvc := NewChatService(db, vault, nil, ChatRuntime{DataDir: dataDir})
	if _, err := chatSvc.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	gotChat, err := db.GetTask(ctx, chatTask.TaskID)
	if err != nil || gotChat.State != "cancelled" {
		t.Fatalf("expected chat task cancelled, got %+v err=%v", gotChat, err)
	}
	gotFormal, err := db.GetTask(ctx, formalTask.TaskID)
	if err != nil || gotFormal.State != "running" {
		t.Fatalf("formal audit_business task must stay running after chat recovery, got %+v err=%v", gotFormal, err)
	}

	// 2) AuditService.ListAuditTasks 不得混入审计聊天任务。
	sched := scanflow.New(db, nil, 0)
	auditSvc := NewAuditService(db, nil, AuditRuntime{Scheduler: sched, Vault: vault, DataDir: dataDir})
	tasks, err := auditSvc.ListAuditTasks(ctx, proj.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].TaskID != formalTask.TaskID {
		t.Fatalf("expected only formal audit task listed, got %+v", tasks)
	}

	// 3) 恢复时 ScanFlow 只暂停正式审计任务。
	rep, err := sched.RecoverOnStartup(ctx)
	if err != nil || rep.PausedTasks != 1 {
		t.Fatalf("expected scanflow to pause exactly 1 formal task, got %+v err=%v", rep, err)
	}
	gotFormalAfter, _ := db.GetTask(ctx, formalTask.TaskID)
	if gotFormalAfter.State != "paused" {
		t.Fatalf("expected formal task paused, got %+v", gotFormalAfter)
	}

	// 4) StartFullAudit 缺配置/密钥时返回明确错误（不创建孤儿任务）。
	if _, err := auditSvc.StartFullAudit(ctx, AuditPipelineRequest{
		Plan:  audit.AuditPlanRequest{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Scene: audit.SceneFull},
		Model: ModelConfig{Provider: "missing", BaseURL: "https://api.example.com", Model: "m", API: "openai-completions"},
	}); err == nil {
		t.Fatalf("expected StartFullAudit rejected when runtime/key missing")
	}
}
