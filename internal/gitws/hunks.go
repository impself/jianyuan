package gitws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

const (
	GroupFeature = "feature"
	GroupCleanup = "cleanup"

	devNullPath = "/dev/null"
)

var (
	ErrSelectionHashMismatch = errors.New("gitws: selection hash mismatch")
	ErrBaseFileModified      = errors.New("gitws: base file modified since revision")
	ErrHunkNotFound          = errors.New("gitws: selected hunk not found")
	ErrEmptySelection        = errors.New("gitws: no hunks selected")
	ErrHunkOverlap           = errors.New("gitws: selected hunks overlap on the same lines")
	ErrBinaryDiffUnsupported = errors.New("gitws: binary diff cannot be applied by hunk")
)

// Hunk 表示 Unified Diff 中可独立勾选的一个修改块。
type Hunk struct {
	ID       string `json:"id"`
	Path     string `json:"path"`
	OldPath  string `json:"old_path"`
	NewPath  string `json:"new_path"`
	Index    int    `json:"index"`
	Group    string `json:"group"`
	Header   string `json:"header"`
	OldStart int    `json:"old_start"`
	OldCount int    `json:"old_count"`
	NewStart int    `json:"new_start"`
	NewCount int    `json:"new_count"`
	Body     string `json:"body"`
	Adds     int    `json:"adds"`
	Deletes  int    `json:"deletes"`
	NewFile  bool   `json:"new_file"`
	Deleted  bool   `json:"deleted"`
}

// FileDiff 聚合单个文件在 Unified Diff 中的元数据与 Hunk 列表。
type FileDiff struct {
	Path       string `json:"path"`
	OldPath    string `json:"old_path"`
	NewPath    string `json:"new_path"`
	NewFile    bool   `json:"new_file"`
	Deleted    bool   `json:"deleted"`
	Binary     bool   `json:"binary"`
	FileHeader string `json:"file_header"`
	Hunks      []Hunk `json:"hunks"`
}

// ApplyRequest 是人工确认逐 Hunk 落盘的请求参数。
type ApplyRequest struct {
	ProjectID             string
	TaskID                string
	Actor                 string
	Files                 []FileDiff
	SelectedIDs           []string
	ExpectedSelectionHash string
	ReleaseLease          bool
}

// ApplyResult 记录已落盘文件、选区摘要及写入的审批审计 ID。
type ApplyResult struct {
	SelectionHash string   `json:"selection_hash"`
	AppliedFiles  []string `json:"applied_files"`
	DeletedFiles  []string `json:"deleted_files"`
	ApprovalID    string   `json:"approval_id"`
}

type filePlan struct {
	path        string
	newFile     bool
	deleteFile  bool
	hadOriginal bool
	original    []byte
	origMode    os.FileMode
	updated     []byte
}

// WorktreeDiff 生成任务 Worktree 相对游离基线 HEAD 的完整 Unified Diff，
// 并为允许范围内的未跟踪新文件补上 standard new-file diff 区块（不修改暂存区）。
func (m *Manager) WorktreeDiff(ctx context.Context, projectID, taskID string) ([]byte, error) {
	if err := validateIDs(projectID, taskID); err != nil {
		return nil, err
	}
	wtPath, err := m.lookupLeasePath(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	project, err := m.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	diffOut, err := RunGit(ctx, m.gitBin, wtPath, "diff", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "-U3", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("gitws: diff worktree: %w", err)
	}
	untrackedOut, err := RunGit(ctx, m.gitBin, wtPath, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("gitws: list untracked in worktree: %w", err)
	}
	var buf bytes.Buffer
	buf.Write(diffOut)
	if len(untrackedOut) > 0 {
		wtRoot, err := os.OpenRoot(wtPath)
		if err != nil {
			return nil, fmt.Errorf("gitws: open worktree for diff: %w", err)
		}
		defer wtRoot.Close()
		for _, rel := range splitNul(untrackedOut) {
			rel = filepath.ToSlash(rel)
			if rel == "" || scope.Allows(rel, false) != nil {
				continue
			}
			chunk, err := buildNewFileDiff(wtRoot, rel)
			if err != nil {
				return nil, err
			}
			if len(chunk) == 0 {
				continue
			}
			if buf.Len() > 0 && !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
				buf.WriteByte('\n')
			}
			buf.Write(chunk)
		}
	}
	return buf.Bytes(), nil
}

// ParseGroupedDiff 解析 Unified Diff 并为每个 Hunk 打上分组标记（feature 或 cleanup）。
// 逐行保留原始 \r 与 \n 字节，确保 CRLF 与无末尾换行符文件可无损还原。
func ParseGroupedDiff(raw []byte, group string) ([]FileDiff, error) {
	if group != GroupFeature && group != GroupCleanup {
		return nil, fmt.Errorf("gitws: invalid diff group %q", group)
	}
	lines := splitKeepEOL(string(raw))
	if len(lines) == 0 {
		return []FileDiff{}, nil
	}
	var files []FileDiff
	var cur *FileDiff
	var headerBuf strings.Builder
	inHunk := false

	flushFile := func() {
		if cur == nil {
			return
		}
		if cur.Path == "" {
			if cur.NewPath != "" && cur.NewPath != devNullPath {
				cur.Path = cur.NewPath
			} else if cur.OldPath != "" && cur.OldPath != devNullPath {
				cur.Path = cur.OldPath
			}
		}
		if cur.FileHeader == "" {
			cur.FileHeader = headerBuf.String()
		}
		files = append(files, *cur)
		cur = nil
		headerBuf.Reset()
		inHunk = false
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		bare := trimEOL(line)

		switch {
		case strings.HasPrefix(bare, "diff --git "):
			flushFile()
			cur = &FileDiff{}
			headerBuf.WriteString(line)
			if oldP, newP, ok := parseDiffGitPaths(bare); ok {
				cur.OldPath, cur.NewPath = oldP, newP
			}
		case strings.HasPrefix(bare, "--- "):
			if inHunk {
				flushFile()
			}
			if cur == nil {
				cur = &FileDiff{}
			}
			headerBuf.WriteString(line)
			p := parseUnifiedPath(strings.TrimPrefix(bare, "--- "), "a/")
			cur.OldPath = p
			if p == devNullPath {
				cur.NewFile = true
			}
		case cur == nil:
			if strings.TrimSpace(bare) == "" {
				continue
			}
			return nil, fmt.Errorf("gitws: unexpected diff line %q", bare)
		case !inHunk && strings.HasPrefix(bare, "new file mode"):
			cur.NewFile = true
			headerBuf.WriteString(line)
		case !inHunk && strings.HasPrefix(bare, "deleted file mode"):
			cur.Deleted = true
			headerBuf.WriteString(line)
		case !inHunk && (strings.HasPrefix(bare, "GIT binary patch") || strings.HasPrefix(bare, "Binary files ")):
			cur.Binary = true
			headerBuf.WriteString(line)
		case !inHunk && strings.HasPrefix(bare, "+++ "):
			headerBuf.WriteString(line)
			p := parseUnifiedPath(strings.TrimPrefix(bare, "+++ "), "b/")
			cur.NewPath = p
			if p == devNullPath {
				cur.Deleted = true
			}
		case strings.HasPrefix(bare, "@@ "):
			if !inHunk {
				cur.FileHeader = headerBuf.String()
				inHunk = true
			}
			oldStart, oldCount, newStart, newCount, err := parseHunkHeader(bare)
			if err != nil {
				return nil, err
			}
			targetPath := cur.NewPath
			if cur.Deleted || targetPath == "" || targetPath == devNullPath {
				targetPath = cur.OldPath
			}
			if err := validateDiffPath(targetPath); err != nil {
				return nil, err
			}
			cur.Path = targetPath
			var body strings.Builder
			body.WriteString(line)
			adds, deletes := 0, 0
			oldSeen, newSeen := 0, 0
			for i+1 < len(lines) {
				next := lines[i+1]
				nextBare := trimEOL(next)
				if oldSeen >= oldCount && newSeen >= newCount {
					// 行数耗尽后，仅允许紧跟在 hunk 末尾的 "\ No newline at end of file" 标记。
					if strings.HasPrefix(next, "\\") {
						body.WriteString(next)
						i++
						continue
					}
					break
				}
				if next == "" {
					i++
					continue
				}
				switch next[0] {
				case '+':
					adds++
					newSeen++
				case '-':
					deletes++
					oldSeen++
				case ' ':
					oldSeen++
					newSeen++
				case '\\':
				default:
					return nil, fmt.Errorf("gitws: invalid hunk body line %q", nextBare)
				}
				body.WriteString(next)
				i++
			}
			if oldSeen != oldCount || newSeen != newCount {
				return nil, fmt.Errorf("gitws: hunk %s line count mismatch: old %d/%d new %d/%d",
					targetPath, oldSeen, oldCount, newSeen, newCount)
			}
			idx := len(cur.Hunks) + 1
			cur.Hunks = append(cur.Hunks, Hunk{
				ID:       fmt.Sprintf("%s:%s:%d", group, targetPath, idx),
				Path:     targetPath,
				OldPath:  cur.OldPath,
				NewPath:  cur.NewPath,
				Index:    idx,
				Group:    group,
				Header:   bare,
				OldStart: oldStart,
				OldCount: oldCount,
				NewStart: newStart,
				NewCount: newCount,
				Body:     body.String(),
				Adds:     adds,
				Deletes:  deletes,
				NewFile:  cur.NewFile,
				Deleted:  cur.Deleted,
			})
		case !inHunk:
			headerBuf.WriteString(line)
		}
	}
	flushFile()
	for _, f := range files {
		if f.Path != "" {
			if err := validateDiffPath(f.Path); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

// ComputeSelectionHash 基于已选中的 Hunk 内容计算确定性 SHA-256 选区摘要（sha256:<hex>）。
// 勾选集合变更即令摘要变化；顺序无关，重复 ID 自动去重，空选区返回 ErrEmptySelection。
func ComputeSelectionHash(files []FileDiff, selectedIDs []string) (string, error) {
	selected, err := resolveSelectedHunks(files, selectedIDs)
	if err != nil {
		return "", err
	}
	return hashSelectedHunks(selected), nil
}

func hashSelectedHunks(selected []Hunk) string {
	h := sha256.New()
	for _, hk := range selected {
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00", hk.ID, hk.Path, hk.Group, hk.Header, hk.Body)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ApplySelectedHunks 严格核对 selection_hash、路径权限与原文件基线 SHA-256 后，
// 将用户勾选的 Hunk 原子应用至原目录，写入 approvals(action='apply_hunks') 审计记录，
// 并在 ReleaseLease 为 true 时销毁 Worktree、置任务为 completed 并释放写锁。
func (m *Manager) ApplySelectedHunks(ctx context.Context, req ApplyRequest) (*ApplyResult, error) {
	if err := validateIDs(req.ProjectID, req.TaskID); err != nil {
		return nil, err
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		return nil, errors.New("gitws: actor is required to apply hunks")
	}
	selected, err := resolveSelectedHunks(req.Files, req.SelectedIDs)
	if err != nil {
		return nil, err
	}
	actualHash := hashSelectedHunks(selected)
	if req.ExpectedSelectionHash == "" || actualHash != req.ExpectedSelectionHash {
		return nil, fmt.Errorf("%w: got %q, want %q", ErrSelectionHashMismatch, req.ExpectedSelectionHash, actualHash)
	}

	wtPath, err := m.lookupLeasePath(ctx, req.ProjectID, req.TaskID)
	if err != nil {
		return nil, err
	}
	project, err := m.db.GetProject(ctx, req.ProjectID)
	if err != nil {
		return nil, err
	}
	scope, err := workspace.ScopeOf(project)
	if err != nil {
		return nil, err
	}
	task, err := m.db.GetTask(ctx, req.TaskID)
	if err != nil {
		return nil, err
	}
	if task.ProjectID != req.ProjectID {
		return nil, fmt.Errorf("gitws: task %s does not belong to project %s", req.TaskID, req.ProjectID)
	}
	baseRevID := task.RevisionID
	if task.BaseRevID != nil && *task.BaseRevID != "" {
		baseRevID = *task.BaseRevID
	}
	baseRev, err := m.db.GetRevision(ctx, baseRevID)
	if err != nil {
		return nil, err
	}
	manifest, err := workspace.ReadManifest(ctx, m.db, baseRev)
	if err != nil {
		return nil, fmt.Errorf("gitws: read base manifest: %w", err)
	}
	baseHashes := make(map[string]string, len(manifest))
	for _, entry := range manifest {
		baseHashes[entry.Path] = entry.SHA256
	}

	binaryPaths := make(map[string]bool)
	for _, f := range req.Files {
		if f.Binary {
			binaryPaths[f.Path] = true
		}
	}
	byFile := make(map[string][]Hunk)
	var orderedPaths []string
	for _, hk := range selected {
		if binaryPaths[hk.Path] {
			return nil, fmt.Errorf("%w: %s", ErrBinaryDiffUnsupported, hk.Path)
		}
		if err := validateDiffPath(hk.Path); err != nil {
			return nil, err
		}
		if err := scope.Allows(hk.Path, false); err != nil {
			return nil, err
		}
		if _, ok := byFile[hk.Path]; !ok {
			orderedPaths = append(orderedPaths, hk.Path)
		}
		byFile[hk.Path] = append(byFile[hk.Path], hk)
	}
	slices.Sort(orderedPaths)

	root, err := os.OpenRoot(scope.RootPath())
	if err != nil {
		return nil, fmt.Errorf("gitws: open project root: %w", err)
	}
	defer root.Close()

	// 第一阶段：全部在内存中完成原文件 SHA-256 防冲突校验与 Hunk 应用，任一失败绝不落盘。
	plans := make([]filePlan, 0, len(orderedPaths))
	for _, rel := range orderedPaths {
		plan, err := prepareFilePlan(root, rel, byFile[rel], baseHashes)
		if err != nil {
			return nil, err
		}
		plans = append(plans, plan)
	}

	// 第二阶段：落盘修改；若中途出错，尽力回滚本次已改动文件。
	var appliedFiles, deletedFiles []string
	appliedPlans := make([]filePlan, 0, len(plans))
	for _, plan := range plans {
		if err := applyFilePlan(root, plan); err != nil {
			for i := len(appliedPlans) - 1; i >= 0; i-- {
				_ = rollbackFilePlan(root, appliedPlans[i])
			}
			return nil, fmt.Errorf("gitws: apply %s: %w", plan.path, err)
		}
		appliedPlans = append(appliedPlans, plan)
		if plan.deleteFile {
			deletedFiles = append(deletedFiles, plan.path)
		} else {
			appliedFiles = append(appliedFiles, plan.path)
		}
	}

	// 第三阶段：先写入不可覆盖的人工审批审计行，再按需销毁 Worktree 并释放写锁。
	approvalID := ulid.Make().String()
	now := time.Now().UTC().UnixMilli()
	selectedCopy := make([]string, len(selected))
	for i, hk := range selected {
		selectedCopy[i] = hk.ID
	}
	basisRaw, err := json.Marshal(map[string]any{
		"base_rev_id":   baseRevID,
		"selected_ids":  selectedCopy,
		"applied_files": appliedFiles,
		"deleted_files": deletedFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("gitws: encode approval basis: %w", err)
	}
	if err := m.db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, task_id, action, target_ref, decision, actor, basis_json, created_at)
			VALUES (?, ?, ?, 'apply_hunks', ?, 'approved', ?, ?, ?)`,
			approvalID, req.ProjectID, req.TaskID, actualHash, actor, string(basisRaw), now)
		return err
	}); err != nil {
		return nil, fmt.Errorf("gitws: record approval: %w", err)
	}

	if req.ReleaseLease {
		if err := m.removeWorktree(ctx, project, req.TaskID, wtPath); err != nil {
			return &ApplyResult{
				SelectionHash: actualHash,
				AppliedFiles:  appliedFiles,
				DeletedFiles:  deletedFiles,
				ApprovalID:    approvalID,
			}, err
		}
		ended := time.Now().UTC().UnixMilli()
		if err := m.db.WriteTx(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `DELETE FROM worktree_leases WHERE project_id = ? AND task_id = ?`, req.ProjectID, req.TaskID)
			if err := requireAffected(res, err, ErrLeaseNotHeld); err != nil {
				return err
			}
			res, err = tx.ExecContext(ctx, `UPDATE tasks SET state = 'completed', updated_at = ?, ended_at = ?
				WHERE task_id = ? AND project_id = ?`, ended, ended, req.TaskID, req.ProjectID)
			return requireAffected(res, err, fmt.Errorf("%w: task %s", store.ErrNotFound, req.TaskID))
		}); err != nil {
			return nil, fmt.Errorf("gitws: finalize applied task: %w", err)
		}
	}

	return &ApplyResult{
		SelectionHash: actualHash,
		AppliedFiles:  appliedFiles,
		DeletedFiles:  deletedFiles,
		ApprovalID:    approvalID,
	}, nil
}

func resolveSelectedHunks(files []FileDiff, selectedIDs []string) ([]Hunk, error) {
	index := make(map[string]Hunk)
	for _, f := range files {
		for _, hk := range f.Hunks {
			index[hk.ID] = hk
		}
	}
	seen := make(map[string]bool, len(selectedIDs))
	var out []Hunk
	for _, id := range selectedIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		hk, ok := index[id]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrHunkNotFound, id)
		}
		seen[id] = true
		out = append(out, hk)
	}
	if len(out) == 0 {
		return nil, ErrEmptySelection
	}
	slices.SortFunc(out, func(a, b Hunk) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if c := strings.Compare(a.Group, b.Group); c != 0 {
			return c
		}
		if a.Index != b.Index {
			return a.Index - b.Index
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func prepareFilePlan(root *os.Root, rel string, hunks []Hunk, baseHashes map[string]string) (filePlan, error) {
	native := filepath.FromSlash(rel)
	isNew := slices.ContainsFunc(hunks, func(h Hunk) bool { return h.NewFile })
	isDeleted := slices.ContainsFunc(hunks, func(h Hunk) bool { return h.Deleted })

	var plan filePlan
	plan.path = rel
	plan.newFile = isNew
	plan.origMode = 0o644

	existing, statErr := root.Lstat(native)
	switch {
	case isNew:
		if statErr == nil {
			return filePlan{}, fmt.Errorf("%w: new file %s already exists in workspace", ErrBaseFileModified, rel)
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return filePlan{}, statErr
		}
		if _, inBase := baseHashes[rel]; inBase {
			return filePlan{}, fmt.Errorf("%w: new file %s already existed in base manifest", ErrBaseFileModified, rel)
		}
	case errors.Is(statErr, os.ErrNotExist):
		return filePlan{}, fmt.Errorf("%w: %s was deleted from workspace", ErrBaseFileModified, rel)
	case statErr != nil:
		return filePlan{}, statErr
	default:
		if !existing.Mode().IsRegular() {
			return filePlan{}, fmt.Errorf("%w: %s is not a regular file", workspace.ErrNotRegularFile, rel)
		}
		f, err := root.Open(native)
		if err != nil {
			return filePlan{}, err
		}
		raw, readErr := io.ReadAll(f)
		closeErr := f.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return filePlan{}, err
		}
		wantHash, ok := baseHashes[rel]
		if !ok {
			return filePlan{}, fmt.Errorf("%w: %s is missing from base manifest", ErrBaseFileModified, rel)
		}
		actualHash := sha256Digest(raw)
		if actualHash != wantHash {
			return filePlan{}, fmt.Errorf("%w: %s (base=%s actual=%s)", ErrBaseFileModified, rel, wantHash, actualHash)
		}
		plan.hadOriginal = true
		plan.original = raw
		plan.origMode = existing.Mode().Perm()
	}

	origLines := splitKeepEOL(string(plan.original))
	updatedLines, err := applyHunksToLines(origLines, hunks)
	if err != nil {
		return filePlan{}, fmt.Errorf("gitws: %s: %w", rel, err)
	}
	if isDeleted && len(updatedLines) == 0 {
		plan.deleteFile = true
		return plan, nil
	}
	var out strings.Builder
	for _, line := range updatedLines {
		out.WriteString(line)
	}
	plan.updated = []byte(out.String())
	return plan, nil
}

// applyHunksToLines 校验同文件选区不重叠后，按 OldStart 降序应用，保证跳过前序 Hunk 时行号零偏移。
func applyHunksToLines(orig []string, hunks []Hunk) ([]string, error) {
	type parsedRange struct {
		hunk     Hunk
		startIdx int // 0-based
		endIdx   int // exclusive
		expected []string
		replaced []string
	}
	ranges := make([]parsedRange, 0, len(hunks))
	for _, hk := range hunks {
		exp, rep, err := parseHunkLines(hk)
		if err != nil {
			return nil, err
		}
		start := max(hk.OldStart-1, 0)
		if hk.NewFile {
			start = 0
		}
		end := start + len(exp)
		if end > len(orig) {
			return nil, fmt.Errorf("%w: hunk %s out of bounds (%d..%d > %d)", ErrBaseFileModified, hk.ID, start, end, len(orig))
		}
		for i, want := range exp {
			if orig[start+i] != want {
				return nil, fmt.Errorf("%w: hunk %s context mismatch at line %d", ErrBaseFileModified, hk.ID, start+i+1)
			}
		}
		ranges = append(ranges, parsedRange{hunk: hk, startIdx: start, endIdx: end, expected: exp, replaced: rep})
	}
	slices.SortFunc(ranges, func(a, b parsedRange) int {
		if a.startIdx != b.startIdx {
			return a.startIdx - b.startIdx
		}
		return a.endIdx - b.endIdx
	})
	for i := 1; i < len(ranges); i++ {
		prev, cur := ranges[i-1], ranges[i]
		if cur.startIdx < prev.endIdx || (cur.startIdx == prev.startIdx && cur.hunk.OldCount == 0 && prev.hunk.OldCount == 0) {
			return nil, fmt.Errorf("%w: %s and %s", ErrHunkOverlap, prev.hunk.ID, cur.hunk.ID)
		}
	}
	lines := slices.Clone(orig)
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		next := make([]string, 0, len(lines)-(r.endIdx-r.startIdx)+len(r.replaced))
		next = append(next, lines[:r.startIdx]...)
		next = append(next, r.replaced...)
		next = append(next, lines[r.endIdx:]...)
		lines = next
	}
	return lines, nil
}

func parseHunkLines(hk Hunk) (expected, replaced []string, err error) {
	bodyLines := splitKeepEOL(hk.Body)
	if len(bodyLines) == 0 {
		return nil, nil, fmt.Errorf("empty hunk body for %s", hk.ID)
	}
	var lastKind byte
	for _, line := range bodyLines[1:] {
		if line == "" {
			continue
		}
		prefix := line[0]
		content := line[1:]
		switch prefix {
		case ' ':
			expected = append(expected, content)
			replaced = append(replaced, content)
			lastKind = ' '
		case '-':
			expected = append(expected, content)
			lastKind = '-'
		case '+':
			replaced = append(replaced, content)
			lastKind = '+'
		case '\\':
			// "\ No newline at end of file" 去掉紧邻上一行的行尾换行符。
			switch lastKind {
			case ' ':
				stripLastEOL(expected)
				stripLastEOL(replaced)
			case '-':
				stripLastEOL(expected)
			case '+':
				stripLastEOL(replaced)
			}
		default:
			return nil, nil, fmt.Errorf("unexpected hunk line prefix %q in %s", string(prefix), hk.ID)
		}
	}
	return expected, replaced, nil
}

func stripLastEOL(lines []string) {
	if len(lines) == 0 {
		return
	}
	lines[len(lines)-1] = trimEOL(lines[len(lines)-1])
}

func applyFilePlan(root *os.Root, plan filePlan) error {
	native := filepath.FromSlash(plan.path)
	if plan.deleteFile {
		if err := root.Remove(native); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeRootAtomic(root, native, plan.updated, plan.origMode)
}

func rollbackFilePlan(root *os.Root, plan filePlan) error {
	native := filepath.FromSlash(plan.path)
	if !plan.hadOriginal {
		if err := root.Remove(native); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeRootAtomic(root, native, plan.original, plan.origMode)
}

// writeRootAtomic 经 os.Root 在目标目录写临时文件并原子覆盖（避免半截文件与 symlink 逃逸）。
func writeRootAtomic(root *os.Root, native string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(native)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	// os.Root 不提供 CreateTemp，用 ULID 生成同目录唯一临时文件名并 O_EXCL 创建。
	tmpName := filepath.Join(dir, ".yuanjian-tmp-"+ulid.Make().String())
	if dir == "." {
		tmpName = ".yuanjian-tmp-" + ulid.Make().String()
	}
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmpName) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return root.Rename(tmpName, native)
}

func buildNewFileDiff(wtRoot *os.Root, rel string) ([]byte, error) {
	f, err := wtRoot.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "diff --git a/%s b/%s\nnew file mode 100644\n", rel, rel)
	if bytes.IndexByte(data, 0) >= 0 {
		fmt.Fprintf(&buf, "Binary files /dev/null and b/%s differ\n", rel)
		return []byte(buf.String()), nil
	}
	fmt.Fprintf(&buf, "--- /dev/null\n+++ b/%s\n", rel)
	lines := splitKeepEOL(string(data))
	if len(lines) == 0 {
		buf.WriteString("@@ -0,0 +0,0 @@\n")
		return []byte(buf.String()), nil
	}
	fmt.Fprintf(&buf, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, line := range lines {
		buf.WriteByte('+')
		buf.WriteString(line)
		if !strings.HasSuffix(line, "\n") {
			buf.WriteString("\n\\ No newline at end of file\n")
		}
	}
	return []byte(buf.String()), nil
}

func parseDiffGitPaths(line string) (oldPath, newPath string, ok bool) {
	rest, found := strings.CutPrefix(line, "diff --git a/")
	if !found {
		return "", "", false
	}
	sep := strings.Index(rest, " b/")
	if sep < 0 {
		return "", "", false
	}
	return rest[:sep], rest[sep+3:], true
}

func parseUnifiedPath(raw, prefix string) string {
	// 剥离标准 unified diff 路径后可选的制表符时间戳。
	if p, _, hasTab := strings.Cut(raw, "\t"); hasTab {
		raw = p
	}
	raw = strings.TrimSpace(raw)
	if raw == devNullPath {
		return devNullPath
	}
	if trimmed, ok := strings.CutPrefix(raw, prefix); ok {
		return filepath.ToSlash(trimmed)
	}
	return filepath.ToSlash(raw)
}

func parseHunkHeader(line string) (oldStart, oldCount, newStart, newCount int, err error) {
	rest, ok := strings.CutPrefix(line, "@@ -")
	if !ok {
		return 0, 0, 0, 0, fmt.Errorf("gitws: malformed hunk header %q", line)
	}
	rangePart, _, ok := strings.Cut(rest, " @@")
	if !ok {
		return 0, 0, 0, 0, fmt.Errorf("gitws: malformed hunk header %q", line)
	}
	oldPart, newPart, ok := strings.Cut(rangePart, " +")
	if !ok {
		return 0, 0, 0, 0, fmt.Errorf("gitws: malformed hunk header %q", line)
	}
	if oldStart, oldCount, err = parseRange(oldPart); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("gitws: malformed hunk header %q: %w", line, err)
	}
	if newStart, newCount, err = parseRange(newPart); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("gitws: malformed hunk header %q: %w", line, err)
	}
	return oldStart, oldCount, newStart, newCount, nil
}

func parseRange(s string) (start, count int, err error) {
	if a, b, hasComma := strings.Cut(s, ","); hasComma {
		start, err = strconv.Atoi(a)
		if err != nil {
			return 0, 0, err
		}
		count, err = strconv.Atoi(b)
		if err != nil {
			return 0, 0, err
		}
		return start, count, nil
	}
	start, err = strconv.Atoi(s)
	if err != nil {
		return 0, 0, err
	}
	return start, 1, nil
}

func validateDiffPath(rel string) error {
	if rel == "" || rel == devNullPath || rel == "." {
		return fmt.Errorf("%w: invalid diff path %q", workspace.ErrPathDenied, rel)
	}
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return fmt.Errorf("%w: invalid diff path %q", workspace.ErrPathDenied, rel)
	}
	clean := path.Clean(rel)
	if clean != rel || clean == ".." || strings.HasPrefix(clean, "../") || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return fmt.Errorf("%w: diff path escapes root %q", workspace.ErrPathDenied, rel)
	}
	return nil
}

func splitKeepEOL(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func trimEOL(line string) string {
	line = strings.TrimSuffix(line, "\n")
	return strings.TrimSuffix(line, "\r")
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
