package scanflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"yuanjian/internal/modelproxy"
	"yuanjian/internal/store"
)

const (
	DefaultConcurrency = 8
	MinConcurrency     = 1
	MaxConcurrency     = 16
)

// WorkItem 表示调度池派发的单个只读审计工作项。
type WorkItem struct {
	ItemID      string
	TaskID      string
	FilePath    string
	EntrySymbol string
	Tier        string
	RiskScore   float64
	State       string
	BriefArtID  string
	SessionID   string
	SkipReason  string
}

// WorkItemExecutor 执行单个工作项；返回 modelproxy.ErrLimitReached 会触发熔断优雅暂停。
type WorkItemExecutor func(ctx context.Context, taskID string, item WorkItem) error

// RecoveryReport 汇总启动自检修复的遗留任务、工作项与未知模型调用数量。
type RecoveryReport struct {
	PausedTasks      int
	RequeuedItems    int
	UnknownModelCall int64
}

type activeRun struct {
	cancel context.CancelFunc
	paused atomic.Bool
	reason atomic.Value // string
}

// Scheduler 是内置轻量后台并发只读调度池（无外部队列依赖）。
type Scheduler struct {
	db             *store.DB
	proxy          *modelproxy.Proxy
	maxConcurrency int

	mu     sync.Mutex
	active map[string]*activeRun
}

// New 创建调度器；maxConcurrency<=0 时取默认值 8，合法范围为 1..16。
func New(db *store.DB, proxy *modelproxy.Proxy, maxConcurrency int) *Scheduler {
	if maxConcurrency <= 0 {
		maxConcurrency = DefaultConcurrency
	}
	maxConcurrency = min(max(maxConcurrency, MinConcurrency), MaxConcurrency)
	return &Scheduler{
		db:             db,
		proxy:          proxy,
		maxConcurrency: maxConcurrency,
		active:         map[string]*activeRun{},
	}
}

// MaxConcurrency 返回当前调度池实际并发上限。
func (s *Scheduler) MaxConcurrency() int { return s.maxConcurrency }

// RunWorkItems 按 A->B->C 与 risk_score DESC 并发执行任务下所有 queued 工作项。
func (s *Scheduler) RunWorkItems(ctx context.Context, taskID string, exec WorkItemExecutor) error {
	if exec == nil {
		return errors.New("scanflow: executor is nil")
	}
	runCtx, cancel := context.WithCancel(ctx)
	run := &activeRun{cancel: cancel}
	run.reason.Store("")

	s.mu.Lock()
	if _, exists := s.active[taskID]; exists {
		s.mu.Unlock()
		cancel()
		return fmt.Errorf("scanflow: task %s is already running", taskID)
	}
	s.active[taskID] = run
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.active, taskID)
		s.mu.Unlock()
	}()

	if err := s.markTaskRunning(runCtx, taskID); err != nil {
		return err
	}

	sem := make(chan struct{}, s.maxConcurrency)
	var (
		workers    sync.WaitGroup
		stopAll    atomic.Bool
		firstErrMu sync.Mutex
		firstErr   error
	)
	recordErr := func(err error) {
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		firstErrMu.Unlock()
	}

	for {
		if runCtx.Err() != nil || stopAll.Load() {
			break
		}
		// 先获取并发令牌再认领下一条 queued 工作项，确保未真正开工的项保持 queued 以便动态调整优先级或跳过。
		select {
		case sem <- struct{}{}:
		case <-runCtx.Done():
			goto wait
		}
		if runCtx.Err() != nil || stopAll.Load() {
			<-sem
			break
		}
		item, ok, err := s.claimNextQueued(runCtx, taskID)
		if err != nil {
			<-sem
			recordErr(err)
			break
		}
		if !ok {
			<-sem
			break
		}
		workers.Go(func() {
			defer func() { <-sem }()
			if runCtx.Err() != nil || stopAll.Load() {
				_ = s.requeueItem(context.Background(), item.ItemID)
				return
			}
			execErr := exec(runCtx, taskID, item)
			switch {
			case execErr == nil:
				if err := s.setItemState(context.Background(), item.ItemID, "completed", ""); err != nil {
					recordErr(err)
				}
			case errors.Is(execErr, modelproxy.ErrLimitReached):
				_ = s.requeueItem(context.Background(), item.ItemID)
				run.paused.Store(true)
				run.reason.Store("usage_limit_reached")
				stopAll.Store(true)
				cancel()
			case runCtx.Err() != nil || errors.Is(execErr, context.Canceled):
				_ = s.requeueItem(context.Background(), item.ItemID)
			default:
				_ = s.setItemState(context.Background(), item.ItemID, "failed", execErr.Error())
				recordErr(execErr)
			}
		})
	}
wait:
	workers.Wait()

	reason, _ := run.reason.Load().(string)
	switch {
	case run.paused.Load():
		if reason == "" {
			reason = "user_paused"
		}
		return s.finalizeTask(context.Background(), taskID, "paused", reason)
	case ctx.Err() != nil || (runCtx.Err() != nil && !stopAll.Load()):
		return s.finalizeTask(context.Background(), taskID, "cancelled", "cancelled")
	default:
		state := "completed"
		if err := s.hasIncompleteOrFailed(context.Background(), taskID); err != nil {
			state = "partial"
		}
		if finErr := s.finalizeTask(context.Background(), taskID, state, ""); finErr != nil {
			return finErr
		}
		return firstErr
	}
}

// Resume 续跑处于 paused 状态的任务：仅调度剩余 queued 工作项，绝不重跑已完成项。
func (s *Scheduler) Resume(ctx context.Context, taskID string, exec WorkItemExecutor) error {
	task, err := s.db.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task.State != "paused" && task.State != "queued" {
		return fmt.Errorf("scanflow: task %s in state %s cannot resume", taskID, task.State)
	}
	return s.RunWorkItems(ctx, taskID, exec)
}

// Pause 暂停正在运行的任务并保存已完成工作项检查点。
func (s *Scheduler) Pause(ctx context.Context, taskID, reason string) error {
	s.mu.Lock()
	run, ok := s.active[taskID]
	s.mu.Unlock()
	if ok {
		run.paused.Store(true)
		if strings.TrimSpace(reason) == "" {
			reason = "user_paused"
		}
		run.reason.Store(reason)
		run.cancel()
		return nil
	}
	return s.finalizeTask(ctx, taskID, "paused", reason)
}

// Cancel 取消任务；对已处终态的任务保持幂等且不重复写入终态事件。
func (s *Scheduler) Cancel(ctx context.Context, taskID string) error {
	s.mu.Lock()
	run, ok := s.active[taskID]
	s.mu.Unlock()
	if ok {
		run.cancel()
		return nil
	}
	return s.finalizeTask(ctx, taskID, "cancelled", "user_cancelled")
}

// Reprioritize 动态调整尚未开始的 queued 工作项档位与风险分。
func (s *Scheduler) Reprioritize(ctx context.Context, itemID, tier string, riskScore float64) error {
	if !slices.Contains([]string{"A", "B", "C"}, tier) {
		return fmt.Errorf("scanflow: invalid tier %q", tier)
	}
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE work_items SET tier = ?, risk_score = ?, updated_at = ?
			WHERE item_id = ? AND state = 'queued'`, tier, riskScore, time.Now().UTC().UnixMilli(), itemID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("scanflow: work_item %s is not queued", itemID)
		}
		return nil
	})
}

// SkipItem 将待执行工作项标为 skipped 并记录 skip_reason（计入覆盖缺项）。
func (s *Scheduler) SkipItem(ctx context.Context, itemID, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = "user_skipped"
	}
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'skipped', skip_reason = ?, updated_at = ?
			WHERE item_id = ? AND state = 'queued'`, reason, time.Now().UTC().UnixMilli(), itemID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("scanflow: work_item %s is not queued", itemID)
		}
		return nil
	})
}

// RecoverOnStartup 在应用重启时将遗留 running 任务转为 paused(app_restarted)、
// 遗留 running 工作项回滚为 queued，并联动 ModelProxy 将 sending 调用标 unknown（绝不重发）。
func (s *Scheduler) RecoverOnStartup(ctx context.Context) (*RecoveryReport, error) {
	report := &RecoveryReport{}
	if s.proxy != nil {
		n, err := s.proxy.RecoverUnknownCalls(ctx)
		if err != nil {
			return nil, fmt.Errorf("scanflow: recover unknown model calls: %w", err)
		}
		report.UnknownModelCall = n
	}
	now := time.Now().UTC().UnixMilli()
	err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		resItems, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'queued', updated_at = ?
			WHERE state = 'running'`, now)
		if err != nil {
			return err
		}
		if n, err := resItems.RowsAffected(); err == nil {
			report.RequeuedItems = int(n)
		}
		rows, err := tx.QueryContext(ctx, `SELECT task_id FROM tasks
			WHERE state = 'running' AND kind IN ('audit_change','audit_business','audit_full','audit_recheck')`)
		if err != nil {
			return err
		}
		var taskIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			taskIDs = append(taskIDs, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range taskIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state = 'paused', pause_reason = 'app_restarted', updated_at = ?
				WHERE task_id = ? AND state = 'running'`, now, id); err != nil {
				return err
			}
			if err := s.appendEventTx(ctx, tx, id, "paused", map[string]string{"reason": "app_restarted"}); err != nil {
				return err
			}
			report.PausedTasks++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}

func (s *Scheduler) markTaskRunning(ctx context.Context, taskID string) error {
	now := time.Now().UTC().UnixMilli()
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var cur string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, taskID).Scan(&cur); err != nil {
			return err
		}
		if isTerminalState(cur) {
			return fmt.Errorf("scanflow: task %s already terminal (%s)", taskID, cur)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state = 'running', pause_reason = NULL, current_stage = 'stage2', updated_at = ?
			WHERE task_id = ?`, now, taskID); err != nil {
			return err
		}
		return s.appendEventTx(ctx, tx, taskID, "stage_changed", map[string]string{"stage": "stage2", "state": "running"})
	})
}

func (s *Scheduler) claimNextQueued(ctx context.Context, taskID string) (WorkItem, bool, error) {
	var item WorkItem
	found := false
	now := time.Now().UTC().UnixMilli()
	err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT item_id, task_id, file_path, COALESCE(entry_symbol,''), tier, risk_score,
			state, COALESCE(brief_art_id,''), COALESCE(session_id,''), COALESCE(skip_reason,'')
			FROM work_items WHERE task_id = ? AND state = 'queued'
			ORDER BY CASE tier WHEN 'A' THEN 0 WHEN 'B' THEN 1 ELSE 2 END, risk_score DESC, file_path, entry_symbol
			LIMIT 1`, taskID).Scan(
			&item.ItemID, &item.TaskID, &item.FilePath, &item.EntrySymbol, &item.Tier,
			&item.RiskScore, &item.State, &item.BriefArtID, &item.SessionID, &item.SkipReason,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'running', updated_at = ? WHERE item_id = ?`, now, item.ItemID); err != nil {
			return err
		}
		item.State = "running"
		found = true
		return nil
	})
	return item, found, err
}

func (s *Scheduler) requeueItem(ctx context.Context, itemID string) error {
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'queued', updated_at = ?
			WHERE item_id = ? AND state = 'running'`, time.Now().UTC().UnixMilli(), itemID)
		return err
	})
}

func (s *Scheduler) setItemState(ctx context.Context, itemID, state, reason string) error {
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var skip any
		if reason != "" {
			skip = reason
		}
		_, err := tx.ExecContext(ctx, `UPDATE work_items SET state = ?, skip_reason = COALESCE(?, skip_reason), updated_at = ?
			WHERE item_id = ?`, state, skip, time.Now().UTC().UnixMilli(), itemID)
		return err
	})
}

func (s *Scheduler) hasIncompleteOrFailed(ctx context.Context, taskID string) error {
	var n int
	if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM work_items
		WHERE task_id = ? AND state IN ('queued','running','failed','skipped')`, taskID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d incomplete/failed/skipped items", n)
	}
	return nil
}

// finalizeTask 幂等落盘终态或暂停态：已处于终态时绝不重复写入终态事件。
func (s *Scheduler) finalizeTask(ctx context.Context, taskID, targetState, reason string) error {
	now := time.Now().UTC().UnixMilli()
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var cur string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, taskID).Scan(&cur); err != nil {
			return err
		}
		if isTerminalState(cur) {
			return nil
		}
		if cur == "paused" && targetState == "paused" {
			return nil
		}
		var pauseReason, endedAt any
		if targetState == "paused" && reason != "" {
			pauseReason = reason
		}
		if isTerminalState(targetState) {
			endedAt = now
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state = ?, pause_reason = ?, updated_at = ?, ended_at = ?
			WHERE task_id = ?`, targetState, pauseReason, now, endedAt, taskID); err != nil {
			return err
		}
		evKind := "finished"
		if targetState == "paused" {
			evKind = "paused"
		}
		return s.appendEventTx(ctx, tx, taskID, evKind, map[string]string{"state": targetState, "reason": reason})
	})
}

func (s *Scheduler) appendEventTx(ctx context.Context, tx *sql.Tx, taskID, kind string, payload any) error {
	var nextSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?`, taskID).Scan(&nextSeq); err != nil {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.db.AppendTaskEvent(ctx, tx, &store.TaskEvent{
		TaskID: taskID, Seq: nextSeq, Kind: kind, PayloadJSON: raw,
	})
}

func isTerminalState(state string) bool {
	return state == "completed" || state == "partial" || state == "failed" || state == "cancelled"
}
