package gitws

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"yuanjian/internal/store"
)

const (
	maxPRResponseBytes = 1 << 20
	prHTTPTimeout      = 30 * time.Second
)

// RemoteRepo 描述从 Git remote URL 解析出的代码托管平台目标。
type RemoteRepo struct {
	Provider   string `json:"provider"` // github | gitlab
	Host       string `json:"host"`
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	APIBaseURL string `json:"api_base_url"`
}

// PRRequest 封装经门禁校验与人工确认后调用托管平台 REST API 创建 PR/MR 的请求。
type PRRequest struct {
	GitBin            string
	RepoDir           string
	Remote            string
	RemoteURL         string // 可选；为空时自动从 git remote get-url 读取
	HeadBranch        string
	BaseBranch        string
	Title             string
	Body              string
	Draft             bool
	Token             string
	ProjectID         string
	TaskID            string
	Actor             string
	Preset            string
	ExpectedCommitOID string
	ExpectedDiffHash  string
	HighRiskFiles     []string
	ConfirmUncovered  bool
	HTTPClient        *http.Client // 可选（测试注入）
}

// PRResult 返回已创建的 PR/MR 标识与关联门禁决策。
type PRResult struct {
	Provider string        `json:"provider"`
	Number   int           `json:"number"`
	URL      string        `json:"url"`
	State    string        `json:"state"`
	Decision *GateDecision `json:"decision"`
}

// ParseRemoteRepo 解析 GitHub / GitLab 的 HTTPS 或 SSH remote URL。
func ParseRemoteRepo(rawURL string) (RemoteRepo, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return RemoteRepo{}, errors.New("gitws: remote url is empty")
	}
	var host, repoPath string
	switch {
	case strings.HasPrefix(u, "git@") && strings.Contains(u, ":"):
		afterAt, _ := strings.CutPrefix(u, "git@")
		h, p, _ := strings.Cut(afterAt, ":")
		host, repoPath = h, p
	case strings.Contains(u, "://"):
		parsed, err := url.Parse(u)
		if err != nil {
			return RemoteRepo{}, fmt.Errorf("gitws: parse remote url: %w", err)
		}
		host = parsed.Host
		repoPath = strings.TrimPrefix(parsed.Path, "/")
	default:
		return RemoteRepo{}, fmt.Errorf("gitws: unsupported remote url format %q", rawURL)
	}
	repoPath = strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git")
	if host == "" || !strings.Contains(repoPath, "/") {
		return RemoteRepo{}, fmt.Errorf("gitws: cannot extract owner/repo from %q", rawURL)
	}
	lastSlash := strings.LastIndexByte(repoPath, '/')
	owner, repo := repoPath[:lastSlash], repoPath[lastSlash+1:]
	if owner == "" || repo == "" {
		return RemoteRepo{}, fmt.Errorf("gitws: invalid owner/repo in %q", rawURL)
	}

	hostNoPort := strings.ToLower(strings.Split(host, ":")[0])
	switch {
	case hostNoPort == "github.com" || strings.Contains(hostNoPort, "github"):
		apiBase := "https://api.github.com"
		if hostNoPort != "github.com" {
			apiBase = "https://" + host + "/api/v3"
		}
		return RemoteRepo{Provider: "github", Host: host, Owner: owner, Repo: repo, APIBaseURL: apiBase}, nil
	case strings.Contains(hostNoPort, "gitlab"):
		return RemoteRepo{Provider: "gitlab", Host: host, Owner: owner, Repo: repo, APIBaseURL: "https://" + host}, nil
	default:
		return RemoteRepo{Provider: "github", Host: host, Owner: owner, Repo: repo, APIBaseURL: "https://" + host + "/api/v3"}, nil
	}
}

// RemoteURL 读取指定 remote 的 URL。
func RemoteURL(ctx context.Context, gitBin, repoDir, remote string) (string, error) {
	out, err := RunGit(ctx, gitBin, repoDir, "remote", "get-url", cmp.Or(strings.TrimSpace(remote), "origin"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// CreatePR 先锁定目标提交与差异、原子校验/消费三档门禁与豁免，再调用托管平台 REST API 创建 PR/MR。
// 只向已绑定的托管平台发送 Token，禁止自动重定向。
func CreatePR(ctx context.Context, db *store.DB, req PRRequest) (*PRResult, error) {
	remoteURL, err := RemoteURL(ctx, req.GitBin, req.RepoDir, req.Remote)
	if err != nil {
		return nil, err
	}
	if req.RemoteURL != "" && req.RemoteURL != remoteURL {
		return nil, ErrTargetChanged
	}
	repo, err := ParseRemoteRepo(remoteURL)
	if err != nil {
		return nil, err
	}
	return createPR(ctx, db, req, repo)
}

func createPR(ctx context.Context, db *store.DB, req PRRequest, repo RemoteRepo) (*PRResult, error) {
	actor := strings.TrimSpace(req.Actor)
	head := strings.TrimSpace(req.HeadBranch)
	base := cmp.Or(strings.TrimSpace(req.BaseBranch), "main")
	title := strings.TrimSpace(req.Title)
	token := strings.TrimSpace(req.Token)
	if actor == "" || head == "" || title == "" {
		return nil, errors.New("gitws: pr actor, head branch and title are required")
	}
	if token == "" {
		return nil, errors.New("gitws: hosting platform token is required to create pull request")
	}
	remote := cmp.Or(strings.TrimSpace(req.Remote), "origin")
	if req.ExpectedCommitOID == "" || req.ExpectedDiffHash == "" {
		return nil, ErrTargetChanged
	}
	apiBase, err := validatePRAPIBase(repo.APIBaseURL)
	if err != nil {
		return nil, err
	}

	target, err := InspectDeliveryTarget(ctx, req.GitBin, req.RepoDir, "git_pr", remote, head, base)
	if err != nil {
		return nil, err
	}
	if target.CommitOID != req.ExpectedCommitOID {
		return nil, fmt.Errorf("%w: head branch %s moved from %s to %s", ErrTargetChanged, head, req.ExpectedCommitOID, target.CommitOID)
	}
	if target.DiffHash != req.ExpectedDiffHash {
		return nil, fmt.Errorf("%w: pull request diff changed", ErrTargetChanged)
	}
	decision, err := EvaluateAndConsumeGate(ctx, db, GateRequest{
		ProjectID:         req.ProjectID,
		Action:            "git_pr",
		Remote:            remote,
		Branch:            head,
		BaseBranch:        base,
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
		return &PRResult{Provider: repo.Provider, Decision: decision}, fmt.Errorf("%w: %s", ErrGateBlocked, decision.TargetRef)
	}

	result, err := postPullRequest(ctx, req.HTTPClient, apiBase, repo, head, base, title, req.Body, req.Draft, token)
	if err != nil {
		return &PRResult{Provider: repo.Provider, Decision: decision}, err
	}
	result.Decision = decision
	if err := recordApproval(ctx, db, req.ProjectID, req.TaskID, "git_pr", decision.TargetRef, "approved", actor, title, map[string]string{
		"provider":          repo.Provider,
		"remote":            remote,
		"head_branch":       head,
		"base_branch":       base,
		"commit_oid":        target.CommitOID,
		"diff_hash":         target.DiffHash,
		"pr_url":            result.URL,
		"pr_number":         fmt.Sprintf("%d", result.Number),
		"waiver_id":         decision.WaivedByApprovalID,
		"confirm_uncovered": fmt.Sprintf("%v", req.ConfirmUncovered),
	}); err != nil {
		return result, err
	}
	return result, nil
}

func validatePRAPIBase(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("gitws: invalid hosting API base URL")
	}
	host := parsed.Hostname()
	isLoopback := host == "localhost"
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		isLoopback = true
	}
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopback) {
		return nil, errors.New("gitws: hosting API base URL must use HTTPS or loopback HTTP")
	}
	return parsed, nil
}

func postPullRequest(ctx context.Context, injected *http.Client, apiBase *url.URL, repo RemoteRepo, head, base, title, body string, draft bool, token string) (*PRResult, error) {
	reqCtx, cancel := context.WithTimeout(ctx, prHTTPTimeout)
	defer cancel()

	var endpoint string
	var payload any
	if repo.Provider == "gitlab" {
		projectPath := url.PathEscape(repo.Owner + "/" + repo.Repo)
		endpoint = strings.TrimRight(apiBase.String(), "/") + "/api/v4/projects/" + projectPath + "/merge_requests"
		payload = map[string]any{
			"source_branch": head,
			"target_branch": base,
			"title":         title,
			"description":   body,
			"draft":         draft,
		}
	} else {
		endpoint = strings.TrimRight(apiBase.String(), "/") + "/repos/" + repo.Owner + "/" + repo.Repo + "/pulls"
		payload = map[string]any{
			"title": title,
			"head":  head,
			"base":  base,
			"body":  body,
			"draft": draft,
		}
	}

	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "Yuanjian/0.1")
	if repo.Provider == "gitlab" {
		httpReq.Header.Set("PRIVATE-TOKEN", token)
	} else {
		httpReq.Header.Set("Accept", "application/vnd.github+json")
		httpReq.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{
		Timeout: prHTTPTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if injected != nil {
		cloned := *injected
		cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &cloned
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitws: send pull request API request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxPRResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("gitws: read pull request API response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBytes))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("gitws: hosting API returned HTTP %d: %s", resp.StatusCode, msg)
	}

	if repo.Provider == "gitlab" {
		var mr struct {
			IID    int    `json:"iid"`
			WebURL string `json:"web_url"`
			State  string `json:"state"`
		}
		if err := json.Unmarshal(respBytes, &mr); err != nil {
			return nil, fmt.Errorf("gitws: decode gitlab merge request response: %w", err)
		}
		return &PRResult{Provider: "gitlab", Number: mr.IID, URL: mr.WebURL, State: mr.State}, nil
	}
	var pr struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
	}
	if err := json.Unmarshal(respBytes, &pr); err != nil {
		return nil, fmt.Errorf("gitws: decode github pull request response: %w", err)
	}
	return &PRResult{Provider: "github", Number: pr.Number, URL: pr.HTMLURL, State: pr.State}, nil
}
