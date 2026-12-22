package gitws

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"yuanjian/internal/store"
	"yuanjian/internal/workspace"
)

var (
	// ErrGateBlocked 表示交付动作被当前门禁预设拦截（且未匹配有效的一次性具名豁免）。
	ErrGateBlocked = errors.New("gitws: delivery blocked by gate policy")
	// ErrWaiverDenied 表示 strict 模式下不允许豁免。
	ErrWaiverDenied = errors.New("gitws: strict gate preset forbids waiving blocked deliveries")
	// ErrTargetChanged 表示预览门禁后分支提交或待交付 Diff 已变化，拒绝按旧预览执行。
	ErrTargetChanged = errors.New("gitws: delivery target changed since gate preview")
)

const emptyTreeOID = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

var defaultHighRiskPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(^|[/_.-])(auth|jwt|oauth|login|session|token|password|permission|rbac)([/_.-]|$)`),
	regexp.MustCompile(`(?i)(^|[/_.-])(crypto|encrypt|decrypt|hmac|aes|rsa|ecdsa|tls|x509|sha1|md5)([/_.-]|$)`),
	regexp.MustCompile(`(?i)(^|[/_.-])(payment|billing|charge|refund|invoice|wallet|balance)([/_.-]|$)`),
	regexp.MustCompile(`(?i)(^|[/_.-])(sql|queryraw)([/_.-]|$)`),
	regexp.MustCompile(`(?i)(^|[/_.-])(exec|subprocess|shell)([/_.-]|$)`),
	regexp.MustCompile(`(?i)(^|[/_.-])(malloc|calloc|realloc|memcpy|memmove|strcpy|strcat|unsafe)([/_.-]|$)`),
}

// DeliveryTarget 描述一次待交付动作锁定的目标引用、提交编号、差异摘要与变更文件清单。
type DeliveryTarget struct {
	Action            string            `json:"action"` // git_commit | git_push | git_pr
	Remote            string            `json:"remote,omitempty"`
	Branch            string            `json:"branch"`
	BaseBranch        string            `json:"base_branch,omitempty"`
	CommitOID         string            `json:"commit_oid,omitempty"`
	DiffHash          string            `json:"diff_hash"`
	TargetRef         string            `json:"target_ref"`
	ChangedFiles      []string          `json:"changed_files"`
	ChangedFileHashes map[string]string `json:"-"`
}

// GateRequest 描述一次提交/推送/PR 前的门禁评估输入。
type GateRequest struct {
	ProjectID         string
	Action            string // git_commit | git_push | git_pr
	Remote            string
	Branch            string
	BaseBranch        string
	CommitOID         string
	DiffHash          string
	ChangedFiles      []string
	ChangedFileHashes map[string]string
	HighRiskFiles     []string // 可选；为空时按 defaultHighRiskPatterns 从 ChangedFiles 识别
	ConfirmUncovered  bool
	Preset            string // personal | team | strict（空则读取 projects.gate_preset）
}

// GateDecision 返回门禁评估结论、阻塞项、未覆盖高风险文件与已匹配的豁免 ID（若有）。
type GateDecision struct {
	Allowed                bool     `json:"allowed"`
	RequiresConfirm        bool     `json:"requires_confirm"`
	Preset                 string   `json:"preset"`
	Action                 string   `json:"action"`
	TargetRef              string   `json:"target_ref"`
	CommitOID              string   `json:"commit_oid,omitempty"`
	WaiverAllowed          bool     `json:"waiver_allowed"`
	WaivedByApprovalID     string   `json:"waived_by_approval_id,omitempty"`
	BlockingOccurrences    []string `json:"blocking_occurrences"`
	UncoveredHighRiskFiles []string `json:"uncovered_high_risk_files"`
	Warnings               []string `json:"warnings"`
}

// WaiverRequest 严格绑定单个交付动作、目标引用、提交编号与差异摘要的一次性具名豁免请求。
type WaiverRequest struct {
	ProjectID  string
	TaskID     string
	Action     string // git_commit | git_push | git_pr
	Remote     string
	Branch     string
	BaseBranch string
	CommitOID  string
	DiffHash   string
	Preset     string
	Actor      string
	Reason     string
}

// CommitRequest 封装分步人工确认的受控 Commit 请求。
type CommitRequest struct {
	GitBin           string
	RepoDir          string
	ProjectID        string
	TaskID           string
	Actor            string
	AuthorEmail      string
	Message          string
	Preset           string
	ExpectedBranch   string
	ExpectedDiffHash string
	HighRiskFiles    []string
	ConfirmUncovered bool
}

// PushRequest 封装分步人工确认的受控 Push 请求。
type PushRequest struct {
	GitBin            string
	RepoDir           string
	Remote            string
	Branch            string
	ProjectID         string
	TaskID            string
	Actor             string
	Preset            string
	ExpectedCommitOID string
	ExpectedDiffHash  string
	HighRiskFiles     []string
	ConfirmUncovered  bool
}

// BuildGateTargetRef 构造唯一绑定动作、目标、锁定提交与差异摘要的门禁引用键。
func BuildGateTargetRef(action, remote, branch, baseBranch, commitOID, diffHash string) string {
	act := strings.TrimSpace(action)
	rem := cmp.Or(strings.TrimSpace(remote), "origin")
	br := strings.TrimSpace(branch)
	base := strings.TrimSpace(baseBranch)
	oid := strings.TrimSpace(commitOID)
	dh := strings.TrimSpace(diffHash)
	var target string
	switch act {
	case "git_commit":
		target = br
	case "git_push":
		target = rem + "/" + br
	case "git_pr":
		target = rem + ":" + base + ".." + br
	default:
		target = br
	}
	return fmt.Sprintf("%s|%s|%s|%s", act, target, oid, dh)
}

// InspectDeliveryTarget 解析并锁定本次交付动作的真实分支、提交对象、差异摘要与受影响文件。
// git_push 和 git_pr 始终基于 refs/heads/<branch> 而非当前 HEAD 计算，避免切分支后校验对象漂移。
func InspectDeliveryTarget(ctx context.Context, gitBin, repoDir, action, remote, branch, baseBranch string) (*DeliveryTarget, error) {
	act := strings.TrimSpace(action)
	rem := cmp.Or(strings.TrimSpace(remote), "origin")
	br := strings.TrimSpace(branch)
	base := strings.TrimSpace(baseBranch)

	switch act {
	case "git_commit":
		curBranch, err := CurrentBranch(ctx, gitBin, repoDir)
		if err != nil {
			return nil, err
		}
		if br == "" {
			br = curBranch
		} else if br != curBranch {
			return nil, fmt.Errorf("%w: current branch %q != expected %q", ErrTargetChanged, curBranch, br)
		}
		diffBytes, err := RunGit(ctx, gitBin, repoDir, "diff", "--cached", "--no-renames", "--no-ext-diff", "--no-textconv")
		if err != nil {
			return nil, err
		}
		filesBytes, err := RunGit(ctx, gitBin, repoDir, "diff", "--cached", "--name-only", "--no-renames", "-z")
		if err != nil {
			return nil, err
		}
		changed := cleanRelFiles(splitNul(filesBytes))
		hashes := hashIndexFiles(ctx, gitBin, repoDir, changed)
		dh := sha256HexBytes(diffBytes)
		return &DeliveryTarget{
			Action:            act,
			Branch:            br,
			DiffHash:          dh,
			TargetRef:         BuildGateTargetRef(act, "", br, "", "", dh),
			ChangedFiles:      changed,
			ChangedFileHashes: hashes,
		}, nil

	case "git_push":
		if br == "" {
			var err error
			br, err = CurrentBranch(ctx, gitBin, repoDir)
			if err != nil {
				return nil, err
			}
		}
		oid, err := resolveBranchOID(ctx, gitBin, repoDir, br)
		if err != nil {
			return nil, err
		}
		diffBytes, changed, err := diffAgainstRefOrEmpty(ctx, gitBin, repoDir, rem+"/"+br, oid, false)
		if err != nil {
			return nil, err
		}
		hashes := hashCommitFiles(ctx, gitBin, repoDir, oid, changed)
		dh := sha256HexBytes(diffBytes)
		return &DeliveryTarget{
			Action:            act,
			Remote:            rem,
			Branch:            br,
			CommitOID:         oid,
			DiffHash:          dh,
			TargetRef:         BuildGateTargetRef(act, rem, br, "", oid, dh),
			ChangedFiles:      changed,
			ChangedFileHashes: hashes,
		}, nil

	case "git_pr":
		if br == "" {
			var err error
			br, err = CurrentBranch(ctx, gitBin, repoDir)
			if err != nil {
				return nil, err
			}
		}
		if base == "" {
			base = "main"
		}
		oid, err := resolveBranchOID(ctx, gitBin, repoDir, br)
		if err != nil {
			return nil, err
		}
		if br == base {
			return nil, errors.New("gitws: PR 源分支和目标分支相同")
		}
		refs, err := RunGit(ctx, gitBin, repoDir, "ls-remote", "--refs", "--", rem, "refs/heads/"+br, "refs/heads/"+base)
		if err != nil {
			return nil, err
		}
		lines := strings.Split(strings.TrimSpace(string(refs)), "\n")
		if !slices.Contains(lines, oid+"\trefs/heads/"+br) {
			return nil, fmt.Errorf("%w: 请先推送源分支 %s", ErrTargetChanged, br)
		}
		rawBase, err := RunGit(ctx, gitBin, repoDir, "rev-parse", "--verify", "refs/remotes/"+rem+"/"+base)
		if err != nil {
			return nil, fmt.Errorf("gitws: 请先执行 Fetch 获取目标分支: %w", err)
		}
		baseOID := strings.TrimSpace(string(rawBase))
		if !slices.Contains(lines, baseOID+"\trefs/heads/"+base) {
			return nil, fmt.Errorf("%w: 请执行 Fetch 更新目标分支 %s", ErrTargetChanged, base)
		}
		diffBytes, changed, err := diffAgainstRefOrEmpty(ctx, gitBin, repoDir, baseOID, oid, true)
		if err != nil {
			return nil, err
		}
		hashes := hashCommitFiles(ctx, gitBin, repoDir, oid, changed)
		dh := sha256HexBytes(append([]byte(baseOID+"\n"), diffBytes...))
		return &DeliveryTarget{
			Action:            act,
			Remote:            rem,
			Branch:            br,
			BaseBranch:        base,
			CommitOID:         oid,
			DiffHash:          dh,
			TargetRef:         BuildGateTargetRef(act, rem, br, base, oid, dh),
			ChangedFiles:      changed,
			ChangedFileHashes: hashes,
		}, nil

	default:
		return nil, fmt.Errorf("gitws: unsupported gate action %q", action)
	}
}

// Stage 显式暂存指定相对路径文件。
func Stage(ctx context.Context, gitBin, repoDir string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("gitws: stage paths are required")
	}
	args := append([]string{"add", "--"}, paths...)
	_, err := RunGit(ctx, gitBin, repoDir, args...)
	return err
}

// Unstage 取消暂存指定相对路径文件（不动工作区文件内容）。
func Unstage(ctx context.Context, gitBin, repoDir string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("gitws: unstage paths are required")
	}
	args := append([]string{"reset", "HEAD", "--"}, paths...)
	_, err := RunGit(ctx, gitBin, repoDir, args...)
	return err
}

// Commit 仅在门禁放行且人工署名后执行提交，并写入 approvals(action='git_commit')。
// 若仓库本地未配置 user.name/email，则显式使用操作者署名提交，不依赖被隔离的全局 gitconfig。
func Commit(ctx context.Context, db *store.DB, req CommitRequest) (*GateDecision, string, error) {
	actor := strings.TrimSpace(req.Actor)
	message := strings.TrimSpace(req.Message)
	if message == "" || actor == "" {
		return nil, "", errors.New("gitws: commit message and actor are required")
	}
	target, err := InspectDeliveryTarget(ctx, req.GitBin, req.RepoDir, "git_commit", "", req.ExpectedBranch, "")
	if err != nil {
		return nil, "", err
	}
	if req.ExpectedDiffHash != "" && target.DiffHash != req.ExpectedDiffHash {
		return nil, "", fmt.Errorf("%w: staged diff changed", ErrTargetChanged)
	}
	decision, err := EvaluateAndConsumeGate(ctx, db, GateRequest{
		ProjectID:         req.ProjectID,
		Action:            "git_commit",
		Branch:            target.Branch,
		DiffHash:          target.DiffHash,
		ChangedFiles:      target.ChangedFiles,
		ChangedFileHashes: target.ChangedFileHashes,
		HighRiskFiles:     req.HighRiskFiles,
		ConfirmUncovered:  req.ConfirmUncovered,
		Preset:            req.Preset,
	}, actor)
	if err != nil {
		return nil, "", err
	}
	if !decision.Allowed {
		return decision, "", fmt.Errorf("%w: %s", ErrGateBlocked, decision.TargetRef)
	}
	commitArgs := resolveAuthorCommitArgs(ctx, req.GitBin, req.RepoDir, actor, req.AuthorEmail)
	commitArgs = append(commitArgs, "commit", "-m", message)
	if _, err := RunGit(ctx, req.GitBin, req.RepoDir, commitArgs...); err != nil {
		return decision, "", err
	}
	oidBytes, err := RunGit(ctx, req.GitBin, req.RepoDir, "rev-parse", "HEAD")
	if err != nil {
		return decision, "", err
	}
	oid := strings.TrimSpace(string(oidBytes))
	if err := recordApproval(ctx, db, req.ProjectID, req.TaskID, "git_commit", decision.TargetRef, "approved", actor, message, map[string]string{
		"commit_oid":        oid,
		"diff_hash":         target.DiffHash,
		"waiver_id":         decision.WaivedByApprovalID,
		"confirm_uncovered": fmt.Sprintf("%v", req.ConfirmUncovered),
	}); err != nil {
		return decision, oid, err
	}
	return decision, oid, nil
}

// Fetch 执行只读远端拉取元信息。
func Fetch(ctx context.Context, gitBin, repoDir, remote string) error {
	_, err := RunGit(ctx, gitBin, repoDir, "fetch", cmp.Or(strings.TrimSpace(remote), "origin"))
	return err
}

// Pull 执行快进拉取（--ff-only），防止隐式合并提交。
func Pull(ctx context.Context, gitBin, repoDir, remote, branch string) error {
	args := []string{"pull", "--ff-only", cmp.Or(strings.TrimSpace(remote), "origin")}
	if strings.TrimSpace(branch) != "" {
		args = append(args, strings.TrimSpace(branch))
	}
	_, err := RunGit(ctx, gitBin, repoDir, args...)
	return err
}

// Push 在推送前基于锁定分支提交 refs/heads/<branch> 的真实待推送差异执行门禁与一次性豁免消费，
// 并显式推送 <commitOID>:refs/heads/<branch>，避免检查后切分支造成目标漂移。
func Push(ctx context.Context, db *store.DB, req PushRequest) (*GateDecision, error) {
	actor := strings.TrimSpace(req.Actor)
	branch := strings.TrimSpace(req.Branch)
	if actor == "" || branch == "" {
		return nil, errors.New("gitws: push actor and branch are required")
	}
	remote := cmp.Or(strings.TrimSpace(req.Remote), "origin")
	target, err := InspectDeliveryTarget(ctx, req.GitBin, req.RepoDir, "git_push", remote, branch, "")
	if err != nil {
		return nil, err
	}
	if req.ExpectedCommitOID != "" && target.CommitOID != req.ExpectedCommitOID {
		return nil, fmt.Errorf("%w: branch %s moved from %s to %s", ErrTargetChanged, branch, req.ExpectedCommitOID, target.CommitOID)
	}
	if req.ExpectedDiffHash != "" && target.DiffHash != req.ExpectedDiffHash {
		return nil, fmt.Errorf("%w: outgoing diff changed", ErrTargetChanged)
	}
	decision, err := EvaluateAndConsumeGate(ctx, db, GateRequest{
		ProjectID:         req.ProjectID,
		Action:            "git_push",
		Remote:            remote,
		Branch:            branch,
		CommitOID:         target.CommitOID,
		DiffHash:          target.DiffHash,
		ChangedFiles:      target.ChangedFiles,
		ChangedFileHashes: target.ChangedFileHashes,
		HighRiskFiles:     req.HighRiskFiles,
		ConfirmUncovered:  req.ConfirmUncovered,
		Preset:            req.Preset,
	}, actor)
	if err != nil {
		return nil, err
	}
	if !decision.Allowed {
		return decision, fmt.Errorf("%w: %s", ErrGateBlocked, decision.TargetRef)
	}
	refSpec := target.CommitOID + ":refs/heads/" + branch
	if _, err := RunGit(ctx, req.GitBin, req.RepoDir, "push", remote, refSpec); err != nil {
		return decision, err
	}
	if err := recordApproval(ctx, db, req.ProjectID, req.TaskID, "git_push", decision.TargetRef, "approved", actor, "confirmed push", map[string]string{
		"remote":            remote,
		"branch":            branch,
		"commit_oid":        target.CommitOID,
		"diff_hash":         target.DiffHash,
		"waiver_id":         decision.WaivedByApprovalID,
		"confirm_uncovered": fmt.Sprintf("%v", req.ConfirmUncovered),
	}); err != nil {
		return decision, err
	}
	return decision, nil
}

// EvaluateGate 只读评估门禁决策，不消费任何豁免记录（供预览与 UI 展示）。
func EvaluateGate(ctx context.Context, db *store.DB, req GateRequest) (*GateDecision, error) {
	return evaluateGate(ctx, db, req, "", false)
}

// EvaluateAndConsumeGate 在单写事务内评估门禁，并在命中一次性豁免时立即写入 gate_waive_consumed 记录。
func EvaluateAndConsumeGate(ctx context.Context, db *store.DB, req GateRequest, actor string) (*GateDecision, error) {
	return evaluateGate(ctx, db, req, strings.TrimSpace(actor), true)
}

func evaluateGate(ctx context.Context, db *store.DB, req GateRequest, actor string, consume bool) (*GateDecision, error) {
	if db == nil {
		return nil, errors.New("gitws: db is required")
	}
	action := strings.TrimSpace(req.Action)
	if action != "git_commit" && action != "git_push" && action != "git_pr" {
		return nil, fmt.Errorf("gitws: invalid gate action %q", action)
	}
	project, err := db.GetProject(ctx, req.ProjectID)
	if err != nil {
		return nil, err
	}
	preset := cmp.Or(strings.TrimSpace(req.Preset), project.GatePreset)
	switch preset {
	case "personal", "team", "strict":
	default:
		return nil, fmt.Errorf("gitws: unknown gate preset %q", preset)
	}

	targetRef := BuildGateTargetRef(action, req.Remote, req.Branch, req.BaseBranch, req.CommitOID, req.DiffHash)
	changed := cleanRelFiles(req.ChangedFiles)
	blocking, hasCritical, err := queryScopedConfirmedFindings(ctx, db, req.ProjectID, changed)
	if err != nil {
		return nil, err
	}
	uncovered, err := findUncoveredHighRiskFiles(ctx, db, req.ProjectID, changed, req.ChangedFileHashes, req.HighRiskFiles)
	if err != nil {
		return nil, err
	}

	decision := &GateDecision{
		Allowed:                true,
		Preset:                 preset,
		Action:                 action,
		TargetRef:              targetRef,
		CommitOID:              strings.TrimSpace(req.CommitOID),
		WaiverAllowed:          preset != "strict" && action != "git_commit",
		BlockingOccurrences:    blocking,
		UncoveredHighRiskFiles: uncovered,
		Warnings:               []string{},
	}

	if action == "git_commit" {
		if len(blocking) > 0 {
			switch preset {
			case "personal":
				decision.Warnings = append(decision.Warnings, fmt.Sprintf("风险提示：本次暂存文件存在 %d 项已确认未解决高危/严重漏洞，可继续本地提交但请在推送前修复", len(blocking)))
			case "team":
				decision.Warnings = append(decision.Warnings, fmt.Sprintf("提示核对必要检查：本次暂存文件涉及 %d 项已确认未解决高危/严重漏洞", len(blocking)))
			case "strict":
				decision.RequiresConfirm = true
				decision.Warnings = append(decision.Warnings, fmt.Sprintf("严格模式核对：本次暂存文件涉及 %d 项已确认未解决高危/严重漏洞，推送/PR 将强制拦截", len(blocking)))
			}
		}
		if len(uncovered) > 0 {
			switch preset {
			case "personal":
				decision.Warnings = append(decision.Warnings, fmt.Sprintf("风险提示：高风险文件尚未通过当前版本检查或审计覆盖：%s", strings.Join(uncovered, ", ")))
			case "team":
				decision.RequiresConfirm = true
				decision.Warnings = append(decision.Warnings, fmt.Sprintf("要求确认缺项：高风险文件缺少当前版本检查覆盖：%s", strings.Join(uncovered, ", ")))
			case "strict":
				decision.Allowed = false
				decision.WaiverAllowed = false
				decision.Warnings = append(decision.Warnings, fmt.Sprintf("严格模式拦截：请先为高风险文件补充通过的检查/测试或安全审计：%s", strings.Join(uncovered, ", ")))
			}
		}
		if consume && decision.RequiresConfirm && !req.ConfirmUncovered {
			decision.Allowed = false
		}
		return decision, nil
	}

	// git_push / git_pr：先处理高风险未覆盖，再处理未解决已确认高危/严重漏洞。
	if len(uncovered) > 0 {
		switch preset {
		case "personal":
			decision.RequiresConfirm = true
			decision.Warnings = append(decision.Warnings, fmt.Sprintf("请确认：高风险文件尚未覆盖检查/审计：%s", strings.Join(uncovered, ", ")))
		case "team":
			decision.RequiresConfirm = true
			decision.Warnings = append(decision.Warnings, fmt.Sprintf("要求确认缺项：高风险文件缺少当前版本检查覆盖：%s", strings.Join(uncovered, ", ")))
		case "strict":
			decision.Allowed = false
			decision.WaiverAllowed = false
			decision.Warnings = append(decision.Warnings, fmt.Sprintf("严格模式拦截：高风险变更缺少通过的检查或安全审计，禁止交付：%s", strings.Join(uncovered, ", ")))
			return decision, nil
		}
	}

	if consume && decision.RequiresConfirm && !req.ConfirmUncovered {
		decision.Allowed = false
		return decision, nil
	}
	if len(blocking) == 0 {
		return decision, nil
	}

	if preset != "strict" {
		waiverID, err := findOrConsumeWaiver(ctx, db, req.ProjectID, targetRef, action, req.CommitOID, req.DiffHash, actor, consume)
		if err != nil {
			return nil, err
		}
		if waiverID != "" {
			decision.WaivedByApprovalID = waiverID
			decision.Warnings = append(decision.Warnings, fmt.Sprintf("已由一次性豁免 %s 放行本次 %s（后续再次使用需重新豁免）", waiverID, action))
			return decision, nil
		}
	}

	decision.Allowed = false
	switch preset {
	case "strict":
		decision.WaiverAllowed = false
		decision.Warnings = append(decision.Warnings, "严格交付模式强制拦截未解决的已确认高危/严重漏洞，且禁止豁免")
	case "team":
		if hasCritical {
			decision.Warnings = append(decision.Warnings, "团队协作模式拦截未解决的已确认严重漏洞，按项目策略可登记一次性具名豁免")
		} else {
			decision.Warnings = append(decision.Warnings, "团队协作模式拦截未解决的已确认高危漏洞，按项目策略可登记一次性具名豁免")
		}
	case "personal":
		decision.Warnings = append(decision.Warnings, "个人轻量模式拦截含未解决已确认高危/严重漏洞的推送或 PR，可登记一次性具名豁免")
	}
	return decision, nil
}

// RecordWaiver 写入严格绑定动作/目标/提交编号/差异摘要的一次性具名豁免（绝不修改原漏洞状态）。
func RecordWaiver(ctx context.Context, db *store.DB, req WaiverRequest) (string, error) {
	if db == nil {
		return "", errors.New("gitws: db is required")
	}
	action := strings.TrimSpace(req.Action)
	actor := strings.TrimSpace(req.Actor)
	reason := strings.TrimSpace(req.Reason)
	branch := strings.TrimSpace(req.Branch)
	diffHash := strings.TrimSpace(req.DiffHash)
	if action != "git_commit" && action != "git_push" && action != "git_pr" {
		return "", fmt.Errorf("gitws: invalid waiver action %q", req.Action)
	}
	if actor == "" || reason == "" || branch == "" || diffHash == "" {
		return "", errors.New("gitws: actor, branch, diff_hash and reason are required for waiver")
	}
	if (action == "git_push" || action == "git_pr") && strings.TrimSpace(req.CommitOID) == "" {
		return "", errors.New("gitws: commit_oid is required for push/pr waiver")
	}
	project, err := db.GetProject(ctx, req.ProjectID)
	if err != nil {
		return "", err
	}
	preset := cmp.Or(strings.TrimSpace(req.Preset), project.GatePreset)
	if preset == "strict" {
		return "", ErrWaiverDenied
	}
	targetRef := BuildGateTargetRef(action, req.Remote, branch, req.BaseBranch, req.CommitOID, diffHash)
	id := ulid.Make().String()
	err = db.WriteTx(ctx, func(tx *sql.Tx) error {
		basis, marshalErr := json.Marshal(map[string]string{
			"action":      action,
			"remote":      cmp.Or(strings.TrimSpace(req.Remote), "origin"),
			"branch":      branch,
			"base_branch": strings.TrimSpace(req.BaseBranch),
			"commit_oid":  strings.TrimSpace(req.CommitOID),
			"diff_hash":   diffHash,
			"preset":      preset,
		})
		if marshalErr != nil {
			return marshalErr
		}
		var tid any
		if req.TaskID != "" {
			tid = req.TaskID
		}
		_, execErr := tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, task_id, action, target_ref, decision, actor, reason, basis_json, created_at)
			VALUES (?, ?, ?, 'gate_waive', ?, 'waived', ?, ?, ?, ?)`,
			id, req.ProjectID, tid, targetRef, actor, reason, string(basis), time.Now().UTC().UnixMilli())
		return execErr
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// CurrentBranch 返回当前分支名（兼容尚无任何提交的 unborn 分支与 detached HEAD）。
func CurrentBranch(ctx context.Context, gitBin, repoDir string) (string, error) {
	if out, err := RunGit(ctx, gitBin, repoDir, "symbolic-ref", "--short", "HEAD"); err == nil {
		if b := strings.TrimSpace(string(out)); b != "" {
			return b, nil
		}
	}
	out, err := RunGit(ctx, gitBin, repoDir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func queryScopedConfirmedFindings(ctx context.Context, db *store.DB, projectID string, changedFiles []string) ([]string, bool, error) {
	if len(changedFiles) == 0 {
		return []string{}, false, nil
	}
	placeholders := make([]string, len(changedFiles))
	args := make([]any, 0, len(changedFiles)+1)
	args = append(args, projectID)
	for i, rel := range changedFiles {
		placeholders[i] = "?"
		args = append(args, rel)
	}
	query := `SELECT o.occurrence_id, o.severity
		FROM finding_occurrences o JOIN findings f ON f.finding_id = o.finding_id
		WHERE f.project_id = ?
		AND o.severity IN ('critical','high')
		AND o.disposition IN ('confirmed','fixing','verifying')
		AND o.file_path IN (` + strings.Join(placeholders, ",") + `)
		ORDER BY o.occurrence_id`
	rows, err := db.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("gitws: query scoped confirmed findings: %w", err)
	}
	defer rows.Close()
	blocking := []string{}
	hasCritical := false
	for rows.Next() {
		var occID, sev string
		if err := rows.Scan(&occID, &sev); err != nil {
			return nil, false, err
		}
		blocking = append(blocking, occID)
		if sev == "critical" {
			hasCritical = true
		}
	}
	return blocking, hasCritical, rows.Err()
}

func findUncoveredHighRiskFiles(ctx context.Context, db *store.DB, projectID string, changedFiles []string, fileHashes map[string]string, overrideRisk []string) ([]string, error) {
	if len(changedFiles) == 0 {
		return []string{}, nil
	}
	riskSet := map[string]bool{}
	for _, rel := range overrideRisk {
		riskSet[normalizeGatePath(rel)] = true
	}
	var riskFiles []string
	for _, rel := range changedFiles {
		if riskSet[rel] || isDefaultHighRiskPath(rel) {
			riskFiles = append(riskFiles, rel)
		}
	}
	if len(riskFiles) == 0 {
		return []string{}, nil
	}
	latestRev, err := db.LatestRevision(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return riskFiles, nil
	}
	if err != nil {
		return nil, err
	}
	manifest, err := workspace.ReadManifest(ctx, db, latestRev)
	if err != nil {
		return nil, err
	}
	revDigests := make(map[string]string, len(manifest))
	for _, f := range manifest {
		revDigests[f.Path] = f.SHA256
	}
	// 通过一次局部测试不能证明整个版本已经检查。审计必须完成整个文件。
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT c.key, c.value
		FROM executions e, json_each(e.isolation_json, '$.covered_files') c
		WHERE e.revision_id=? AND e.kind IN ('build','test','lint','semgrep') AND e.status='passed'
		UNION ALL SELECT w.file_path, NULL FROM work_items w JOIN tasks t ON t.task_id=w.task_id
		WHERE t.project_id=? AND t.revision_id=? AND t.kind IN ('audit_change','audit_full','audit_business','audit_recheck')
		AND t.state='completed' AND w.state='completed' AND w.entry_symbol IS NULL`, latestRev.RevisionID, projectID, latestRev.RevisionID)
	if err != nil {
		return nil, fmt.Errorf("gitws: check high-risk coverage: %w", err)
	}
	defer rows.Close()
	covered := make(map[string]bool)
	for rows.Next() {
		var rel string
		var digest sql.NullString
		if err := rows.Scan(&rel, &digest); err != nil {
			return nil, err
		}
		if !digest.Valid || digest.String == revDigests[rel] {
			covered[rel] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var uncovered []string
	for _, rel := range riskFiles {
		targetHash, hasHash := fileHashes[rel]
		revHash, inRev := revDigests[rel]
		if !covered[rel] || !hasHash || !inRev || targetHash != revHash {
			uncovered = append(uncovered, rel)
		}
	}
	if uncovered == nil {
		return []string{}, nil
	}
	return uncovered, nil
}

func findOrConsumeWaiver(ctx context.Context, db *store.DB, projectID, targetRef, action, commitOID, diffHash, actor string, consume bool) (string, error) {
	const findSQL = `SELECT a.approval_id FROM approvals a
		WHERE a.project_id = ? AND a.action = 'gate_waive' AND a.target_ref = ? AND a.decision = 'waived'
		AND NOT EXISTS (
			SELECT 1 FROM approvals c
			WHERE c.project_id = a.project_id AND c.action = 'gate_waive_consumed' AND c.target_ref = a.approval_id
		)
		ORDER BY a.created_at DESC, a.approval_id DESC LIMIT 1`
	if !consume {
		var waiverID string
		err := db.ReadDB().QueryRowContext(ctx, findSQL, projectID, targetRef).Scan(&waiverID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return waiverID, err
	}
	var consumedID string
	err := db.WriteTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, findSQL, projectID, targetRef).Scan(&consumedID)
		if errors.Is(err, sql.ErrNoRows) {
			consumedID = ""
			return nil
		}
		if err != nil {
			return err
		}
		basis, marshalErr := json.Marshal(map[string]string{
			"action":     action,
			"target_ref": targetRef,
			"commit_oid": strings.TrimSpace(commitOID),
			"diff_hash":  strings.TrimSpace(diffHash),
		})
		if marshalErr != nil {
			return marshalErr
		}
		_, execErr := tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, task_id, action, target_ref, decision, actor, reason, basis_json, created_at)
			VALUES (?, ?, NULL, 'gate_waive_consumed', ?, 'approved', ?, 'consumed one-shot waiver', ?, ?)`,
			ulid.Make().String(), projectID, consumedID, cmp.Or(actor, "local-operator"), string(basis), time.Now().UTC().UnixMilli())
		return execErr
	})
	if err != nil {
		return "", err
	}
	return consumedID, nil
}

func resolveAuthorCommitArgs(ctx context.Context, gitBin, repoDir, actor, authorEmail string) []string {
	var args []string
	if name, err := RunGit(ctx, gitBin, repoDir, "config", "--local", "--get", "user.name"); err != nil || strings.TrimSpace(string(name)) == "" {
		args = append(args, "-c", "user.name="+actor)
	}
	if email, err := RunGit(ctx, gitBin, repoDir, "config", "--local", "--get", "user.email"); err != nil || strings.TrimSpace(string(email)) == "" {
		chosen := strings.TrimSpace(authorEmail)
		if chosen == "" {
			chosen = sanitizeEmailLocal(actor) + "@yuanjian.local"
		}
		args = append(args, "-c", "user.email="+chosen)
	}
	args = append(args, "-c", "commit.gpgsign=false")
	return args
}

func sanitizeEmailLocal(actor string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(actor)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "local-operator"
	}
	return b.String()
}

func resolveBranchOID(ctx context.Context, gitBin, repoDir, branch string) (string, error) {
	out, err := RunGit(ctx, gitBin, repoDir, "rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("gitws: resolve branch %q: %w", branch, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func diffAgainstRefOrEmpty(ctx context.Context, gitBin, repoDir, baseRef, commitOID string, threeDot bool) ([]byte, []string, error) {
	if _, err := RunGit(ctx, gitBin, repoDir, "rev-parse", "--verify", baseRef); err == nil {
		sep := ".."
		if threeDot {
			sep = "..."
		}
		rangeSpec := baseRef + sep + commitOID
		diff, err := RunGit(ctx, gitBin, repoDir, "diff", "--no-renames", "--no-ext-diff", "--no-textconv", rangeSpec)
		if err != nil {
			return nil, nil, err
		}
		filesRaw, err := RunGit(ctx, gitBin, repoDir, "diff", "--name-only", "--no-renames", "-z", rangeSpec)
		if err != nil {
			return nil, nil, err
		}
		return diff, cleanRelFiles(splitNul(filesRaw)), nil
	}
	// 远端尚无对比引用时，相对空树计算提交内容与受影响文件。
	diff, err := RunGit(ctx, gitBin, repoDir, "diff", "--no-renames", "--no-ext-diff", "--no-textconv", emptyTreeOID, commitOID)
	if err != nil {
		return nil, nil, err
	}
	filesRaw, err := RunGit(ctx, gitBin, repoDir, "diff", "--name-only", "--no-renames", "-z", emptyTreeOID, commitOID)
	if err != nil {
		return nil, nil, err
	}
	return diff, cleanRelFiles(splitNul(filesRaw)), nil
}

func hashIndexFiles(ctx context.Context, gitBin, repoDir string, files []string) map[string]string {
	out := make(map[string]string, len(files))
	for _, rel := range files {
		if data, err := RunGit(ctx, gitBin, repoDir, "show", ":"+rel); err == nil {
			out[rel] = "sha256:" + sha256HexBytes(data)
		}
	}
	return out
}

func hashCommitFiles(ctx context.Context, gitBin, repoDir, commitOID string, files []string) map[string]string {
	out := make(map[string]string, len(files))
	for _, rel := range files {
		if data, err := RunGit(ctx, gitBin, repoDir, "show", commitOID+":"+rel); err == nil {
			out[rel] = "sha256:" + sha256HexBytes(data)
		}
	}
	return out
}

func cleanRelFiles(raw []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		norm := normalizeGatePath(item)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	slices.Sort(out)
	return out
}

func normalizeGatePath(raw string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if norm == "" || norm == "." {
		return ""
	}
	norm = path.Clean(norm)
	norm = strings.TrimPrefix(norm, "./")
	if norm == "." {
		return ""
	}
	return norm
}

func isDefaultHighRiskPath(rel string) bool {
	return slices.ContainsFunc(defaultHighRiskPatterns, func(re *regexp.Regexp) bool {
		return re.MatchString(rel)
	})
}

func recordApproval(ctx context.Context, db *store.DB, projectID, taskID, action, targetRef, decision, actor, reason string, basis map[string]string) error {
	raw, err := json.Marshal(basis)
	if err != nil {
		return err
	}
	return db.WriteTx(ctx, func(tx *sql.Tx) error {
		var tid any
		if taskID != "" {
			tid = taskID
		}
		_, execErr := tx.ExecContext(ctx, `INSERT INTO approvals
			(approval_id, project_id, task_id, action, target_ref, decision, actor, reason, basis_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ulid.Make().String(), projectID, tid, action, targetRef, decision, actor, reason, string(raw), time.Now().UTC().UnixMilli())
		return execErr
	})
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
