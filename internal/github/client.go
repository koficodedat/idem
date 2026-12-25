// Package github is the small slice of the GitHub REST API idem uses, over net/http.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Client calls the GitHub REST API.
type Client struct {
	Token   string
	BaseURL string // default https://api.github.com
	HTTP    *http.Client
	// Retries is how many times a request is tried on a network error or a 5xx (default 3).
	Retries int
	backoff time.Duration
}

// Token returns a GitHub token: GH_TOKEN, else `gh auth token` (design §7.1). GITHUB_TOKEN is deliberately not
// read: a stale one in a developer's shell would silently win over their gh login.
func Token() (string, error) { return TokenContext(context.Background()) }

// TokenContext is Token with the `gh auth token` fallback bounded by ctx.
func TokenContext(ctx context.Context) (string, error) {
	if v := strings.TrimSpace(os.Getenv("GH_TOKEN")); v != "" {
		return v, nil
	}
	cmd := exec.CommandContext(ctx, "gh", "auth", "token")
	for _, kv := range os.Environ() { // gh itself prefers GITHUB_TOKEN when set; we want the stored login
		if !strings.HasPrefix(kv, "GITHUB_TOKEN=") && !strings.HasPrefix(kv, "GH_ENTERPRISE_TOKEN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return "", errors.New("no GitHub token: set GH_TOKEN or run `gh auth login`")
	}
	return strings.TrimSpace(string(out)), nil
}

// APIBaseFromEnv is IDEM_GITHUB_API, the API endpoint to use instead of api.github.com (tests, or GitHub Enterprise
// Server's /api/v3), or "" when it is not set. The token is sent with every request, so the endpoint must be https;
// http is allowed only for this machine.
func APIBaseFromEnv() (string, error) {
	base := os.Getenv("IDEM_GITHUB_API")
	if base == "" {
		return "", nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("IDEM_GITHUB_API %q is not a URL", base)
	}
	loopback := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return "", fmt.Errorf("IDEM_GITHUB_API must use https (http only for localhost): the token is sent with every request")
	}
	return base, nil
}

// StatusError is a non-2xx response.
type StatusError struct {
	Code    int
	Method  string
	Path    string
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("GitHub %s %s: %d %s", e.Method, e.Path, e.Code, e.Message)
}

// IsNotFound reports a 404 (or a 422 "No commit found" for an unknown sha).
func IsNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && (se.Code == 404 || (se.Code == 422 && strings.Contains(se.Message, "No commit found")))
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	base := c.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	tries := c.Retries
	if tries <= 0 {
		tries = 3
	}
	backoff := c.backoff
	if backoff == 0 {
		backoff = time.Second
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	var last error
	for attempt := 1; attempt <= tries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "idem")
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := hc.Do(req)
		if err != nil {
			last = err
		} else {
			data, rerr := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
			resp.Body.Close()
			switch {
			case rerr != nil && resp.StatusCode < 400:
				last = fmt.Errorf("GitHub %s %s: reading the response: %w", method, path, rerr) // retried
			case resp.StatusCode >= 200 && resp.StatusCode < 300:
				if out == nil || len(data) == 0 {
					return nil
				}
				return json.Unmarshal(data, out)
			case resp.StatusCode >= 500:
				last = &StatusError{resp.StatusCode, method, path, message(data)}
			default:
				return &StatusError{resp.StatusCode, method, path, message(data)}
			}
		}
		if attempt < tries {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff * time.Duration(attempt)):
			}
		}
	}
	return last
}

func message(data []byte) string {
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &m) == nil && m.Message != "" {
		return m.Message
	}
	s := strings.TrimSpace(string(data))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// Status is a commit status.
type Status struct {
	ID          int64     `json:"id"`
	Context     string    `json:"context"`
	State       string    `json:"state"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	Creator     *struct {
		Login string `json:"login"`
	} `json:"creator"`
}

// CreatorLogin is the login that posted the status, or "".
func (s Status) CreatorLogin() string {
	if s.Creator == nil {
		return ""
	}
	return s.Creator.Login
}

// PostedBy reports whether the status was posted by one of logins. GitHub logins are case-insensitive.
func (s Status) PostedBy(logins []string) bool {
	login := s.CreatorLogin()
	if login == "" {
		return false
	}
	for _, l := range logins {
		if strings.EqualFold(l, login) {
			return true
		}
	}
	return false
}

// Login is the login the token belongs to.
func (c *Client) Login(ctx context.Context) (string, error) {
	var out struct {
		Login string `json:"login"`
	}
	if err := c.do(ctx, http.MethodGet, "/user", nil, &out); err != nil {
		return "", err
	}
	return out.Login, nil
}

func repoPath(owner, repo string) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}

var objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// checkSha keeps anything but a full commit id out of request paths.
func checkSha(sha string) error {
	if !objectID.MatchString(sha) {
		return fmt.Errorf("not a full commit sha: %q", sha)
	}
	return nil
}

// PostStatus creates a commit status.
func (c *Client) PostStatus(ctx context.Context, owner, repo, sha, state, description, statusContext string) error {
	_, err := c.PostStatusURL(ctx, owner, repo, sha, state, description, statusContext, "")
	return err
}

// PostStatusURL creates a commit status that links to targetURL; an empty targetURL sends none. It returns the
// created status's id.
func (c *Client) PostStatusURL(ctx context.Context, owner, repo, sha, state, description, statusContext, targetURL string) (int64, error) {
	if err := checkSha(sha); err != nil {
		return 0, err
	}
	body := map[string]string{"state": state, "description": description, "context": statusContext}
	if targetURL != "" {
		body["target_url"] = targetURL
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, repoPath(owner, repo)+"/statuses/"+sha, body, &created); err != nil {
		return 0, err
	}
	return created.ID, nil
}

// StatusListLimit is how many statuses Statuses returns at most. A list this long may be cut: older statuses of any
// context can be missing.
const StatusListLimit = 1000

// Statuses lists the statuses on a commit, all contexts, newest first, following pages (up to StatusListLimit).
func (c *Client) Statuses(ctx context.Context, owner, repo, sha string) ([]Status, error) {
	if err := checkSha(sha); err != nil {
		return nil, err
	}
	var all []Status
	for page := 1; page <= StatusListLimit/100; page++ {
		var batch []Status
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/commits/%s/statuses?per_page=100&page=%d", repoPath(owner, repo), sha, page), nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	return all, nil
}

// CommitTree returns a commit's tree sha.
func (c *Client) CommitTree(ctx context.Context, owner, repo, sha string) (string, error) {
	if err := checkSha(sha); err != nil {
		return "", err
	}
	var out struct {
		Tree struct {
			Sha string `json:"sha"`
		} `json:"tree"`
	}
	if err := c.do(ctx, http.MethodGet, repoPath(owner, repo)+"/git/commits/"+sha, nil, &out); err != nil {
		return "", err
	}
	return out.Tree.Sha, nil
}

// Pull is the part of a pull request idem reads.
type Pull struct {
	Number         int        `json:"number"`
	MergedAt       *time.Time `json:"merged_at"`
	MergeCommitSha string     `json:"merge_commit_sha"`
	State          string     `json:"state"` // "open" or "closed"
	Head           struct {
		Sha string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

// PullsForCommit lists pull requests associated with a commit.
func (c *Client) PullsForCommit(ctx context.Context, owner, repo, sha string) ([]Pull, error) {
	if err := checkSha(sha); err != nil {
		return nil, err
	}
	var out []Pull
	err := c.do(ctx, http.MethodGet, repoPath(owner, repo)+"/commits/"+sha+"/pulls?per_page=100", nil, &out)
	return out, err
}

// Pull returns one pull request.
func (c *Client) Pull(ctx context.Context, owner, repo string, number int) (Pull, error) {
	var out Pull
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repoPath(owner, repo), number), nil, &out)
	return out, err
}

// Comment is a comment on an issue or pull request: its id, its text as it is now and its author's login ("" for a
// deleted account).
type Comment struct {
	ID          int64
	Body, Login string
}

// CreateIssueComment adds a comment to an issue or pull request and returns its id.
func (c *Client) CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", repoPath(owner, repo), number), map[string]string{"body": body}, &out)
	return out.ID, err
}

// UpdateIssueComment replaces the text of one comment.
func (c *Client) UpdateIssueComment(ctx context.Context, owner, repo string, id int64, body string) error {
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", repoPath(owner, repo), id), map[string]string{"body": body}, nil)
}

// IssueComments lists every comment on an issue or pull request, oldest first, following pages (up to 1,000).
func (c *Client) IssueComments(ctx context.Context, owner, repo string, number int) ([]Comment, error) {
	var all []Comment
	for page := 1; page <= 10; page++ {
		var batch []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
			User *struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		path := fmt.Sprintf("%s/issues/%d/comments?per_page=100&page=%d", repoPath(owner, repo), number, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		for _, b := range batch {
			cm := Comment{ID: b.ID, Body: b.Body}
			if b.User != nil {
				cm.Login = b.User.Login
			}
			all = append(all, cm)
		}
		if len(batch) < 100 {
			break
		}
	}
	return all, nil
}

// Run is a workflow run.
type Run struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Path       string `json:"path"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// Active reports a run that has not concluded: queued, waiting for approval or a runner, or in progress.
func (r Run) Active() bool {
	switch r.Status {
	case "queued", "in_progress", "waiting", "requested", "pending":
		return true
	}
	return false
}

// RunsForCommit lists workflow runs whose head is sha, following pages (the endpoint returns at most 1,000).
func (c *Client) RunsForCommit(ctx context.Context, owner, repo, sha string) ([]Run, error) {
	if err := checkSha(sha); err != nil {
		return nil, err
	}
	var all []Run
	for page := 1; page <= 10; page++ {
		var out struct {
			Total int   `json:"total_count"`
			Runs  []Run `json:"workflow_runs"`
		}
		path := fmt.Sprintf("%s/actions/runs?per_page=100&page=%d&head_sha=%s", repoPath(owner, repo), page, url.QueryEscape(sha))
		if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runs...)
		if len(out.Runs) < 100 || len(all) >= out.Total {
			break
		}
	}
	return all, nil
}

// RerunFailed reruns a run's failed jobs.
func (c *Client) RerunFailed(ctx context.Context, owner, repo string, runID int64) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("%s/actions/runs/%d/rerun-failed-jobs", repoPath(owner, repo), runID), nil, nil)
}

// OwnerType is "User" or "Organization" for the repo's owner.
func (c *Client) OwnerType(ctx context.Context, owner, repo string) (string, error) {
	var out struct {
		Owner struct {
			Type string `json:"type"`
		} `json:"owner"`
	}
	err := c.do(ctx, http.MethodGet, repoPath(owner, repo), nil, &out)
	return out.Owner.Type, err
}

// SelectRerun picks the runs a repair reruns by itself: failed pull_request and pull_request_target runs of the
// workflow that holds the verify step (workflowPath, e.g. ".github/workflows/ci.yml"), and nothing else (design
// §7.2). A rerun re-executes the workflow file from the same ref as the first run, so a pull_request_target rerun
// still runs the base branch's definition, not the PR's. A failed push run of that workflow is returned
// separately: rerunning it may deploy, which stays the owner's call (runs.ts).
func SelectRerun(runs []Run, workflowPath string) (rerun, pushOnly []Run) {
	for _, r := range runs {
		if r.Conclusion != "failure" || r.Path != workflowPath {
			continue
		}
		switch r.Event {
		case "pull_request", "pull_request_target":
			rerun = append(rerun, r)
		case "push":
			pushOnly = append(pushOnly, r)
		}
	}
	return rerun, pushOnly
}

// TagCommit resolves a tag of a public repository to its commit sha (no token needed; annotated tags followed).
func TagCommit(ctx context.Context, owner, repo, tag string) (string, error) {
	c := &Client{}
	var ref struct {
		Object struct {
			Sha  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	if err := c.do(ctx, http.MethodGet, repoPath(owner, repo)+"/git/ref/tags/"+url.PathEscape(tag), nil, &ref); err != nil {
		return "", err
	}
	if ref.Object.Type == "tag" {
		var t struct {
			Object struct {
				Sha string `json:"sha"`
			} `json:"object"`
		}
		if err := c.do(ctx, http.MethodGet, repoPath(owner, repo)+"/git/tags/"+ref.Object.Sha, nil, &t); err != nil {
			return "", err
		}
		return t.Object.Sha, nil
	}
	return ref.Object.Sha, nil
}
