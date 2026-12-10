package accept

import (
	"context"
	"path/filepath"
	"strings"

	idemgit "github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/hub/api"
)

// Git finds the facts about a submission in the repo itself. The client names only a path and a sha; the common
// dir, the tree, the display name and the GitHub remotes are read here (plan 9).
type Git struct {
	// AllowUnregistered skips the check that the repo ran `idem hub add`. Tests use it; the hub does not.
	AllowUnregistered bool
}

// openRepo opens the checkout and returns the repo plus its main checkout dir.
func openRepo(path string) (*idemgit.Repo, error) {
	if !filepath.IsAbs(path) {
		return nil, api.Refuse("the repo path must be absolute, got %q", path)
	}
	r, err := idemgit.Open(path)
	if err != nil {
		return nil, api.Refuse("%s is not a git checkout", path)
	}
	return r, nil
}

// CommonDir is the git common dir of the checkout at path: the identity of a repo across its worktrees.
func (Git) CommonDir(_ context.Context, path string) (string, error) {
	r, err := openRepo(path)
	if err != nil {
		return "", err
	}
	return r.CommonDir, nil
}

// registered reports whether the repo's own config sets idem.hub=true. Global and system config do not count: one
// stray setting there must not register every repo on the machine.
func registered(r *idemgit.Repo) bool {
	v, err := r.Run("config", "--file", filepath.Join(r.CommonDir, "config"), "--get", "idem.hub")
	return err == nil && strings.EqualFold(v, "true")
}

// Resolve turns a request into a run with the repo facts filled in. It refuses, with an *api.Refusal, a repo that is
// not a checkout, is not registered, or does not have the commit.
func (g Git) Resolve(ctx context.Context, req api.SubmitRequest) (api.Run, error) {
	r, err := openRepo(req.RepoPath)
	if err != nil {
		return api.Run{}, err
	}
	if !g.AllowUnregistered && !registered(r) {
		return api.Run{}, api.Refuse("this repo is not registered with the hub; run `idem hub add` in it")
	}
	sha := strings.ToLower(req.Sha)
	if _, err := r.RunContext(ctx, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return api.Run{}, api.Refuse("commit %s is not in this repository", sha)
	}
	tree, err := r.RunContext(ctx, "rev-parse", sha+"^{tree}")
	if err != nil {
		return api.Run{}, err
	}
	return api.Run{
		Repo: api.RepoRef{
			CommonDir: r.CommonDir, MainDir: mainDir(r), Name: filepath.Base(mainDir(r)), GitHub: githubRemotes(r, req.Remotes),
		},
		Sha: sha, Tree: tree, Ref: req.Ref, Remotes: req.Remotes, Ranges: req.Ranges,
		Class: req.Class, DefaultBranch: req.DefaultBranch,
		Source: api.Source{Kind: api.SourceLocalRepo, Path: r.CommonDir, Sha: sha},
	}, nil
}

// mainDir is the main checkout: the parent of a common dir named .git, else the checkout the client named.
func mainDir(r *idemgit.Repo) string {
	if filepath.Base(r.CommonDir) == ".git" {
		return filepath.Dir(r.CommonDir)
	}
	return r.Dir
}

func githubRemotes(r *idemgit.Repo, remotes []string) []api.GitHubRemote {
	var out []api.GitHubRemote
	for _, name := range remotes {
		if owner, repo, ok := r.RemoteRepo(name); ok {
			out = append(out, api.GitHubRemote{Remote: name, Owner: owner, Name: repo})
		}
	}
	return out
}
