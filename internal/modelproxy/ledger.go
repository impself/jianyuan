package modelproxy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/oklog/ulid/v2"
)

const (
	callStateSending  = "sending"
	callStateSettled  = "settled"
	callStateReleased = "released"
	callStateUnknown  = "unknown"
)

var (
	ErrLimitReached = errors.New("modelproxy: usage limit reached")
	ErrRunNotActive = errors.New("modelproxy: task is not running")
	ErrCallState    = errors.New("modelproxy: model call state transition rejected")
)

type tokenUsage struct {
	InputTokens  int64
	CachedTokens int64
	OutputTokens int64
}

// reserveCall 在单写事务中原子完成“校验任务状态 + 检查轻量上限 + 写入 sending 记录”。
// 网络 I/O 必须在事务外执行。
func (p *Proxy) reserveCall(ctx context.Context, run runState, model string) (string, error) {
	g := run.guard
	callID := ulid.Make().String()
	err := p.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if g.TaskID != "" {
			var state string
			err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, g.TaskID).Scan(&state)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s not found", ErrRunNotActive, g.TaskID)
			}
			if err != nil {
				return fmt.Errorf("modelproxy: query task state: %w", err)
			}
			if state != "running" {
				return fmt.Errorf("%w: task %s is %s", ErrRunNotActive, g.TaskID, state)
			}
		}

		var (
			costUSD float64
			steps   int64
			err     error
		)
		if g.TaskID != "" {
			err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(est_cost_usd), 0), COUNT(*)
				FROM model_calls WHERE task_id = ? AND state <> ?`, g.TaskID, callStateReleased).Scan(&costUSD, &steps)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(est_cost_usd), 0), COUNT(*)
				FROM model_calls WHERE session_id = ? AND state <> ?`, g.SessionID, callStateReleased).Scan(&costUSD, &steps)
		}
		if err != nil {
			return fmt.Errorf("modelproxy: query usage: %w", err)
		}

		if g.MaxSteps > 0 && steps >= int64(g.MaxSteps) {
			return fmt.Errorf("%w: steps %d >= %d", ErrLimitReached, steps, g.MaxSteps)
		}
		if g.MaxCostUSD > 0 && costUSD >= g.MaxCostUSD {
			return fmt.Errorf("%w: cost %.6f >= %.6f", ErrLimitReached, costUSD, g.MaxCostUSD)
		}
		if g.MaxDuration > 0 && time.Since(run.startedAt) >= g.MaxDuration {
			return fmt.Errorf("%w: duration >= %s", ErrLimitReached, g.MaxDuration)
		}

		var taskID any
		if g.TaskID != "" {
			taskID = g.TaskID
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO model_calls
			(call_id, task_id, session_id, provider, model, state, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			callID, taskID, g.SessionID, g.Provider, model, callStateSending, time.Now().UTC().UnixMilli())
		return err
	})
	if err != nil {
		return "", err
	}
	return callID, nil
}

// settleCall 将调用从 sending 置为 settled 并记录用量；客户端已断开时仍用独立短超时落账。
func (p *Proxy) settleCall(callID, model string, usage tokenUsage) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := p.execTransition(ctx, callID, `UPDATE model_calls
		SET state = ?, input_tokens = ?, cached_tokens = ?, output_tokens = ?, est_cost_usd = ?, settled_at = ?
		WHERE call_id = ? AND state = ?`,
		callStateSettled, usage.InputTokens, usage.CachedTokens, usage.OutputTokens,
		estimateCost(model, usage), time.Now().UTC().UnixMilli(), callID, callStateSending)
	if err != nil {
		log.Printf("modelproxy: settle call %s: %v", callID, err)
	}
}

// markCallState 将 sending 记录转为 released（发前失败）或 unknown（发后中断，禁止重发）。
func (p *Proxy) markCallState(callID, newState string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := p.execTransition(ctx, callID, `UPDATE model_calls SET state = ?, settled_at = ? WHERE call_id = ? AND state = ?`,
		newState, time.Now().UTC().UnixMilli(), callID, callStateSending)
	if err != nil {
		log.Printf("modelproxy: mark call %s %s: %v", callID, newState, err)
	}
}

func (p *Proxy) execTransition(ctx context.Context, callID, query string, args ...any) error {
	return p.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: %s", ErrCallState, callID)
		}
		return nil
	})
}

// RecoverUnknownCalls 启动自检：把重启前遗留的 sending 记录置为 unknown（严禁自动重发）。
func (p *Proxy) RecoverUnknownCalls(ctx context.Context) (int64, error) {
	var affected int64
	err := p.db.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE model_calls SET state = ?, settled_at = ? WHERE state = ?`,
			callStateUnknown, time.Now().UTC().UnixMilli(), callStateSending)
		if err != nil {
			return fmt.Errorf("modelproxy: recover unknown calls: %w", err)
		}
		affected, err = res.RowsAffected()
		return err
	})
	return affected, err
}
