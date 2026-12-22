package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"yuanjian/internal/app"
	"yuanjian/internal/knowledge"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// seedFixtureKnowledge 在启用 EnableKnowledge 时，将夹具自带的 docs/architecture.md 登记为 L2 active 知识原件。
func seedFixtureKnowledge(ctx context.Context, db *store.DB, project *store.Project, rev *store.Revision, workDir, dataDir string) error {
	archPath := filepath.Join(workDir, "docs", "architecture.md")
	raw, err := os.ReadFile(archPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	manifest, err := workspace.ReadManifest(ctx, db, rev)
	if err != nil {
		return err
	}
	var fileHash string
	for _, f := range manifest {
		if f.Path == "docs/architecture.md" {
			fileHash = f.SHA256
			break
		}
	}
	var bindings []knowledge.Binding
	if fileHash != "" {
		bindings = []knowledge.Binding{{Path: "docs/architecture.md", FileHash: fileHash}}
	}
	_, err = knowledge.SaveEntry(ctx, db, filepath.Join(dataDir, "knowledge", project.ProjectID), &project.ProjectID, &knowledge.Document{
		ID:       "kn_arch_" + project.ProjectID,
		Layer:    "L2",
		Scope:    "project",
		Title:    "Architecture and reuse conventions",
		Bindings: bindings,
		Body:     string(raw),
	}, "active")
	return err
}

// loadReuseToolStats 从 task_events 汇总 find_reusable_symbols 的真实调用次数、成功次数与参数错误次数。
func loadReuseToolStats(ctx context.Context, db *store.DB, taskID string, dst *TaskResult) error {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT payload_json FROM task_events WHERE task_id = ? AND kind = 'tool_result' ORDER BY seq`, taskID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var inner string
		if err := json.Unmarshal([]byte(raw), &inner); err != nil {
			continue
		}
		var payload struct {
			Tool   string `json:"tool"`
			OK     bool   `json:"ok"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(inner), &payload); err != nil || payload.Tool != "find_reusable_symbols" {
			continue
		}
		dst.ReuseToolCalls++
		if payload.OK {
			dst.ReuseToolSuccess++
		} else if payload.Reason == "bad_arguments" {
			dst.ReuseToolBadArgs++
		}
	}
	return rows.Err()
}

// loadReviewSnapshotMeta 从 tasks.config_json.graded_review 提取桌面端评审执行状态与结论。
func loadReviewSnapshotMeta(ctx context.Context, db *store.DB, taskID string, dst *TaskResult) {
	task, err := db.GetTask(ctx, taskID)
	if err != nil {
		return
	}
	var cfg struct {
		GradedReview *app.TaskReviewSnapshot `json:"graded_review"`
	}
	if err := json.Unmarshal(task.ConfigJSON, &cfg); err != nil || cfg.GradedReview == nil {
		return
	}
	snap := cfg.GradedReview
	dst.ReworkCount = max(dst.ReworkCount, snap.ReworkCount)
	dst.ReviewError = snap.ReviewError
	if snap.Report != nil {
		dst.ReviewTier = snap.Report.Tier
		dst.ReviewVerdict = snap.Report.Verdict
		dst.ReviewExecuted = snap.Report.Tier != "none"
		dst.AutoHygieneNotes = append(dst.AutoHygieneNotes, fmt.Sprintf("review_tier:%s:%s", snap.Report.Tier, snap.Report.Verdict))
	} else if snap.ReviewError != "" {
		dst.AutoHygieneNotes = append(dst.AutoHygieneNotes, "review_error:"+snap.ReviewError)
	}
}
