package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
)

// UnknownModelCallView 展示项目下尚待人工处置的 sending/unknown 模型调用及其受阻工作项/复核键。
type UnknownModelCallView struct {
	CallID           string `json:"call_id"`
	TaskID           string `json:"task_id,omitempty"`
	SessionID        string `json:"session_id"`
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	State            string `json:"state"`
	CreatedAt        int64  `json:"created_at"`
	WorkItemID       string `json:"work_item_id,omitempty"`
	FilePath         string `json:"file_path,omitempty"`
	PendingReviewKey string `json:"pending_review_key,omitempty"`
}

// countUnresolvedUnknownCallsByTask 统计任务下尚未经人工处置（unknown_call_resolve）的 unknown 模型调用；查询出错返回 error（fail-closed）。
func countUnresolvedUnknownCallsByTask(ctx context.Context, db *store.DB, taskID string) (int, error) {
	var n int
	err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls m
		WHERE m.task_id = ? AND m.state = 'unknown'
		AND NOT EXISTS (
			SELECT 1 FROM approvals a
			WHERE a.action = 'unknown_call_resolve' AND a.target_ref = m.call_id AND a.decision IN ('approved','waived')
		)`, taskID).Scan(&n)
	return n, err
}

// countUnresolvedUnknownCallsBySession 统计会话下尚未经人工处置的 sending/unknown 模型调用；查询出错返回 error（fail-closed）。
func countUnresolvedUnknownCallsBySession(ctx context.Context, db *store.DB, sessionID string) (int, error) {
	var n int
	err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM model_calls m
		WHERE m.session_id = ? AND m.state IN ('sending','unknown')
		AND NOT EXISTS (
			SELECT 1 FROM approvals a
			WHERE a.action = 'unknown_call_resolve' AND a.target_ref = m.call_id AND a.decision IN ('approved','waived')
		)`, sessionID).Scan(&n)
	return n, err
}

// ListUnknownModelCalls 列出指定项目下所有尚未经人工核销或弃项的 sending/unknown 模型调用。
func ListUnknownModelCalls(ctx context.Context, db *store.DB, projectID string) ([]UnknownModelCallView, error) {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT m.call_id, COALESCE(m.task_id,''), m.session_id, m.provider, m.model, m.state, m.created_at,
		COALESCE(w.item_id,''), COALESCE(w.file_path,'')
		FROM model_calls m
		JOIN sessions s ON s.session_id = m.session_id
		LEFT JOIN work_items w ON w.session_id = m.session_id
		WHERE s.project_id = ? AND m.state IN ('sending','unknown')
		AND NOT EXISTS (
			SELECT 1 FROM approvals a
			WHERE a.action = 'unknown_call_resolve' AND a.target_ref = m.call_id AND a.decision IN ('approved','waived')
		)
		ORDER BY m.created_at DESC`, projectID)
	if err != nil {
		return nil, err
	}
	out := []UnknownModelCallView{}
	for rows.Next() {
		var v UnknownModelCallView
		if err := rows.Scan(&v.CallID, &v.TaskID, &v.SessionID, &v.Provider, &v.Model, &v.State, &v.CreatedAt, &v.WorkItemID, &v.FilePath); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, v)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	// 补充 pending_reviews 中登记的盲复核键，便于前端明确提示是哪一轮复核受阻。
	taskPending := map[string]map[string]string{}
	for i := range out {
		tid := out[i].TaskID
		if tid == "" {
			continue
		}
		revMap, loaded := taskPending[tid]
		if !loaded {
			revMap = map[string]string{}
			var cfgRaw string
			if db.ReadDB().QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, tid).Scan(&cfgRaw) == nil {
				var cfg struct {
					Pending map[string]string `json:"pending_reviews"`
				}
				if json.Unmarshal([]byte(cfgRaw), &cfg) == nil {
					for k, sid := range cfg.Pending {
						revMap[sid] = k
					}
				}
			}
			taskPending[tid] = revMap
		}
		out[i].PendingReviewKey = revMap[out[i].SessionID]
	}
	return out, nil
}

// ResolveUnknownCall 实施人工处置方案 A：
//   - "release_retry"：人工核实上游未计费/已作废，将 model_calls 标 released，复位关联工作项并清理 pending_reviews，落盘 approved 审批；
//   - "skip_item"：保留 model_calls='unknown' 真实账本，将关联工作项标 skipped 并清理 pending_reviews，落盘 waived 审批允许任务收尾关单。
func ResolveUnknownCall(ctx context.Context, db *store.DB, projectID, callID, decision, actor, reason string) error {
	projectID = strings.TrimSpace(projectID)
	callID = strings.TrimSpace(callID)
	actor = strings.TrimSpace(actor)
	reason = strings.TrimSpace(reason)
	if projectID == "" || callID == "" {
		return errors.New("audit: project_id and call_id are required")
	}
	if actor == "" || reason == "" {
		return errors.New("audit: actor and verification reason are required to resolve unknown model call")
	}
	if decision != "release_retry" && decision != "skip_item" {
		return fmt.Errorf("audit: invalid unknown call decision %q (want release_retry or skip_item)", decision)
	}
	now := time.Now().UTC().UnixMilli()
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		var ownerProj, taskID, sessionID, curState string
		if err := tx.QueryRowContext(ctx, `SELECT s.project_id, COALESCE(m.task_id,''), m.session_id, m.state
			FROM model_calls m JOIN sessions s ON s.session_id = m.session_id
			WHERE m.call_id = ?`, callID).Scan(&ownerProj, &taskID, &sessionID, &curState); err != nil {
			return err
		}
		if ownerProj != projectID {
			return errors.New("audit: unknown model call does not belong to selected project")
		}
		if curState != "sending" && curState != "unknown" {
			return fmt.Errorf("audit: model call %s in state %s is not unresolved", callID, curState)
		}
		var already int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals
			WHERE action = 'unknown_call_resolve' AND target_ref = ? AND decision IN ('approved','waived')`, callID).Scan(&already); err != nil {
			return err
		}
		if already > 0 {
			return fmt.Errorf("audit: model call %s was already resolved", callID)
		}

		approvalDecision := "waived"
		if decision == "release_retry" {
			approvalDecision = "approved"
			res, err := tx.ExecContext(ctx, `UPDATE model_calls SET state = 'released', settled_at = ?
				WHERE call_id = ? AND state IN ('sending','unknown')`, now, callID)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("audit: model call %s state changed concurrently", callID)
			}
		}

		// 处理关联工作项（普通阶段 2 与阶段 5 variant:* 分开复位，严禁把 variant:* 误放入阶段 2 队列）。
		if decision == "release_retry" {
			if _, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'queued', skip_reason = NULL, session_id = NULL, updated_at = ?
				WHERE session_id = ? AND item_id NOT LIKE 'variant:%' AND state IN ('failed','running')`, now, sessionID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'failed', skip_reason = 'interrupted_stage5_variant', session_id = NULL, updated_at = ?
				WHERE session_id = ? AND item_id LIKE 'variant:%' AND state IN ('failed','running')`, now, sessionID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE work_items SET state = 'skipped', skip_reason = 'unknown_call_discarded_by_human', updated_at = ?
				WHERE session_id = ? AND state IN ('failed','running','queued')`, now, sessionID); err != nil {
				return err
			}
		}

		// 清理 tasks.config_json.pending_reviews 中指向该会话的待落盘占位。
		if taskID != "" {
			if err := clearPendingReviewBySessionTx(ctx, tx, taskID, sessionID); err != nil {
				return err
			}
		}

		basisRaw, err := json.Marshal(map[string]string{
			"decision":   decision,
			"prev_state": curState,
			"session_id": sessionID,
		})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, task_id, action, target_ref, decision, actor, reason, basis_json, created_at)
			VALUES (?, ?, ?, 'unknown_call_resolve', ?, ?, ?, ?, ?, ?)`,
			ulid.Make().String(), projectID, nullableStr(taskID), callID, approvalDecision, actor, reason, string(basisRaw), now)
		return err
	})
}

func clearPendingReviewBySessionTx(ctx context.Context, tx *sql.Tx, taskID, sessionID string) error {
	var cfgRaw string
	if err := tx.QueryRowContext(ctx, `SELECT config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err != nil {
		return err
	}
	if strings.TrimSpace(cfgRaw) == "" {
		return nil
	}
	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		return fmt.Errorf("audit: corrupt task config_json for %s: %w", taskID, err)
	}
	pending, ok := cfg["pending_reviews"].(map[string]any)
	if !ok || len(pending) == 0 {
		return nil
	}
	changed := false
	for k, v := range pending {
		if sid, ok := v.(string); ok && sid == sessionID {
			delete(pending, k)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if len(pending) == 0 {
		delete(cfg, "pending_reviews")
	} else {
		cfg["pending_reviews"] = pending
	}
	nextRaw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET config_json = ?, updated_at = ? WHERE task_id = ?`, string(nextRaw), time.Now().UTC().UnixMilli(), taskID)
	return err
}
