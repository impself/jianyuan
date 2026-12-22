package audit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/sandbox"
	"yuanjian/internal/store"
)

// PatchProofSpec 定义四步容器补丁判据（Patch-as-Proof）的可执行参数。
type PatchProofSpec struct {
	OccurrenceID     string
	ProjectID        string
	TaskID           string
	RevisionID       string
	WorkDir          string // 隔离源码工作目录（绝不直接修改用户原目录）
	Image            string
	BuildCommand     []string // 可选：编译型项目填构建命令（如 gcc -fsanitize=address ...）
	BuildArtifactRel string   // 可选：相对 WorkDir 的编译产物路径，用于校验 build_art_hash 变化
	BaselineTestCmd  []string // 正常功能基准回归命令
	PoCFileRel       string   // 写入隔离目录的 PoC 脚本相对路径
	PoCContent       string   // 无害本地 PoC 脚本正文
	PoCCommand       []string // 执行 PoC 的命令；约定：非 0 退出码表示成功复现漏洞（崩溃/断言触发）
	PatchFiles       map[string]string
	PatchDiffText    string
	Timeout          time.Duration
}

// PatchProofStep 记录四步实证中的单步结果与日志 Artifact。
type PatchProofStep struct {
	Step         string `json:"step"`
	ExecutionID  string `json:"execution_id,omitempty"`
	Status       string `json:"status"`
	BuildArtHash string `json:"build_art_hash,omitempty"`
	OutputArtID  string `json:"output_art_id,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// PatchProofResult 返回最终证据等级、补丁是否通过及四步留痕。
type PatchProofResult struct {
	OccurrenceID  string           `json:"occurrence_id"`
	Status        string           `json:"status"` // proved | repro_only | blocked | failed | rejected
	EvidenceLevel string           `json:"evidence_level"`
	PatchArtID    string           `json:"patch_art_id,omitempty"`
	Reason        string           `json:"reason,omitempty"`
	Steps         []PatchProofStep `json:"steps"`
}

var (
	emptyExceptRE = regexp.MustCompile(`(?m)^\s*\+.*(?:except\b.*:\s*pass\b|catch\s*\([^)]*\)\s*\{\s*\})`)
	removedAssert = regexp.MustCompile(`(?m)^-\s*(?:assert\b|self\.assert|t\.(?:Fatal|Error)|EXPECT_|ASSERT_)`)
)

// CheckPatchAntiCheat 检查最小防御补丁 Diff 是否偷删测试断言、改动测试文件或加入空异常吞噬。
func CheckPatchAntiCheat(patchFiles map[string]string, diffText string) error {
	for rel := range patchFiles {
		norm := strings.ToLower(normPath(rel))
		if strings.HasPrefix(norm, "tests/") || strings.HasSuffix(norm, "_test.go") || strings.Contains(filepath.Base(norm), "test_") {
			return fmt.Errorf("audit: patch must not modify test file %s", rel)
		}
	}
	if removedAssert.MatchString(diffText) {
		return errors.New("audit: patch anti-cheat rejected removed test assertion")
	}
	if emptyExceptRE.MatchString(diffText) {
		return errors.New("audit: patch anti-cheat rejected empty catch/except pass")
	}
	return nil
}

// RunPatchProof 在断网隔离容器内依次执行：
// Step 1 基线真实构建与功能测试 -> Step 2 PoC 触发（E3） -> Step 3 写入最小防御补丁并做反作弊校验 ->
// Step 4 重编译校验 build_art_hash 变化 + 重跑 PoC 消失 + 重跑正常回归通过（E4）。
func RunPatchProof(ctx context.Context, db *store.DB, runner *sandbox.Runner, spec PatchProofSpec) (*PatchProofResult, error) {
	var curLevel string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level FROM finding_occurrences WHERE occurrence_id = ?`,
		spec.OccurrenceID).Scan(&curLevel); err != nil {
		return nil, err
	}
	result := &PatchProofResult{OccurrenceID: spec.OccurrenceID, EvidenceLevel: curLevel, Steps: []PatchProofStep{}}

	// 无容器运行时优雅降级：写 executions(kind='patch_proof', status='blocked') 并保持 E2。
	if runner == nil || !hasContainer(ctx, runner) {
		execID := recordBlockedPatchProof(ctx, db, spec)
		result.Status = "blocked"
		result.Reason = sandbox.ReasonRuntimeUnavailable
		result.Steps = append(result.Steps, PatchProofStep{
			Step: "preflight", ExecutionID: execID, Status: "blocked", Reason: sandbox.ReasonRuntimeUnavailable,
		})
		return result, nil
	}

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	workCopy, err := os.MkdirTemp("", "yuanjian-proof-*")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(workCopy)
	if err := cloneDir(spec.WorkDir, workCopy); err != nil {
		return result, err
	}

	// Step 1：基线构建 + 正常功能回归（记录基线构建产物 SHA-256）。
	baseHash := ""
	if len(spec.BuildCommand) > 0 {
		s, err := runProofStep(ctx, db, runner, spec, workCopy, "baseline_build", "build", spec.BuildCommand, false, timeout)
		if err != nil || s.Status != "passed" {
			result.Status, result.Reason = "failed", "baseline_build_failed"
			result.Steps = append(result.Steps, s)
			return result, nil
		}
		if spec.BuildArtifactRel != "" {
			h, err := hashFileSHA256(filepath.Join(workCopy, filepath.FromSlash(spec.BuildArtifactRel)))
			if err != nil {
				s.Status, s.Reason = "failed", "baseline_artifact_missing"
				result.Status, result.Reason = "failed", s.Reason
				result.Steps = append(result.Steps, s)
				return result, nil
			}
			baseHash = h
			s.BuildArtHash = h
			updateExecBuildHash(ctx, db, s.ExecutionID, h)
		}
		result.Steps = append(result.Steps, s)
	}
	if len(spec.BaselineTestCmd) > 0 {
		s, err := runProofStep(ctx, db, runner, spec, workCopy, "baseline_test", "test", spec.BaselineTestCmd, true, timeout)
		result.Steps = append(result.Steps, s)
		if err != nil || s.Status != "passed" {
			result.Status, result.Reason = "failed", "baseline_test_failed"
			return result, nil
		}
	}

	// Step 2：写入 PoC 并在断网容器中复现异常（非 0 退出视为复现成功 -> 晋升 E3）。
	if spec.PoCFileRel != "" {
		pocFull := filepath.Join(workCopy, filepath.FromSlash(spec.PoCFileRel))
		if err := os.MkdirAll(filepath.Dir(pocFull), 0o700); err != nil {
			return result, err
		}
		if err := os.WriteFile(pocFull, []byte(spec.PoCContent), 0o600); err != nil {
			return result, err
		}
	}
	pocStep, err := runProofStep(ctx, db, runner, spec, workCopy, "poc_repro", "poc_repro", spec.PoCCommand, true, timeout)
	result.Steps = append(result.Steps, pocStep)
	if err != nil || pocStep.Status == "timeout" || pocStep.Status == "unknown" || pocStep.Status == "blocked" {
		result.Status, result.Reason = "failed", "poc_execution_incomplete"
		return result, nil
	}
	if pocStep.Status == "passed" {
		// PoC 返回 0 说明漏洞未触发，不晋升 E3。
		result.Status, result.Reason = "failed", "poc_did_not_reproduce"
		return result, nil
	}
	if err := promoteOccurrenceEvidence(ctx, db, spec.OccurrenceID, "E3"); err != nil {
		return result, err
	}
	result.EvidenceLevel = "E3"

	// Step 3：反作弊检查后写入最小防御补丁到隔离副本（绝不改动原工作区）。
	if len(spec.PatchFiles) == 0 {
		result.Status, result.Reason = "repro_only", "no_patch_provided"
		return result, nil
	}
	if err := CheckPatchAntiCheat(spec.PatchFiles, spec.PatchDiffText); err != nil {
		result.Status, result.Reason = "rejected", err.Error()
		return result, nil
	}
	for rel, content := range spec.PatchFiles {
		dst := filepath.Join(workCopy, filepath.FromSlash(normPath(rel)))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return result, err
		}
		if err := os.WriteFile(dst, []byte(content), 0o600); err != nil {
			return result, err
		}
	}
	patchPayload, _ := json.Marshal(map[string]any{"files": spec.PatchFiles, "diff": spec.PatchDiffText})
	patchArt, err := db.PutArtifact(ctx, spec.ProjectID, "diff", patchPayload, true)
	if err != nil {
		return result, err
	}
	result.PatchArtID = patchArt.ArtifactID

	// Step 4：重编译并验证构建产物哈希变化 -> 重跑 PoC 消失 -> 重跑正常功能回归。
	if len(spec.BuildCommand) > 0 {
		s, err := runProofStep(ctx, db, runner, spec, workCopy, "patched_build", "build", spec.BuildCommand, false, timeout)
		if err != nil || s.Status != "passed" {
			result.Status, result.Reason = "repro_only", "patched_build_failed"
			result.Steps = append(result.Steps, s)
			return result, nil
		}
		if spec.BuildArtifactRel != "" {
			newHash, err := hashFileSHA256(filepath.Join(workCopy, filepath.FromSlash(spec.BuildArtifactRel)))
			if err != nil || newHash == "" || (baseHash != "" && newHash == baseHash) {
				s.Status, s.Reason = "failed", "patched_artifact_missing_or_unchanged"
				result.Status, result.Reason = "repro_only", s.Reason
				result.Steps = append(result.Steps, s)
				return result, nil
			}
			s.BuildArtHash = newHash
			updateExecBuildHash(ctx, db, s.ExecutionID, newHash)
		}
		result.Steps = append(result.Steps, s)
	}

	pocAfter, err := runProofStep(ctx, db, runner, spec, workCopy, "poc_after_patch", "patch_proof", spec.PoCCommand, true, timeout)
	result.Steps = append(result.Steps, pocAfter)
	if err != nil || pocAfter.Status != "passed" {
		result.Status, result.Reason = "repro_only", "poc_still_triggers_or_timeout"
		return result, nil
	}
	if len(spec.BaselineTestCmd) > 0 {
		regAfter, err := runProofStep(ctx, db, runner, spec, workCopy, "regression_after_patch", "test", spec.BaselineTestCmd, true, timeout)
		result.Steps = append(result.Steps, regAfter)
		if err != nil || regAfter.Status != "passed" {
			result.Status, result.Reason = "repro_only", "regression_failed_after_patch"
			return result, nil
		}
	}

	// 三条件全部满足，由 Go 晋升为 E4（补丁判据证实：根因已解释）。
	if err := promoteOccurrenceEvidence(ctx, db, spec.OccurrenceID, "E4"); err != nil {
		return result, err
	}
	result.EvidenceLevel = "E4"
	result.Status = "proved"
	return result, nil
}

func runProofStep(ctx context.Context, _ *store.DB, runner *sandbox.Runner, spec PatchProofSpec, workDir, stepName, kind string, cmd []string, readOnly bool, timeout time.Duration) (PatchProofStep, error) {
	res, err := runner.RunIsolated(ctx, sandbox.ExecSpec{
		ProjectID:     spec.ProjectID,
		TaskID:        spec.TaskID,
		OccurrenceID:  spec.OccurrenceID,
		RevisionID:    spec.RevisionID,
		Kind:          kind,
		WorkDir:       workDir,
		ReadOnlyWork:  readOnly,
		AllowedPaths:  []string{"."},
		DeniedPaths:   []string{".env", ".git", "secrets"},
		AllowNetwork:  false,
		Image:         spec.Image,
		Command:       cmd,
		Timeout:       timeout,
		BuildArtifact: spec.BuildArtifactRel,
	})
	if res == nil {
		return PatchProofStep{Step: stepName, Status: "failed", Reason: errStringSafe(err)}, err
	}
	return PatchProofStep{
		Step: stepName, ExecutionID: res.ExecutionID, Status: res.Status,
		BuildArtHash: res.BuildArtHash, OutputArtID: res.OutputArtID, Reason: res.Reason,
	}, err
}

func hasContainer(ctx context.Context, runner *sandbox.Runner) bool {
	if runner == nil {
		return false
	}
	return sandbox.DetectRuntime(ctx, "").Backend != sandbox.BackendNone
}

func recordBlockedPatchProof(ctx context.Context, db *store.DB, spec PatchProofSpec) string {
	execID := ulid.Make().String()
	now := time.Now().UTC().UnixMilli()
	_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO executions
			(execution_id, task_id, occurrence_id, revision_id, kind, status, runtime_backend, command_text, reason, started_at, ended_at)
			VALUES (?, ?, ?, ?, 'patch_proof', 'blocked', 'none', ?, ?, ?, ?)`,
			execID, nullableStr(spec.TaskID), spec.OccurrenceID, spec.RevisionID,
			strings.Join(spec.PoCCommand, " "), sandbox.ReasonRuntimeUnavailable, now, now)
		return err
	})
	return execID
}

func updateExecBuildHash(ctx context.Context, db *store.DB, execID, hash string) {
	if execID == "" || hash == "" {
		return
	}
	_ = db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE executions SET build_art_hash = ? WHERE execution_id = ?`, hash, execID)
		return err
	})
}

func promoteOccurrenceEvidence(ctx context.Context, db *store.DB, occurrenceID, target string) error {
	rank := func(l string) int {
		switch l {
		case "E4":
			return 4
		case "E3":
			return 3
		case "E2":
			return 2
		case "E1":
			return 1
		default:
			return 0
		}
	}
	var cur string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level FROM finding_occurrences WHERE occurrence_id = ?`, occurrenceID).Scan(&cur); err != nil {
		return err
	}
	if rank(target) <= rank(cur) {
		return nil
	}
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET evidence_level = ?, updated_at = ? WHERE occurrence_id = ?`,
			target, time.Now().UTC().UnixMilli(), occurrenceID)
		return err
	})
}

func hashFileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func cloneDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}

func nullableStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func errStringSafe(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
