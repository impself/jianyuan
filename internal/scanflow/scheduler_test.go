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
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

func TestSchedulerEightConcurrencyCap(t *testing.T) {
	ctx := t.Context()
	db, _, taskID := seedScanflowTask(t, 24)
	sched := New(db, nil, 0) // 默认 8
	if sched.MaxConcurrency() != 8 {
		t.Fatalf("expected default concurrency 8, got %d", sched.MaxConcurrency())
	}

	var cur, peak, executed atomic.Int64
	err := sched.RunWorkItems(ctx, taskID, func(_ context.Context, _ string, _ WorkItem) error {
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
	})
	if err != nil {
		t.Fatal(err)
	}
	if executed.Load() != 24 {
		t.Fatalf("expected 24 executed items, got %d", executed.Load())
	}
	if peak.Load() > 8 || peak.Load() < 2 {
		t.Fatalf("unexpected peak concurrency: %d (want 2..8)", peak.Load())
	}
	task, err := db.GetTask(ctx, taskID)
	if err != nil || task.State != "completed" {
		t.Fatalf("expected completed task, got %+v err=%v", task, err)
	}
}

func TestSchedulerLimitPauseResumeAndCrashRecovery(t *testing.T) {
	ctx := t.Context()
	db, proxy, taskID := seedScanflowTask(t, 10)
	sched := New(db, proxy, 2)

	var mu sync.Mutex
	completedBeforePause := map[string]bool{}
	counts := map[string]int{}
	var doneBeforePause atomic.Int64

	// 前 4 个完成后触发 modelproxy.ErrLimitReached 熔断暂停。
	err := sched.RunWorkItems(ctx, taskID, func(_ context.Context, _ string, item WorkItem) error {
		if doneBeforePause.Add(1) > 4 {
			return fmt.Errorf("proxy: %w", modelproxy.ErrLimitReached)
		}
		mu.Lock()
		completedBeforePause[item.ItemID] = true
		counts[item.ItemID]++
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("pause on limit should not return fatal error, got %v", err)
	}
	task, err := db.GetTask(ctx, taskID)
	if err != nil || task.State != "paused" {
		t.Fatalf("expected paused after limit reached, got %+v err=%v", task, err)
	}

	// 模拟崩溃：人为把一条 queued work_item 置 running、task 置 running、写入一条遗留 sending model_call。
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state = 'running' WHERE task_id = ?`, taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'running' WHERE item_id IN (SELECT item_id FROM work_items WHERE task_id = ? AND state = 'queued' LIMIT 1)`, taskID); err != nil {
			return err
		}
		var sid string
		if err := tx.QueryRowContext(ctx, `SELECT session_id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO model_calls (call_id, task_id, session_id, provider, model, state, created_at)
			VALUES ('crash-call-1', ?, ?, 'mock', 'm', 'sending', ?)`, taskID, sid, time.Now().UTC().UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 恢复自检：task 转 paused(app_restarted)、running item 回 queued、sending call 标 unknown。
	rep, err := sched.RecoverOnStartup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PausedTasks != 1 || rep.RequeuedItems != 1 || rep.UnknownModelCall != 1 {
		t.Fatalf("unexpected recovery report: %+v", rep)
	}
	var callState string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT state FROM model_calls WHERE call_id = 'crash-call-1'`).Scan(&callState); err != nil || callState != "unknown" {
		t.Fatalf("expected sending call marked unknown, got %q err=%v", callState, err)
	}

	// 续跑：前 4 项已完成绝不重跑（执行次数严格为 1），剩余补齐后终态 completed。
	if err := sched.Resume(ctx, taskID, func(_ context.Context, _ string, item WorkItem) error {
		mu.Lock()
		counts[item.ItemID]++
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(completedBeforePause) != 4 {
		t.Fatalf("expected 4 items completed before pause, got %d", len(completedBeforePause))
	}
	for itemID := range completedBeforePause {
		if counts[itemID] != 1 {
			t.Fatalf("completed item %s was rerun: count=%d", itemID, counts[itemID])
		}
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

func seedScanflowTask(t *testing.T, itemCount int) (*store.DB, *modelproxy.Proxy, string) {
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
	return db, proxy, task.TaskID
}
