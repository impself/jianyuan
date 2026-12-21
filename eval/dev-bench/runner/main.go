package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"yuanjian/internal/app"
	"yuanjian/internal/gitws"
	"yuanjian/internal/modelproxy"
	"yuanjian/internal/realmodel"
	"yuanjian/internal/sandbox"
	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

const taskWaitTimeout = 150 * time.Second

type runConfig struct {
	Manifest    *Manifest
	BaseDir     string
	Group       string
	Model       app.ModelConfig
	APIKey      string
	NodePath    string
	RunnerPath  string
	DiffDir     string
	EvidenceDir string
	TaskFilter  map[string]bool
}

func main() {
	manifestFlag := flag.String("manifest", "eval/dev-bench/manifest.json", "path to dev-bench manifest.json")
	groupFlag := flag.String("group", "G0", "experiment group (only G0 is implemented in stage 2)")
	outFlag := flag.String("out", "eval/dev-bench/baseline-g0.json", "output JSON path")
	diffDirFlag := flag.String("diff-dir", ".workbuddy/s2-07/diffs", "optional directory to save per-task diffs and test logs")
	evidenceDirFlag := flag.String("evidence-dir", "", "optional directory to archive SQLite ledger, artifacts, and call/execution JSON (never secrets)")
	tasksFlag := flag.String("tasks", "", "optional comma-separated task IDs")
	hygieneFlag := flag.String("hygiene", "", "optional JSON file mapping task_id to HygieneReview")
	flag.Parse()

	if err := ValidateIsolationPath(*outFlag); err != nil {
		fatalf("invalid --out: %v", err)
	}
	if *diffDirFlag != "" {
		if err := ValidateIsolationPath(*diffDirFlag); err != nil {
			fatalf("invalid --diff-dir: %v", err)
		}
	}
	if *evidenceDirFlag != "" {
		if err := ValidateIsolationPath(*evidenceDirFlag); err != nil {
			fatalf("invalid --evidence-dir: %v", err)
		}
	}
	if *hygieneFlag != "" {
		if err := applyHygieneFile(*outFlag, *hygieneFlag); err != nil {
			fatalf("apply hygiene: %v", err)
		}
		return
	}
	if *groupFlag != "G0" {
		fatalf("only --group G0 is supported before stage 3 feature flags (got %q)", *groupFlag)
	}

	manifest, baseDir, err := LoadManifest(*manifestFlag)
	if err != nil {
		fatalf("%v", err)
	}
	cfg, key, detail, err := realmodel.Resolve()
	if err != nil {
		fatalf("resolve real model: %v (%s)", err, detail)
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		fatalf("locate node: %v", err)
	}
	repoRoot := findRepoRoot()
	runnerPath := filepath.Join(repoRoot, "pi-runner", "dist", "index.js")
	if _, err := os.Stat(runnerPath); err != nil {
		fatalf("pi-runner bundle missing (%s): %v", runnerPath, err)
	}

	filter := parseTaskFilter(*tasksFlag)
	rc := runConfig{
		Manifest:    manifest,
		BaseDir:     baseDir,
		Group:       *groupFlag,
		Model:       app.ModelConfig{Provider: cfg.Provider, BaseURL: cfg.BaseURL, Model: cfg.Model, API: cfg.API},
		APIKey:      key,
		NodePath:    nodePath,
		RunnerPath:  runnerPath,
		DiffDir:     *diffDirFlag,
		EvidenceDir: *evidenceDirFlag,
		TaskFilter:  filter,
	}
	if rc.DiffDir != "" {
		if err := os.MkdirAll(rc.DiffDir, 0o755); err != nil {
			fatalf("create diff dir: %v", err)
		}
	}
	if rc.EvidenceDir != "" {
		if err := os.MkdirAll(rc.EvidenceDir, 0o755); err != nil {
			fatalf("create evidence dir: %v", err)
		}
		for _, task := range manifest.Tasks {
			if len(filter) > 0 && !filter[task.ID] {
				continue
			}
			if _, err := os.Lstat(filepath.Join(rc.EvidenceDir, task.ID)); !os.IsNotExist(err) {
				fatalf("evidence directory for %s is already occupied or inaccessible; choose a new --evidence-dir", task.ID)
			}
		}
	}

	ctx := context.Background()
	results := make([]TaskResult, 0, len(manifest.Tasks))
	for _, task := range manifest.Tasks {
		if len(rc.TaskFilter) > 0 && !rc.TaskFilter[task.ID] {
			continue
		}
		fmt.Printf("[devbench] running %s (%s)...\n", task.ID, task.Category)
		res := runTask(ctx, rc, task)
		fmt.Printf("[devbench] %s done: state=%s first_pass=%v exec=%s tokens=%d wall_ms=%d calls=%v err=%q\n",
			res.TaskID, res.TaskState, res.FirstPass, res.ExecutionStatus, res.TotalTokens, res.WallMs, res.ModelCallStates, res.Error)
		results = append(results, res)
	}

	out := ResultFile{
		SchemaVersion: 1,
		Dataset:       manifest.Dataset,
		IsolationNote: "Development benchmark only (eval/dev-bench/); physically isolated from eval_data/heldout/. Final P1 acceptance must rerun on heldout set in S5-04.",
		Group:         rc.Group,
		Flags:         FeatureFlags{},
		Provider:      rc.Model.Provider,
		BaseURL:       rc.Model.BaseURL,
		Model:         rc.Model.Model,
		API:           rc.Model.API,
		DockerImage:   manifest.DockerImage,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Summary:       ComputeSummary(results),
		Tasks:         results,
	}
	if err := writeJSON(*outFlag, out); err != nil {
		fatalf("write output: %v", err)
	}
	fmt.Printf("[devbench] wrote %s (first_pass=%d/%d, total_tokens=%d, avg_wall_ms=%.0f)\n",
		*outFlag, out.Summary.FirstPassCount, out.Summary.TotalTasks, out.Summary.TotalTokens, out.Summary.AvgWallMs)
}

func runTask(ctx context.Context, rc runConfig, spec TaskSpec) (res TaskResult) {
	res = TaskResult{
		TaskID:           spec.ID,
		Category:         spec.Category,
		Tags:             spec.Tags,
		ChangedFiles:     []string{},
		AutoHygieneNotes: []string{},
		ModelCallStates:  []string{},
	}
	tmpRoot, err := os.MkdirTemp("", "yuanjian-devbench-"+spec.ID+"-*")
	if err != nil {
		res.Error = fmt.Sprintf("create temp root: %v", err)
		return res
	}
	defer os.RemoveAll(tmpRoot)

	workDir := filepath.Join(tmpRoot, "workspace")
	dataDir := filepath.Join(tmpRoot, "data")
	verifyDir := filepath.Join(tmpRoot, "verify")
	fixtureAbs := filepath.Join(rc.BaseDir, filepath.FromSlash(rc.Manifest.FixtureDir))
	evalTestAbs := filepath.Join(rc.BaseDir, filepath.FromSlash(spec.EvalTest))

	if err := copyTree(fixtureAbs, workDir, true); err != nil {
		res.Error = fmt.Sprintf("copy fixture: %v", err)
		return res
	}
	if err := initGitBaseline(ctx, workDir); err != nil {
		res.Error = fmt.Sprintf("init git baseline: %v", err)
		return res
	}

	db, err := store.Open(dataDir)
	if err != nil {
		res.Error = fmt.Sprintf("open db: %v", err)
		return res
	}
	defer func() {
		var snap *evidenceSnapshot
		if res.ModelTaskID != "" {
			if err := loadModelUsage(ctx, db, res.ModelTaskID, &res); err != nil {
				res.Error = joinErr(res.Error, fmt.Sprintf("load model usage: %v", err))
			}
		}
		if rc.EvidenceDir != "" {
			var err error
			snap, err = captureEvidenceSnapshot(ctx, db, dataDir)
			if err != nil {
				res.Error = joinErr(res.Error, fmt.Sprintf("capture evidence: %v", err))
			}
		}
		if err := db.Close(); err != nil {
			res.Error = joinErr(res.Error, fmt.Sprintf("close evidence database: %v", err))
			return
		}
		if snap != nil {
			var err error
			res.EvidenceDir, res.LedgerPath, res.ArtifactsVerified, err = archiveTaskEvidence(rc.EvidenceDir, spec.ID, dataDir, snap)
			if err != nil {
				res.Error = joinErr(res.Error, fmt.Sprintf("archive evidence: %v", err))
			}
		}
	}()

	vault, err := secrets.OpenVault(dataDir)
	if err != nil {
		res.Error = fmt.Sprintf("open vault: %v", err)
		return res
	}
	if err := vault.Set(rc.Model.Provider, rc.APIKey); err != nil {
		res.Error = fmt.Sprintf("store api key: %v", err)
		return res
	}
	proxy, err := modelproxy.New(db, vault)
	if err != nil {
		res.Error = fmt.Sprintf("start model proxy: %v", err)
		return res
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := proxy.Close(closeCtx); err != nil {
			res.Error = joinErr(res.Error, fmt.Sprintf("close model proxy: %v", err))
		}
	}()

	gitMgr, err := gitws.NewManager(db, dataDir, "")
	if err != nil {
		res.Error = fmt.Sprintf("init gitws: %v", err)
		return res
	}
	runner, err := sandbox.NewRunner(db, dataDir, "")
	if err != nil {
		res.Error = fmt.Sprintf("init sandbox: %v", err)
		return res
	}
	projects := app.NewProjectService(db)
	chat := app.NewChatService(db, vault, proxy, app.ChatRuntime{
		NodePath:         rc.NodePath,
		RunnerPath:       rc.RunnerPath,
		DataDir:          dataDir,
		StaticGraphTools: false, // G0：关闭全部智能增强与额外图工具
		EditManager:      gitMgr,
	})
	defer chat.Close()

	project, err := projects.OpenProject(ctx, workDir)
	if err != nil {
		res.Error = fmt.Sprintf("open project: %v", err)
		return res
	}
	rev, err := projects.RefreshRevision(ctx, project.ProjectID)
	if err != nil {
		res.Error = fmt.Sprintf("refresh revision: %v", err)
		return res
	}
	session, err := chat.OpenModeSession(ctx, project.ProjectID, "coding")
	if err != nil {
		res.Error = fmt.Sprintf("open coding session: %v", err)
		return res
	}

	// 统一端到端墙钟计时起点：任务提交至 Go 后端。
	started := time.Now()
	taskID, err := chat.SendPrompt(ctx, session.SessionID, spec.Prompt, rc.Model)
	if err != nil {
		res.WallMs = time.Since(started).Milliseconds()
		res.Error = fmt.Sprintf("send prompt: %v", err)
		return res
	}
	res.ModelTaskID = taskID

	task, err := waitTaskTerminal(ctx, db, taskID, taskWaitTimeout)
	if err != nil {
		res.WallMs = time.Since(started).Milliseconds()
		res.Error = fmt.Sprintf("wait task: %v", err)
		return res
	}
	res.TaskState = task.State
	res.ReworkCount = task.RetryCount

	verifySrc := workDir
	var diffText string
	var wtPath string
	err = db.ReadDB().QueryRowContext(ctx, `SELECT worktree_path FROM worktree_leases WHERE project_id = ? AND task_id = ?`, project.ProjectID, taskID).Scan(&wtPath)
	if err == nil && wtPath != "" {
		res.ModifiedWorktree = true
		verifySrc = wtPath
		rawDiff, diffErr := gitMgr.WorktreeDiff(ctx, project.ProjectID, taskID)
		if diffErr != nil {
			res.Error = fmt.Sprintf("read worktree diff: %v", diffErr)
		} else {
			diffText = string(rawDiff)
			art, artErr := db.PutArtifact(ctx, project.ProjectID, "diff", rawDiff, false)
			if artErr == nil {
				res.DiffArtifactID = art.ArtifactID
			}
			res.ChangedFiles, res.DiffLinesAdded, res.DiffLinesRemoved = countDiffStats(diffText)
			res.AutoHygieneNotes = CheckDiffHygiene(spec, res.ChangedFiles, diffText)
			if rc.DiffDir != "" {
				diffFile := filepath.Join(rc.DiffDir, spec.ID+".diff")
				if os.WriteFile(diffFile, rawDiff, 0o600) == nil {
					res.DiffPath = filepath.ToSlash(diffFile)
				}
			}
		}
	}

	if err := copyTree(verifySrc, verifyDir, true); err != nil {
		res.WallMs = time.Since(started).Milliseconds()
		res.Error = joinErr(res.Error, fmt.Sprintf("copy verify tree: %v", err))
		return res
	}
	evalBytes, err := os.ReadFile(evalTestAbs)
	if err != nil {
		res.WallMs = time.Since(started).Milliseconds()
		res.Error = joinErr(res.Error, fmt.Sprintf("read eval test: %v", err))
		return res
	}
	testDst := filepath.Join(verifyDir, "tests", "test_eval_"+strings.ToLower(strings.ReplaceAll(spec.ID, "-", "_"))+".py")
	if err := os.MkdirAll(filepath.Dir(testDst), 0o755); err != nil {
		res.WallMs = time.Since(started).Milliseconds()
		res.Error = joinErr(res.Error, fmt.Sprintf("mkdir verify tests: %v", err))
		return res
	}
	if err := os.WriteFile(testDst, evalBytes, 0o600); err != nil {
		res.WallMs = time.Since(started).Milliseconds()
		res.Error = joinErr(res.Error, fmt.Sprintf("write eval test: %v", err))
		return res
	}

	execRes, execErr := runner.RunIsolated(ctx, sandbox.ExecSpec{
		ProjectID:    project.ProjectID,
		TaskID:       taskID,
		RevisionID:   rev.RevisionID,
		Kind:         "test",
		WorkDir:      verifyDir,
		ReadOnlyWork: true,
		DeniedPaths:  []string{".env"},
		AllowNetwork: false,
		Image:        rc.Manifest.DockerImage,
		Command:      rc.Manifest.TestCommand,
		Timeout:      60 * time.Second,
	})
	// 统一端到端墙钟计时终点：候选 Diff 完成隔离容器自动检查。
	res.WallMs = time.Since(started).Milliseconds()

	if execRes != nil {
		res.ExecutionID = execRes.ExecutionID
		res.ExecutionStatus = execRes.Status
		res.RuntimeBackend = execRes.Runtime
		res.TestExitCode = execRes.ExitCode
		res.TestLogArtifactID = execRes.OutputArtID
		res.FirstPass = execRes.Status == "passed" && execRes.ExitCode != nil && *execRes.ExitCode == 0
		if rc.DiffDir != "" && execRes.OutputArtID != "" {
			if logBytes, _, readErr := db.ReadArtifact(ctx, execRes.OutputArtID); readErr == nil {
				_ = os.WriteFile(filepath.Join(rc.DiffDir, spec.ID+".test.log"), logBytes, 0o600)
			}
		}
	}
	if execErr != nil && res.ExecutionStatus != "failed" {
		res.Error = joinErr(res.Error, fmt.Sprintf("sandbox exec: %v", execErr))
	}

	return res
}

func waitTaskTerminal(ctx context.Context, db *store.DB, taskID string, timeout time.Duration) (*store.Task, error) {
	deadline := time.Now().Add(timeout)
	for {
		task, err := db.GetTask(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if task.State != "running" && task.State != "queued" {
			return task, nil
		}
		if time.Now().After(deadline) {
			return task, fmt.Errorf("timed out after %s in state %s", timeout, task.State)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func loadModelUsage(ctx context.Context, db *store.DB, taskID string, dst *TaskResult) error {
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT state, input_tokens, cached_tokens, output_tokens, est_cost_usd
		FROM model_calls WHERE task_id = ? ORDER BY rowid`, taskID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var inTok, cachedTok, outTok int64
		var cost float64
		if err := rows.Scan(&state, &inTok, &cachedTok, &outTok, &cost); err != nil {
			return err
		}
		dst.ModelCallStates = append(dst.ModelCallStates, state)
		dst.InputTokens += inTok
		dst.CachedTokens += cachedTok
		dst.OutputTokens += outTok
		dst.EstCostUSD += cost
	}
	dst.TotalTokens = dst.InputTokens + dst.OutputTokens
	return rows.Err()
}

func initGitBaseline(ctx context.Context, dir string) error {
	if _, err := gitws.RunGit(ctx, "", dir, "init"); err != nil {
		return err
	}
	if _, err := gitws.RunGit(ctx, "", dir, "add", "."); err != nil {
		return err
	}
	_, err := gitws.RunGit(ctx, "", dir, "-c", "user.name=yuanjian-eval", "-c", "user.email=eval@local", "commit", "-m", "baseline")
	return err
}

func copyTree(src, dst string, skipGit bool) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		if skipGit && filepath.Base(rel) == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("devbench: symlink or reparse point rejected: %s", rel)
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}

func applyHygieneFile(resultPath, hygienePath string) error {
	if err := ValidateIsolationPath(hygienePath); err != nil {
		return err
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		return err
	}
	var rf ResultFile
	if err := json.Unmarshal(raw, &rf); err != nil {
		return err
	}
	hRaw, err := os.ReadFile(hygienePath)
	if err != nil {
		return err
	}
	var reviews map[string]HygieneReview
	if err := json.Unmarshal(hRaw, &reviews); err != nil {
		return err
	}
	for i := range rf.Tasks {
		id := rf.Tasks[i].TaskID
		if rv, ok := reviews[id]; ok {
			copyRv := rv
			rf.Tasks[i].HygieneReview = &copyRv
		}
	}
	rf.Summary = ComputeSummary(rf.Tasks)
	if err := writeJSON(resultPath, rf); err != nil {
		return err
	}
	fmt.Printf("[devbench] updated %s hygiene (reviewed=%d/%d, joint_pass=%d/%d)\n",
		resultPath, rf.Summary.HygieneReviewedCount, rf.Summary.TotalTasks, rf.Summary.JointPassCount, rf.Summary.TotalTasks)
	return nil
}

func parseTaskFilter(raw string) map[string]bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]bool{}
	for item := range strings.SplitSeq(raw, ",") {
		if id := strings.TrimSpace(item); id != "" {
			out[id] = true
		}
	}
	return out
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func findRepoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func joinErr(prev, next string) string {
	if prev == "" {
		return next
	}
	return prev + "; " + next
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[devbench] ERROR: "+format+"\n", args...)
	os.Exit(1)
}
