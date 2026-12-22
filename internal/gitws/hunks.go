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
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bluekeyes/go-gitdiff/gitdiff"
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
	ErrApprovalNotReady      = errors.New("gitws: task is not waiting for approval")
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
	lines    []gitdiff.Line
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
	SelectionHash  string          `json:"selection_hash"`
	AppliedFiles   []string        `json:"applied_files"`
	DeletedFiles   []string        `json:"deleted_files"`
	ApprovalID     string          `json:"approval_id"`
	Revision       *store.Revision `json:"revision"`
	CleanupPending bool            `json:"cleanup_pending"`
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
	wtPath, err := m.WorktreePath(ctx, projectID, taskID)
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

// ParseGroupedDiff 将 Git diff 的结构化结果转换为审批面板使用的分组。
func ParseGroupedDiff(raw []byte, group string) ([]FileDiff, error) {
	if group != GroupFeature && group != GroupCleanup {
		return nil, fmt.Errorf("gitws: invalid diff group %q", group)
	}
	parsed, preamble, err := gitdiff.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("gitws: parse diff: %w", err)
	}
	if strings.TrimSpace(preamble) != "" {
		return nil, errors.New("gitws: unexpected content before diff")
	}
	files := make([]FileDiff, 0, len(parsed))
	plain := bytes.HasPrefix(bytes.TrimSpace(raw), []byte("--- "))
	for _, f := range parsed {
		oldPath, newPath := f.OldName, f.NewName
		if plain {
			oldPath, newPath = trimPlainDiffPrefix(oldPath), trimPlainDiffPrefix(newPath)
		}
		target := newPath
		if f.IsDelete {
			target, newPath = oldPath, devNullPath
		} else if f.IsNew {
			oldPath = devNullPath
		}
		if err := validateDiffPath(target); err != nil {
			return nil, err
		}
		header := *f
		header.TextFragments, header.BinaryFragment, header.ReverseBinaryFragment = nil, nil, nil
		view := FileDiff{Path: target, OldPath: oldPath, NewPath: newPath, NewFile: f.IsNew,
			Deleted: f.IsDelete, Binary: f.IsBinary, FileHeader: header.String()}
		fragments := f.TextFragments
		if len(fragments) == 0 && !f.IsBinary && (f.IsNew || f.IsDelete) {
			fragments = []*gitdiff.TextFragment{{}}
		}
		for i, frag := range fragments {
			view.Hunks = append(view.Hunks, Hunk{
				ID: fmt.Sprintf("%s:%s:%d", group, target, i+1), Index: i + 1, Group: group,
				Path: target, OldPath: oldPath, NewPath: newPath, NewFile: f.IsNew, Deleted: f.IsDelete,
				Header: strings.TrimSuffix(frag.Header(), "\n"), Body: frag.String(), lines: frag.Lines,
				OldStart: int(frag.OldPosition), OldCount: int(frag.OldLines), NewStart: int(frag.NewPosition),
				NewCount: int(frag.NewLines), Adds: int(frag.LinesAdded), Deletes: int(frag.LinesDeleted),
			})
		}
		files = append(files, view)
	}
	return files, nil
}

// PartitionCleanup 仅把完整删除的旧符号单独交给清理审批。上下文行不能作为删除证据。
func (h Hunk) PartitionCleanup(ranges [][2]int) []Hunk {
	if h.Deletes == 0 || h.NewFile {
		return []Hunk{h}
	}
	deleted := make(map[int]bool)
	old := h.OldStart
	for _, line := range h.lines {
		if line.Old() {
			deleted[old] = !line.New()
			old++
		}
	}
	clean := make(map[int]bool)
	for _, r := range ranges {
		if r[0] < h.OldStart || r[1] >= h.OldStart+h.OldCount {
			continue
		}
		complete := true
		for n := r[0]; n <= r[1]; n++ {
			if !deleted[n] {
				complete = false
				break
			}
		}
		if complete {
			for n := r[0]; n <= r[1]; n++ {
				clean[n] = true
			}
		}
	}
	if len(clean) == 0 {
		return []Hunk{h}
	}
	old, next := h.OldStart, h.NewStart
	var parts []Hunk
	for i := 0; i < len(h.lines); {
		line := h.lines[i]
		if line.Old() && line.New() {
			old++
			next++
			i++
			continue
		}
		cleanup := line.Old() && clean[old]
		start := i
		frag := gitdiff.TextFragment{OldPosition: int64(old), NewPosition: int64(next)}
		for i < len(h.lines) {
			l := h.lines[i]
			if l.Old() && l.New() || (l.Old() && clean[old]) != cleanup {
				break
			}
			if l.Old() {
				frag.LinesDeleted++
				old++
			} else {
				frag.LinesAdded++
				next++
			}
			i++
		}
		frag.Lines = h.lines[start:i]
		frag.OldLines, frag.NewLines = frag.LinesDeleted, frag.LinesAdded
		if frag.OldLines == 0 {
			frag.OldPosition--
		}
		if frag.NewLines == 0 {
			frag.NewPosition = max(0, frag.NewPosition-1)
		}
		part := h
		part.ID = fmt.Sprintf("%s.%d", h.ID, len(parts)+1)
		part.lines, part.Body, part.Header = frag.Lines, frag.String(), strings.TrimSuffix(frag.Header(), "\n")
		part.OldStart, part.NewStart = int(frag.OldPosition), int(frag.NewPosition)
		part.OldCount, part.Deletes = int(frag.OldLines), int(frag.LinesDeleted)
		part.NewCount, part.Adds = int(frag.NewLines), int(frag.LinesAdded)
		if cleanup {
			part.Group = GroupCleanup
		}
		parts = append(parts, part)
	}
	return parts
}

// 普通 Unified Diff 的路径由库原样返回；审批界面使用去掉 a/、b/ 后的路径。
func trimPlainDiffPrefix(name string) string {
	if prefix, rest, ok := strings.Cut(name, "/"); ok && (prefix == "a" || prefix == "b") {
		return rest
	}
	return name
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
func (m *Manager) ApplySelectedHunks(ctx context.Context, req ApplyRequest) (_ *ApplyResult, applyErr error) {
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

	wtPath, err := m.WorktreePath(ctx, req.ProjectID, req.TaskID)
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
	if task.State != "waiting_approval" {
		return nil, ErrApprovalNotReady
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
		if err := checkApprovalPath(scope, rel); err != nil {
			return nil, err
		}
		plan, err := prepareFilePlan(root, rel, byFile[rel], baseHashes)
		if err != nil {
			return nil, err
		}
		plans = append(plans, plan)
	}
	if err := m.stageApprovalRecovery(ctx, req.ProjectID, req.TaskID, plans); err != nil {
		return nil, fmt.Errorf("gitws: persist approval recovery: %w", err)
	}
	defer func() {
		if applyErr != nil {
			recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			applyErr = errors.Join(applyErr, m.restorePendingApproval(recoveryCtx, req.ProjectID, req.TaskID))
		}
	}()

	result := &ApplyResult{SelectionHash: actualHash, ApprovalID: ulid.Make().String()}
	for _, plan := range plans {
		if err := applyFilePlan(root, plan); err != nil {
			return nil, fmt.Errorf("gitws: apply %s: %w", plan.path, err)
		}
		if plan.deleteFile {
			result.DeletedFiles = append(result.DeletedFiles, plan.path)
		} else {
			result.AppliedFiles = append(result.AppliedFiles, plan.path)
		}
	}
	revision, err := workspace.PrepareRevision(ctx, m.db, project)
	if err != nil {
		return nil, fmt.Errorf("gitws: prepare approved revision: %w", err)
	}
	revision.BaseRevisionID = &baseRevID
	result.Revision = revision
	if err := m.recordAppliedHunks(ctx, req, result, baseRevID, actor, selected); err != nil {
		return nil, fmt.Errorf("gitws: record approval: %w", err)
	}
	if req.ReleaseLease {
		// 审批事务成功后，只有任务专用目录需要清理；启动时可再次清理残留目录。
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if err := m.removeWorktree(cleanCtx, project, req.TaskID, wtPath); err != nil {
			result.CleanupPending = true
			log.Printf("gitws: remove approved worktree %s: %v", req.TaskID, err)
		}
	}
	return result, nil
}

func (m *Manager) recordAppliedHunks(ctx context.Context, req ApplyRequest, result *ApplyResult, baseRevID, actor string, selected []Hunk) error {
	now := time.Now().UTC().UnixMilli()
	ids := make([]string, len(selected))
	for i, hk := range selected {
		ids[i] = hk.ID
	}
	basisRaw, err := json.Marshal(struct {
		BaseRevID    string   `json:"base_rev_id"`
		SelectedIDs  []string `json:"selected_ids"`
		AppliedFiles []string `json:"applied_files"`
		DeletedFiles []string `json:"deleted_files"`
	}{baseRevID, ids, result.AppliedFiles, result.DeletedFiles})
	if err != nil {
		return fmt.Errorf("encode approval basis: %w", err)
	}
	return m.db.WriteDurableTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, task_id, action, target_ref, decision, actor, basis_json, created_at)
			VALUES (?, ?, ?, 'apply_hunks', ?, 'approved', ?, ?, ?)`,
			result.ApprovalID, req.ProjectID, req.TaskID, result.SelectionHash, actor, string(basisRaw), now); err != nil {
			return err
		}
		if err := m.db.CreateRevision(ctx, tx, result.Revision); err != nil {
			return err
		}
		if !req.ReleaseLease {
			return clearApprovalRecovery(ctx, tx, req.ProjectID, req.TaskID)
		}
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET state = 'completed', updated_at = ?, ended_at = ?
			WHERE task_id = ? AND project_id = ? AND state = 'waiting_approval'`, now, now, req.TaskID, req.ProjectID)
		if err := requireAffected(res, err, ErrApprovalNotReady); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `DELETE FROM worktree_leases WHERE project_id = ? AND task_id = ?`, req.ProjectID, req.TaskID)
		return requireAffected(res, err, ErrLeaseNotHeld)
	})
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

	origLines := slices.Collect(strings.Lines(string(plan.original)))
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
		replaced []string
	}
	ranges := make([]parsedRange, 0, len(hunks))
	for _, hk := range hunks {
		var exp, rep []string
		for _, line := range hk.lines {
			if line.Old() {
				exp = append(exp, line.Line)
			}
			if line.New() {
				rep = append(rep, line.Line)
			}
		}
		start := max(hk.OldStart-1, 0)
		if hk.OldCount == 0 {
			start = hk.OldStart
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
		ranges = append(ranges, parsedRange{hunk: hk, startIdx: start, endIdx: end, replaced: rep})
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

func applyFilePlan(root *os.Root, plan filePlan) error {
	native := filepath.FromSlash(plan.path)
	if plan.deleteFile {
		if err := root.Remove(native); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return workspace.WriteRootAtomic(root, native, plan.updated, plan.origMode)
}

func rollbackFilePlan(root *os.Root, plan filePlan) error {
	native := filepath.FromSlash(plan.path)
	if !plan.hadOriginal {
		if err := root.Remove(native); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return workspace.WriteRootAtomic(root, native, plan.original, plan.origMode)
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
	diff := gitdiff.File{NewName: rel, IsNew: true, NewMode: 0o100644, IsBinary: bytes.IndexByte(data, 0) >= 0}
	if !diff.IsBinary && len(data) > 0 {
		frag := &gitdiff.TextFragment{NewPosition: 1}
		for line := range strings.Lines(string(data)) {
			frag.Lines = append(frag.Lines, gitdiff.Line{Op: gitdiff.OpAdd, Line: line})
		}
		frag.NewLines, frag.LinesAdded = int64(len(frag.Lines)), int64(len(frag.Lines))
		diff.TextFragments = []*gitdiff.TextFragment{frag}
	}
	return []byte(diff.String()), nil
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

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
