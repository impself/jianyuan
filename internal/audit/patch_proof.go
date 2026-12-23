package audit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/sandbox"
	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

// PatchProofSpec 定义四步容器补丁判据（Patch-as-Proof）参数；
// 归属信息（ProjectID/TaskID/RevisionID/Evidence）以数据库核验为准，不信任外部覆盖。
type PatchProofSpec struct {
	OccurrenceID      string
	ProjectID         string // 可选校验值：若非空必须与数据库一致
	TaskID            string // 可选校验值
	RevisionID        string // 可选校验值
	Image             string
	BuildCommand      []string // 可选：编译型项目填构建命令（此时 BuildArtifactRel 必填）
	BuildArtifactRel  string   // 编译型项目必填：相对隔离副本的编译产物路径
	BaselineTestCmd   []string // E4 必填：修复前与修复后均强制执行的正常功能回归命令
	PoCFileRel        string   // 写入隔离副本的 PoC 脚本相对路径
	PoCContent        string   // 无害本地 PoC 脚本正文
	PoCCommand        []string // 执行 PoC 的命令
	ExpectedPoCMarker string   // E3 必填：预期漏洞复现日志标记（防止普通报错/缺依赖误升 E3）
	PatchFiles        map[string]string
	Timeout           time.Duration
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
	OccurrenceID  string            `json:"occurrence_id"`
	Status        string            `json:"status"` // proved | repro_only | blocked | failed | rejected
	EvidenceLevel string            `json:"evidence_level"`
	PatchArtID    string            `json:"patch_art_id,omitempty"`
	PatchedHashes map[string]string `json:"patched_hashes,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	Steps         []PatchProofStep  `json:"steps"`
}

var (
	emptyExceptRE = regexp.MustCompile(`(?m)^\+.*(?:except\b.*:\s*pass\b|catch\s*\([^)]*\)\s*\{\s*\})`)
	removedAssert = regexp.MustCompile(`(?m)^-\s*(?:assert\b|self\.assert|t\.(?:Fatal|Error)|EXPECT_|ASSERT_)`)
	envErrorRE    = regexp.MustCompile(`(?i)(?:ModuleNotFoundError|ImportError|SyntaxError|command not found|No such file or directory|cannot open shared object)`)
)

// CheckPatchAntiCheat 对 Go 实际计算出的补丁差异执行反作弊检查（不误伤 latest_x.py/contest.py）。
func CheckPatchAntiCheat(patchFiles map[string]string, actualDiff string) error {
	for rel := range patchFiles {
		norm := strings.ToLower(normPath(rel))
		base := filepath.Base(norm)
		if strings.HasPrefix(norm, "tests/") || strings.Contains(norm, "/tests/") ||
			strings.HasPrefix(norm, "test/") || strings.Contains(norm, "/test/") ||
			strings.HasSuffix(norm, "_test.go") || strings.HasSuffix(base, "_test.py") ||
			strings.HasPrefix(base, "test_") || base == "conftest.py" {
			return fmt.Errorf("audit: patch must not modify test file %s", rel)
		}
	}
	if removedAssert.MatchString(actualDiff) {
		return errors.New("audit: patch anti-cheat rejected removed test assertion")
	}
	if emptyExceptRE.MatchString(actualDiff) {
		return errors.New("audit: patch anti-cheat rejected empty catch/except pass")
	}
	return nil
}

// RunPatchProof 从数据库核验项目/任务/版本归属并按授权清单构建隔离副本（os.OpenRoot 约束宿主机操作），
// 在断网容器内依次执行四步补丁判据；严禁将普通失败误升 E3，缺必要回归或产物哈希严禁升 E4。
func RunPatchProof(ctx context.Context, db *store.DB, runner *sandbox.Runner, spec PatchProofSpec) (*PatchProofResult, error) {
	var (
		dbProjID, dbTaskID, dbRevID, curLevel, curValidity string
	)
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT f.project_id, o.task_id, o.revision_id, o.evidence_level, o.validity
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE o.occurrence_id = ?`, spec.OccurrenceID).Scan(&dbProjID, &dbTaskID, &dbRevID, &curLevel, &curValidity); err != nil {
		return nil, err
	}
	if spec.ProjectID != "" && spec.ProjectID != dbProjID {
		return nil, errors.New("audit: patch proof project_id mismatch")
	}
	if spec.TaskID != "" && spec.TaskID != dbTaskID {
		return nil, errors.New("audit: patch proof task_id mismatch")
	}
	if spec.RevisionID != "" && spec.RevisionID != dbRevID {
		return nil, errors.New("audit: patch proof revision_id mismatch")
	}
	spec.ProjectID, spec.TaskID, spec.RevisionID = dbProjID, dbTaskID, dbRevID

	result := &PatchProofResult{OccurrenceID: spec.OccurrenceID, EvidenceLevel: curLevel, Steps: []PatchProofStep{}}
	if !isEvidenceAtLeast(curLevel, "E2") || curValidity != "valid" {
		result.Status = "rejected"
		result.Reason = fmt.Sprintf("patch proof requires valid E2+ occurrence (got level=%s validity=%s)", curLevel, curValidity)
		return result, nil
	}

	project, err := db.GetProject(ctx, dbProjID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	rev, err := db.GetRevision(ctx, dbRevID)
	if err != nil {
		return nil, err
	}
	manifest, err := workspace.ReadManifest(ctx, db, rev)
	if err != nil {
		return nil, err
	}

	// 无容器运行时优雅降级：写 executions(kind='patch_proof', status='blocked') 并保持 E2。
	if runner == nil || sandbox.DetectRuntime(ctx, "").Backend == sandbox.BackendNone {
		execID := recordBlockedPatchProof(ctx, db, spec)
		result.Status = "blocked"
		result.Reason = sandbox.ReasonRuntimeUnavailable
		result.Steps = append(result.Steps, PatchProofStep{
			Step: "preflight", ExecutionID: execID, Status: "blocked", Reason: sandbox.ReasonRuntimeUnavailable,
		})
		return result, nil
	}

	// E4 强制契约校验：缺少预期漏洞标记、正常回归命令或编译产物路径均拒绝伪造验证。
	if strings.TrimSpace(spec.ExpectedPoCMarker) == "" {
		result.Status, result.Reason = "rejected", "expected_poc_marker_required"
		return result, nil
	}
	if len(spec.BuildCommand) > 0 && strings.TrimSpace(spec.BuildArtifactRel) == "" {
		result.Status, result.Reason = "rejected", "build_artifact_rel_required"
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
	root, err := os.OpenRoot(workCopy)
	if err != nil {
		return result, err
	}
	defer root.Close()

	// 严格按项目授权版本清单复制源码至隔离副本，绝不夹带未授权/禁读文件，且对跳过项显式留痕不静默吞错。
	manifestMap := map[string]string{}
	for _, f := range manifest {
		manifestMap[f.Path] = f.SHA256
	}
	lockedScope := scope.WithRevisionFiles(manifestMap)
	var copySkips []string
	for _, f := range manifest {
		if scope.Allows(f.Path, false) != nil {
			continue
		}
		data, rErr := workspace.ReadAllowedFile(lockedScope, f.Path, 2<<20)
		if rErr != nil {
			msg := fmt.Sprintf("%s(%v)", f.Path, rErr)
			copySkips = append(copySkips, msg)
			log.Printf("audit: patch proof copy skipped %s", msg)
			continue
		}
		if err := writeRootFile(root, f.Path, data); err != nil {
			return result, err
		}
	}
	if len(copySkips) > 0 {
		result.Steps = append(result.Steps, PatchProofStep{
			Step: "copy_warning", Status: "skipped", Reason: "skipped_files:" + strings.Join(copySkips, ", "),
		})
	}

	// Step 1：基线构建 + 正常功能回归（记录基线构建产物 SHA-256）。
	baseHash := ""
	if len(spec.BuildCommand) > 0 {
		s, err := runProofStep(ctx, runner, project, spec, workCopy, "baseline_build", "build", spec.BuildCommand, false, timeout)
		if err != nil || s.Status != "passed" {
			result.Status, result.Reason = "failed", "baseline_build_failed"
			result.Steps = append(result.Steps, s)
			return result, nil
		}
		h, err := hashRootFileSHA256(root, spec.BuildArtifactRel)
		if err != nil {
			s.Status, s.Reason = "failed", "baseline_artifact_missing"
			result.Status, result.Reason = "failed", s.Reason
			result.Steps = append(result.Steps, s)
			return result, nil
		}
		baseHash = h
		s.BuildArtHash = h
		updateExecBuildHash(ctx, db, s.ExecutionID, h)
		result.Steps = append(result.Steps, s)
	}
	if len(spec.BaselineTestCmd) > 0 {
		s, err := runProofStep(ctx, runner, project, spec, workCopy, "baseline_test", "test", spec.BaselineTestCmd, true, timeout)
		result.Steps = append(result.Steps, s)
		if err != nil || s.Status != "passed" {
			result.Status, result.Reason = "failed", "baseline_test_failed"
			return result, nil
		}
	}

	// Step 2：在隔离副本写入 PoC 并核实非 0 退出且日志匹配预期漏洞现象（排除环境报错误升 E3）。
	pocNorm := ""
	pocHash := ""
	if spec.PoCFileRel != "" {
		pocNorm = normPath(spec.PoCFileRel)
		pocBytes := []byte(spec.PoCContent)
		if err := writeRootFile(root, spec.PoCFileRel, pocBytes); err != nil {
			return result, err
		}
		pocSum := sha256.Sum256(pocBytes)
		pocHash = "sha256:" + hex.EncodeToString(pocSum[:])
	}
	pocStep, err := runProofStep(ctx, runner, project, spec, workCopy, "poc_repro", "poc_repro", spec.PoCCommand, true, timeout)
	result.Steps = append(result.Steps, pocStep)
	if err != nil || pocStep.Status != "failed" {
		result.Status, result.Reason = "failed", "poc_did_not_reproduce"
		return result, nil
	}
	pocLog := readArtifactText(ctx, db, pocStep.OutputArtID)
	if envErrorRE.MatchString(pocLog) || !strings.Contains(pocLog, spec.ExpectedPoCMarker) {
		result.Status, result.Reason = "failed", "poc_failure_not_expected_symptom"
		return result, nil
	}
	if err := promoteOccurrenceEvidence(ctx, db, spec.OccurrenceID, "E3"); err != nil {
		return result, err
	}
	result.EvidenceLevel = "E3"

	// Step 3：校验必要条件 + 由 Go 自行对实际前后文件计算差异并做反作弊检查。
	if len(spec.PatchFiles) == 0 {
		result.Status, result.Reason = "repro_only", "no_patch_provided"
		return result, nil
	}
	if len(spec.BaselineTestCmd) == 0 {
		result.Status, result.Reason = "repro_only", "baseline_test_cmd_required_for_e4"
		return result, nil
	}
	beforeMap := map[string]string{}
	afterMap := map[string]string{}
	for rel, content := range spec.PatchFiles {
		norm := normPath(rel)
		// P0 防作弊：严禁补丁覆盖 PoC 脚本伪造 E4（大小写与斜杠归一化比较）。
		if pocNorm != "" && strings.EqualFold(norm, pocNorm) {
			result.Status, result.Reason = "rejected", "patch_must_not_overwrite_poc:"+norm
			return result, nil
		}
		if scope.Allows(norm, false) != nil {
			result.Status, result.Reason = "rejected", "patch_path_denied:"+norm
			return result, nil
		}
		if prev, rErr := root.ReadFile(filepath.FromSlash(norm)); rErr == nil {
			beforeMap[norm] = string(prev)
		} else {
			beforeMap[norm] = ""
		}
		afterMap[norm] = content
	}
	actualDiff := buildSimpleUnifiedDiff(beforeMap, afterMap)
	if err := CheckPatchAntiCheat(afterMap, actualDiff); err != nil {
		result.Status, result.Reason = "rejected", err.Error()
		return result, nil
	}
	patchedHashes := map[string]string{}
	for norm, content := range afterMap {
		if err := writeRootFile(root, norm, []byte(content)); err != nil {
			return result, err
		}
		sum := sha256.Sum256([]byte(content))
		patchedHashes[norm] = "sha256:" + hex.EncodeToString(sum[:])
	}

	// Step 4：重编译校验产物哈希变化 -> 重跑 PoC 消失 -> 重跑正常功能回归。
	if len(spec.BuildCommand) > 0 {
		s, err := runProofStep(ctx, runner, project, spec, workCopy, "patched_build", "build", spec.BuildCommand, false, timeout)
		if err != nil || s.Status != "passed" {
			result.Status, result.Reason = "repro_only", "patched_build_failed"
			result.Steps = append(result.Steps, s)
			return result, nil
		}
		newHash, err := hashRootFileSHA256(root, spec.BuildArtifactRel)
		if err != nil || newHash == "" || (baseHash != "" && newHash == baseHash) {
			s.Status, s.Reason = "failed", "patched_artifact_missing_or_unchanged"
			result.Status, result.Reason = "repro_only", s.Reason
			result.Steps = append(result.Steps, s)
			return result, nil
		}
		s.BuildArtHash = newHash
		updateExecBuildHash(ctx, db, s.ExecutionID, newHash)
		result.Steps = append(result.Steps, s)
	}

	// 重跑 PoC 前二次核验隔离副本中的 PoC 文件未被任何间接路径篡改。
	if pocNorm != "" && pocHash != "" {
		gotHash, hErr := hashRootFileSHA256(root, pocNorm)
		if hErr != nil || gotHash != pocHash {
			result.Status, result.Reason = "rejected", "poc_file_tampered:"+pocNorm
			return result, nil
		}
	}
	pocAfter, err := runProofStep(ctx, runner, project, spec, workCopy, "poc_after_patch", "patch_proof", spec.PoCCommand, true, timeout)
	result.Steps = append(result.Steps, pocAfter)
	if err != nil || pocAfter.Status != "passed" {
		result.Status, result.Reason = "repro_only", "poc_still_triggers_or_timeout"
		return result, nil
	}
	regAfter, err := runProofStep(ctx, runner, project, spec, workCopy, "regression_after_patch", "test", spec.BaselineTestCmd, true, timeout)
	result.Steps = append(result.Steps, regAfter)
	if err != nil || regAfter.Status != "passed" {
		result.Status, result.Reason = "repro_only", "regression_failed_after_patch"
		return result, nil
	}

	patchPayload, _ := json.Marshal(map[string]any{
		"project_id":       dbProjID,
		"task_id":          dbTaskID,
		"revision_id":      dbRevID,
		"occurrence_id":    spec.OccurrenceID,
		"verified_exec_id": regAfter.ExecutionID,
		"files":            afterMap,
		"diff":             actualDiff,
		"patched_hashes":   patchedHashes,
	})
	patchArt, err := db.PutArtifact(ctx, dbProjID, "diff", patchPayload, true)
	if err != nil {
		return result, err
	}
	result.PatchArtID = patchArt.ArtifactID
	result.PatchedHashes = patchedHashes

	if err := promoteOccurrenceEvidence(ctx, db, spec.OccurrenceID, "E4"); err != nil {
		return result, err
	}
	result.EvidenceLevel = "E4"
	result.Status = "proved"
	return result, nil
}

func runProofStep(ctx context.Context, runner *sandbox.Runner, project *store.Project, spec PatchProofSpec, workDir, stepName, kind string, cmd []string, readOnly bool, timeout time.Duration) (PatchProofStep, error) {
	res, err := runner.RunIsolated(ctx, sandbox.ExecSpec{
		ProjectID:     spec.ProjectID,
		TaskID:        spec.TaskID,
		OccurrenceID:  spec.OccurrenceID,
		RevisionID:    spec.RevisionID,
		Kind:          kind,
		WorkDir:       workDir,
		ReadOnlyWork:  readOnly,
		AllowedPaths:  slices.Clone(project.AllowedPaths),
		DeniedPaths:   slices.Clone(project.DeniedPaths),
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

func writeRootFile(root *os.Root, rel string, data []byte) error {
	clean := filepath.FromSlash(normPath(rel))
	if dir := filepath.Dir(clean); dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return root.WriteFile(clean, data, 0o600)
}

func hashRootFileSHA256(root *os.Root, rel string) (string, error) {
	data, err := root.ReadFile(filepath.FromSlash(normPath(rel)))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func readArtifactText(ctx context.Context, db *store.DB, artID string) string {
	if artID == "" {
		return ""
	}
	raw, _, err := db.ReadArtifact(ctx, artID)
	if err != nil {
		return ""
	}
	return string(raw)
}

func buildSimpleUnifiedDiff(before, after map[string]string) string {
	var paths []string
	for p := range after {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	var b strings.Builder
	for _, p := range paths {
		oldLines := strings.Split(before[p], "\n")
		newLines := strings.Split(after[p], "\n")
		if before[p] == after[p] {
			continue
		}
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", p, p)
		oldSet := map[string]int{}
		for _, l := range oldLines {
			oldSet[l]++
		}
		newSet := map[string]int{}
		for _, l := range newLines {
			newSet[l]++
		}
		for _, l := range oldLines {
			if newSet[l] > 0 {
				newSet[l]--
				continue
			}
			b.WriteByte('-')
			b.WriteString(l)
			b.WriteByte('\n')
		}
		for _, l := range newLines {
			if oldSet[l] > 0 {
				oldSet[l]--
				continue
			}
			b.WriteByte('+')
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// RecordSkippedPatchProof 在容器可用但缺少 PoC/回归验证材料时明确落盘 blocked，禁止将未验证问题冒充完成。
func RecordSkippedPatchProof(ctx context.Context, db *store.DB, taskID, revisionID, occurrenceID, reason string) string {
	execID := ulid.Make().String()
	now := time.Now().UTC().UnixMilli()
	if strings.TrimSpace(reason) == "" {
		reason = "missing_patch_proof_spec"
	}
	backend := string(sandbox.DetectRuntime(ctx, "").Backend)
	if backend == "" {
		backend = string(sandbox.BackendNone)
	}
	if err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO executions
			(execution_id, task_id, occurrence_id, revision_id, kind, status, runtime_backend, command_text, reason, started_at, ended_at)
			VALUES (?, ?, ?, ?, 'patch_proof', 'blocked', ?, '', ?, ?, ?)`,
			execID, nullableStr(taskID), occurrenceID, revisionID, backend, reason, now, now)
		return err
	}); err != nil {
		log.Printf("audit: record skipped patch proof %s failed: %v", occurrenceID, err)
		return ""
	}
	return execID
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
	var cur string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT evidence_level FROM finding_occurrences WHERE occurrence_id = ?`, occurrenceID).Scan(&cur); err != nil {
		return err
	}
	if evidenceRank(target) <= evidenceRank(cur) {
		return nil
	}
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE finding_occurrences SET evidence_level = ?, updated_at = ? WHERE occurrence_id = ?`,
			target, time.Now().UTC().UnixMilli(), occurrenceID)
		return err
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
