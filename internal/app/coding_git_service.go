package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"yuanjian/internal/gitws"
)

// GitGateStatus 描述当前项目 Git 仓库待提交/待推送/待建 PR 的门禁状态。
type GitGateStatus struct {
	Action     string              `json:"action"`
	Remote     string              `json:"remote"`
	Branch     string              `json:"branch"`
	BaseBranch string              `json:"base_branch,omitempty"`
	CommitOID  string              `json:"commit_oid,omitempty"`
	DiffHash   string              `json:"diff_hash"`
	Changed    []string            `json:"changed_files"`
	Decision   *gitws.GateDecision `json:"decision"`
}

// GitWorkspaceStatus 汇集分支、已暂存/未暂存文件清单与托管平台 PR 配置状态（不含明文 Token）。
type GitWorkspaceStatus struct {
	Branch          string            `json:"branch"`
	Staged          []string          `json:"staged"`
	Unstaged        []string          `json:"unstaged"`
	Remote          string            `json:"remote"`
	Repo            *gitws.RemoteRepo `json:"repo,omitempty"`
	TokenConfigured bool              `json:"token_configured"`
}

// CreatePRInput 描述内置 PR 创建面板提交的创建请求。
type CreatePRInput struct {
	ProjectID         string `json:"project_id"`
	Remote            string `json:"remote"`
	HeadBranch        string `json:"head_branch"`
	BaseBranch        string `json:"base_branch"`
	Title             string `json:"title"`
	Body              string `json:"body"`
	Draft             bool   `json:"draft"`
	Actor             string `json:"actor"`
	ExpectedCommitOID string `json:"expected_commit_oid"`
	ExpectedDiffHash  string `json:"expected_diff_hash"`
	ConfirmUncovered  bool   `json:"confirm_uncovered"`
}

func prTokenKey(host string) string {
	return "git-pr:" + strings.ToLower(strings.TrimSpace(host))
}

func (s *CodingService) GitStatus(ctx context.Context, projectID string) (*GitWorkspaceStatus, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return nil, err
	}
	branch, err := gitws.CurrentBranch(ctx, gitBin, project.RootPath)
	if err != nil {
		return nil, err
	}
	raw, err := gitws.RunGit(ctx, gitBin, project.RootPath, "status", "--porcelain=v1", "-z")
	if err != nil {
		return nil, err
	}
	staged := []string{}
	unstaged := []string{}
	for _, entry := range strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00") {
		if len(entry) < 4 {
			continue
		}
		x, y, rel := entry[0], entry[1], filepath.ToSlash(entry[3:])
		if x != ' ' && x != '?' {
			staged = append(staged, rel)
		}
		if y != ' ' || x == '?' {
			unstaged = append(unstaged, rel)
		}
	}
	out := &GitWorkspaceStatus{Branch: branch, Staged: staged, Unstaged: unstaged, Remote: "origin"}
	if rURL, rErr := gitws.RemoteURL(ctx, gitBin, project.RootPath, "origin"); rErr == nil {
		if repo, pErr := gitws.ParseRemoteRepo(rURL); pErr == nil {
			out.Repo = &repo
			if s.vault != nil {
				if providers, vErr := s.vault.Providers(); vErr == nil {
					out.TokenConfigured = slices.Contains(providers, prTokenKey(repo.Host))
				}
			}
		}
	}
	return out, nil
}

// InspectGitGate 读取当前项目锁定目标分支/提交与差异摘要并按 gate_preset 评估门禁。
func (s *CodingService) InspectGitGate(ctx context.Context, projectID, action string) (*GitGateStatus, error) {
	return s.InspectGitGateTarget(ctx, projectID, action, "origin", "", "")
}

// InspectGitGateTarget 按指定动作、远端、目标分支与基线分支评估门禁（支持 git_commit / git_push / git_pr）。
func (s *CodingService) InspectGitGateTarget(ctx context.Context, projectID, action, remote, branch, baseBranch string) (*GitGateStatus, error) {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return nil, err
	}
	target, err := gitws.InspectDeliveryTarget(ctx, gitBin, project.RootPath, action, remote, branch, baseBranch)
	if err != nil {
		return nil, err
	}
	dec, err := gitws.EvaluateGate(ctx, s.db, gitws.GateRequest{
		ProjectID:         projectID,
		Action:            target.Action,
		Remote:            target.Remote,
		Branch:            target.Branch,
		BaseBranch:        target.BaseBranch,
		CommitOID:         target.CommitOID,
		DiffHash:          target.DiffHash,
		ChangedFiles:      target.ChangedFiles,
		ChangedFileHashes: target.ChangedFileHashes,
	})
	if err != nil {
		return nil, err
	}
	return &GitGateStatus{
		Action:     target.Action,
		Remote:     target.Remote,
		Branch:     target.Branch,
		BaseBranch: target.BaseBranch,
		CommitOID:  target.CommitOID,
		DiffHash:   target.DiffHash,
		Changed:    target.ChangedFiles,
		Decision:   dec,
	}, nil
}

func (s *CodingService) RecordGitWaiver(ctx context.Context, projectID, action, remote, branch, baseBranch, commitOID, diffHash, actor, reason string) (string, error) {
	return gitws.RecordWaiver(ctx, s.db, gitws.WaiverRequest{
		ProjectID:  projectID,
		Action:     action,
		Remote:     remote,
		Branch:     branch,
		BaseBranch: baseBranch,
		CommitOID:  commitOID,
		DiffHash:   diffHash,
		Actor:      actor,
		Reason:     reason,
	})
}

func (s *CodingService) StageGitFiles(ctx context.Context, projectID string, paths []string) error {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return err
	}
	return gitws.Stage(ctx, gitBin, project.RootPath, paths)
}

func (s *CodingService) UnstageGitFiles(ctx context.Context, projectID string, paths []string) error {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return err
	}
	return gitws.Unstage(ctx, gitBin, project.RootPath, paths)
}

func (s *CodingService) FetchGit(ctx context.Context, projectID, remote string) error {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return err
	}
	return gitws.Fetch(ctx, gitBin, project.RootPath, remote)
}

func (s *CodingService) PullGit(ctx context.Context, projectID, remote, branch string) error {
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return err
	}
	return gitws.Pull(ctx, gitBin, project.RootPath, remote, branch)
}

func (s *CodingService) CommitGitLocked(ctx context.Context, projectID, actor, authorEmail, message, expectedBranch, expectedDiffHash string, confirmUncovered bool) (string, error) {
	if expectedBranch == "" || expectedDiffHash == "" {
		return "", gitws.ErrTargetChanged
	}
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return "", err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return "", err
	}
	_, oid, err := gitws.Commit(ctx, s.db, gitws.CommitRequest{
		GitBin: gitBin, RepoDir: project.RootPath, ProjectID: projectID,
		Actor: actor, AuthorEmail: authorEmail, Message: message,
		ExpectedBranch: expectedBranch, ExpectedDiffHash: expectedDiffHash, ConfirmUncovered: confirmUncovered,
	})
	return oid, err
}

func (s *CodingService) PushGitLocked(ctx context.Context, projectID, remote, branch, actor, expectedCommitOID, expectedDiffHash string, confirmUncovered bool) (*gitws.GateDecision, error) {
	if branch == "" || expectedCommitOID == "" || expectedDiffHash == "" {
		return nil, gitws.ErrTargetChanged
	}
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return nil, err
	}
	return gitws.Push(ctx, s.db, gitws.PushRequest{
		GitBin: gitBin, RepoDir: project.RootPath, Remote: remote, Branch: branch,
		ProjectID: projectID, Actor: actor,
		ExpectedCommitOID: expectedCommitOID, ExpectedDiffHash: expectedDiffHash, ConfirmUncovered: confirmUncovered,
	})
}

func (s *CodingService) SaveGitPRToken(host, token string) error {
	if s.vault == nil {
		return errors.New("app: secret vault is unavailable")
	}
	h := strings.TrimSpace(host)
	t := strings.TrimSpace(token)
	if h == "" || t == "" {
		return errors.New("app: hosting host and token are required")
	}
	return s.vault.Set(prTokenKey(h), t)
}

func (s *CodingService) DeleteGitPRToken(host string) error {
	if s.vault == nil {
		return errors.New("app: secret vault is unavailable")
	}
	return s.vault.Delete(prTokenKey(host))
}

func (s *CodingService) CreateGitPR(ctx context.Context, input CreatePRInput) (*gitws.PRResult, error) {
	if s.vault == nil {
		return nil, errors.New("app: secret vault is unavailable")
	}
	project, err := s.db.GetProject(ctx, input.ProjectID)
	if err != nil {
		return nil, err
	}
	gitBin, err := gitws.ResolveGitBin()
	if err != nil {
		return nil, err
	}
	remote := strings.TrimSpace(input.Remote)
	if remote == "" {
		remote = "origin"
	}
	rURL, err := gitws.RemoteURL(ctx, gitBin, project.RootPath, remote)
	if err != nil {
		return nil, err
	}
	repo, err := gitws.ParseRemoteRepo(rURL)
	if err != nil {
		return nil, err
	}
	token, err := s.vault.Get(prTokenKey(repo.Host))
	if err != nil {
		return nil, fmt.Errorf("app: configure PR token for %s first: %w", repo.Host, err)
	}
	return gitws.CreatePR(ctx, s.db, gitws.PRRequest{
		GitBin:            gitBin,
		RepoDir:           project.RootPath,
		Remote:            remote,
		RemoteURL:         rURL,
		HeadBranch:        input.HeadBranch,
		BaseBranch:        input.BaseBranch,
		Title:             input.Title,
		Body:              input.Body,
		Draft:             input.Draft,
		Token:             token,
		ProjectID:         input.ProjectID,
		Actor:             input.Actor,
		ExpectedCommitOID: input.ExpectedCommitOID,
		ExpectedDiffHash:  input.ExpectedDiffHash,
		ConfirmUncovered:  input.ConfirmUncovered,
	})
}

func (s *CodingService) UpdateGatePreset(ctx context.Context, projectID, preset string) error {
	if preset != "personal" && preset != "team" && preset != "strict" {
		return errors.New("app: gate preset must be personal, team, or strict")
	}
	project, err := s.db.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	project.GatePreset = preset
	return s.db.WriteTx(ctx, func(tx *sql.Tx) error { return s.db.UpdateProject(ctx, tx, project) })
}
