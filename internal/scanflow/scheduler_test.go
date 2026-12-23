package scanflow

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yuanjian/internal/modelproxy"
	"yuanjian/internal/piworker"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestSchedulerEightConcurrencyCap(t *testing.T) {
	ctx := t.Context()
	db, _, task1, _ := seedScanflowTask(t, 12)
	task2 := addSecondTask(t, db, task1, 12)
	sched := New(db, nil, 0) // 默认上限 8（跨任务共享）
	if sched.MaxConcurrency() != 8 {
		t.Fatalf("expected default concurrency 8, got %d", sched.MaxConcurrency())
	}

	var cur, peak, executed atomic.Int64
	work := func(_ context.Context, _ string, _ WorkItem) error {
		c := cur.Add(1)
		for {
			p := peak.Load()
			if c <= p || peak.CompareAndSwap(p, c) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		cur.Add(-1)
		executed.Add(1)
		return nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, id := range []string{task1, task2} {
		wg.Go(func() { errs <- sched.RunWorkItems(ctx, id, work) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if executed.Load() != 24 {
		t.Fatalf("expected 24 executed items, got %d", executed.Load())
	}
	if peak.Load() > 8 || peak.Load() < 2 {
		t.Fatalf("shared concurrency cap violated: peak=%d (want 2..8 across 2 tasks)", peak.Load())
	}
	// Stage 2 完成后任务必须保持 running (stage2_done)，绝不提前标为 completed。
	t1, err := db.GetTask(ctx, task1)
	if err != nil || t1.State != "running" || t1.CurrentStage != "stage2_done" {
		t.Fatalf("expected stage2_done/running before CompleteTask, got %+v err=%v", t1, err)
	}
	if err := sched.CompleteTask(ctx, task1, ""); err != nil {
		t.Fatal(err)
	}
	t1Done, err := db.GetTask(ctx, task1)
	if err != nil || t1Done.State != "completed" {
		t.Fatalf("expected completed after CompleteTask, got %+v err=%v", t1Done, err)
	}
}

func TestSchedulerLimitPauseResumeAndCrashRecovery(t *testing.T) {
	ctx := t.Context()
	db, proxy, taskID, sessionID := seedScanflowTask(t, 10)
	sched := New(db, proxy, 2)

	var mu sync.Mutex
	completedBeforePause := map[string]bool{}
	counts := map[string]int{}
	var doneBeforePause atomic.Int64

	// 前 4 个完成后触发真实 piworker.RunnerError(MODEL_HTTP_429) 熔断暂停。
	err := sched.RunWorkItems(ctx, taskID, func(_ context.Context, _ string, item WorkItem) error {
		if doneBeforePause.Add(1) > 4 {
			return &piworker.RunnerError{ReqID: "r1", Code: "MODEL_HTTP_429", Message: "YUANJIAN_LIMIT_REACHED"}
		}
		mu.Lock()
		completedBeforePause[item.ItemID] = true
		counts[item.ItemID]++
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("pause on 429 should not return fatal error, got %v", err)
	}
	task, err := db.GetTask(ctx, taskID)
	if err != nil || task.State != "paused" || task.PauseReason == nil || *task.PauseReason != "usage_limit_reached" {
		t.Fatalf("expected paused(usage_limit_reached) after MODEL_HTTP_429, got %+v err=%v", task, err)
	}

	// 模拟崩溃：额外插入一条 running 的聊天任务（session_id IS NOT NULL），RecoverOnStartup 不得误暂停它。
	chatTask := &store.Task{ProjectID: task.ProjectID, SessionID: &sessionID, RevisionID: task.RevisionID, Kind: "audit_business", State: "running", CurrentStage: "init"}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateTask(ctx, tx, chatTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state = 'running' WHERE task_id = ?`, taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'running' WHERE item_id IN (SELECT item_id FROM work_items WHERE task_id = ? AND state = 'queued' LIMIT 1)`, taskID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, task_id, session_id, provider, model, state, created_at)
			VALUES ('crash-call-1', ?, ?, 'mock', 'm', 'sending', ?)`, taskID, sessionID, time.Now().UTC().UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := sched.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PausedTasks != 1 || rep.RequeuedItems != 1 || rep.UnknownModelCall != 1 {
		t.Fatalf("unexpected recovery report (must exclude chat task): %+v", rep)
	}
	ct, err := db.GetTask(ctx, chatTask.TaskID)
	if err != nil || ct.State != "running" {
		t.Fatalf("chat task must not be paused by scanflow RecoverOnStartup, got %+v err=%v", ct, err)
	}
	var callState string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT state FROM model_calls WHERE call_id = 'crash-call-1'`).Scan(&callState); err != nil || callState != "unknown" {
		t.Fatalf("expected sending call marked unknown, got %q err=%v", callState, err)
	}

	// 续跑：前 4 项已完成绝不重跑，剩余补齐后显式 CompleteTask 置 completed。
	if err := sched.Resume(ctx, taskID, func(_ context.Context, _ string, item WorkItem) error {
		mu.Lock()
		counts[item.ItemID]++
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := sched.CompleteTask(ctx, taskID, ""); err != nil {
		t.Fatal(err)
	}
	if len(completedBeforePause) != 4 {
		t.Fatalf("expected 4 items completed before pause, got %d", len(completedBeforePause))
	}
	for itemID, c := range counts {
		if c != 1 {
			t.Fatalf("item %s executed %d times, want 1", itemID, c)
		}
	}
	var completedCount int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM work_items WHERE task_id = ? AND state = 'completed'`, taskID).Scan(&completedCount); err != nil || completedCount != 10 {
		t.Fatalf("expected 10 completed items, got %d err=%v", completedCount, err)
	}

	// 终态防重：重复 Cancel / Pause 不得追加多余 finished 事件。
	if err := sched.Cancel(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if err := sched.Pause(ctx, taskID, "dup"); err != nil {
		t.Fatal(err)
	}
	var finEvents int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM task_events WHERE task_id = ? AND kind = 'finished'`, taskID).Scan(&finEvents); err != nil || finEvents != 1 {
		t.Fatalf("expected exactly 1 finished event, got %d err=%v", finEvents, err)
	}
}

func TestSchedulerPauseNotOverwrittenAndUnknownItemNotRequeued(t *testing.T) {
	ctx := t.Context()
	db, proxy, taskID, sessionID := seedScanflowTask(t, 3)
	sched := New(db, proxy, 2)

	// 1) stage5 暂停后调用 CompleteTask 绝不得覆盖 paused。
	if err := sched.SetTaskStage(ctx, taskID, "stage5"); err != nil {
		t.Fatal(err)
	}
	if err := sched.Pause(ctx, taskID, "user_paused"); err != nil {
		t.Fatal(err)
	}
	if err := sched.CompleteTask(ctx, taskID, "stage5:context canceled"); err != nil {
		t.Fatal(err)
	}
	after, err := db.GetTask(ctx, taskID)
	if err != nil || after.State != "paused" {
		t.Fatalf("expected paused state preserved against CompleteTask, got %+v err=%v", after, err)
	}

	// 2) 遗留 running 工作项关联会话存在 sending/unknown 模型调用时，RecoverOnStartup 不得回滚为 queued（防止重发）。
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'running', session_id = ? WHERE item_id = 'item-00'`, sessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, task_id, session_id, provider, model, state, created_at)
			VALUES ('hunter-unknown-1', ?, ?, 'mock', 'm', 'sending', ?)`, taskID, sessionID, time.Now().UTC().UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.RecoverOnStartup(ctx); err != nil {
		t.Fatal(err)
	}
	var itemState, skipReason string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT state, COALESCE(skip_reason,'') FROM work_items WHERE item_id = 'item-00'`).Scan(&itemState, &skipReason); err != nil {
		t.Fatal(err)
	}
	if itemState != "failed" || skipReason != "unknown_model_call_requires_human" {
		t.Fatalf("expected unknown-call work item quarantined as failed, got %s/%s", itemState, skipReason)
	}
}

func seedScanflowTask(t *testing.T, itemCount int) (*store.DB, *modelproxy.Proxy, string, string) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	rootDir := t.TempDir()
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close(context.Background()) })

	proj := &store.Project{RootPath: rootDir, Name: "sf", AllowedPaths: []string{"."}, DeniedPaths: []string{".git"}}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error { return db.CreateProject(ctx, tx, proj) }); err != nil {
		t.Fatal(err)
	}
	rev, err := workspace.CreateRevision(ctx, db, proj)
	if err != nil {
		t.Fatal(err)
	}
	sess := &store.Session{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Mode: "audit", Role: "main", PISessionPath: dataDir + "/s.jsonl"}
	task := &store.Task{ProjectID: proj.ProjectID, RevisionID: rev.RevisionID, Kind: "audit_full", State: "queued", CurrentStage: "stage1"}
	now := time.Now().UTC().UnixMilli()
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateSession(ctx, tx, sess); err != nil {
			return err
		}
		if err := db.CreateTask(ctx, tx, task); err != nil {
			return err
		}
		for i := range itemCount {
			tier := "A"
			if i >= itemCount/3 {
				tier = "B"
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO work_items (item_id, task_id, file_path, tier, risk_score, state, updated_at)
				VALUES (?, ?, ?, ?, ?, 'queued', ?)`,
				fmt.Sprintf("item-%02d", i), task.TaskID, fmt.Sprintf("f%d.c", i), tier, float64(itemCount-i), now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return db, proxy, task.TaskID, sess.SessionID
}

func addSecondTask(t *testing.T, db *store.DB, refTaskID string, itemCount int) string {
	t.Helper()
	ctx := t.Context()
	ref, err := db.GetTask(ctx, refTaskID)
	if err != nil {
		t.Fatal(err)
	}
	task := &store.Task{ProjectID: ref.ProjectID, RevisionID: ref.RevisionID, Kind: "audit_full", State: "queued", CurrentStage: "stage1"}
	now := time.Now().UTC().UnixMilli()
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateTask(ctx, tx, task); err != nil {
			return err
		}
		for i := range itemCount {
			if _, err := tx.ExecContext(ctx, `INSERT INTO work_items (item_id, task_id, file_path, tier, risk_score, state, updated_at)
				VALUES (?, ?, ?, 'A', ?, 'queued', ?)`,
				fmt.Sprintf("t2-item-%02d", i), task.TaskID, fmt.Sprintf("g%d.c", i), float64(itemCount-i), now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return task.TaskID
}
