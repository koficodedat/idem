package client

import (
	"context"
	"net/url"

	"github.com/koficodedat/idem/internal/hub/api"
)

// Submit hands a commit to the hub. It returns once the run is on disk.
func (c *Client) Submit(ctx context.Context, req api.SubmitRequest) (api.SubmitResponse, error) {
	var out api.SubmitResponse
	err := c.call(ctx, "POST", "/v1/runs", req, &out)
	return out, err
}

// Get returns one run.
func (c *Client) Get(ctx context.Context, id string) (api.Run, error) {
	var out api.Run
	err := c.call(ctx, "GET", "/v1/runs/"+url.PathEscape(id), nil, &out)
	return out, err
}

// List returns the runs of a repo (a checkout path; empty for all repos) whose sha starts with sha (empty for all).
func (c *Client) List(ctx context.Context, repo, sha string) ([]api.Run, error) {
	q := url.Values{}
	if repo != "" {
		q.Set("repo", repo)
	}
	if sha != "" {
		q.Set("sha", sha)
	}
	path := "/v1/runs"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out []api.Run
	err := c.call(ctx, "GET", path, nil, &out)
	return out, err
}

// Cancel ends a run at the owner's request and returns it.
func (c *Client) Cancel(ctx context.Context, id string) (api.Run, error) {
	var out api.Run
	err := c.call(ctx, "POST", "/v1/runs/"+url.PathEscape(id)+"/cancel", nil, &out)
	return out, err
}

// Queue returns the running and waiting runs.
func (c *Client) Queue(ctx context.Context) (api.Queue, error) {
	var out api.Queue
	err := c.call(ctx, "GET", "/v1/queue", nil, &out)
	return out, err
}

// Health returns the hub's counters.
func (c *Client) Health(ctx context.Context) (api.Health, error) {
	var out api.Health
	err := c.call(ctx, "GET", "/v1/health", nil, &out)
	return out, err
}

// Landed tells the hub the push of sha reached GitHub, so its waiting statuses may go.
func (c *Client) Landed(ctx context.Context, sha string) error {
	return c.LandedOn(ctx, "", sha)
}

// LandedOn is Landed that also names the remote whose tracking ref moved.
func (c *Client) LandedOn(ctx context.Context, remote, sha string) error {
	return c.call(ctx, "POST", "/v1/landed", api.LandedRequest{Sha: sha, Remote: remote}, nil)
}

// BranchDeleted tells the hub a branch was deleted from the repo at repoPath.
func (c *Client) BranchDeleted(ctx context.Context, repoPath, ref string) error {
	return c.call(ctx, "POST", "/v1/branch-deleted", api.BranchDeletedRequest{RepoPath: repoPath, Ref: ref}, nil)
}
