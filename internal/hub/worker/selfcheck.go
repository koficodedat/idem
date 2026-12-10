package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
)

// DefaultMinFree is the free space under which the state and git volumes are a warning, and under which the engine
// stops starting runs (hub.yml min-free-gib).
const DefaultMinFree = core.DefaultMinFree

// SelfCheckOptions say what to look at. The zero value checks this machine's state directory.
type SelfCheckOptions struct {
	StateDir string   // default app.StateDir()
	GitDirs  []string // the git dirs of the repos the hub serves: their volumes are checked for room
	MinFree  uint64   // bytes; default DefaultMinFree
}

func (o SelfCheckOptions) minFree() uint64 {
	if o.MinFree > 0 {
		return o.MinFree
	}
	return DefaultMinFree
}

// SelfCheck is what the hub reports in hello about the environment it runs in, which under launchd is not the shell's
// (hub plan section 12.4, risk 2): the programs it needs are on its PATH, Docker answers and is the Docker a shell
// uses, a GitHub token can be read, and the state and git volumes have room. A check that fails says what to fix. The
// token itself is never in a detail.
func SelfCheck(ctx context.Context, o SelfCheckOptions) []api.Check {
	if o.StateDir == "" {
		o.StateDir = app.StateDir()
	}
	checks := []api.Check{pathCheck()}
	checks = append(checks, dockerChecks(ctx)...)
	checks = append(checks, tokenCheck(ctx))
	checks = append(checks, diskCheck("disk-state", []string{o.StateDir}, o.minFree()))
	if len(o.GitDirs) > 0 {
		checks = append(checks, diskCheck("disk-git", o.GitDirs, o.minFree()))
	}
	return checks
}

// pathCheck finds the programs the hub starts. Under launchd PATH is /usr/bin:/bin:/usr/sbin:/sbin until the plist
// says more.
func pathCheck() api.Check {
	var missing, found []string
	for _, name := range []string{"docker", "gh", "git"} {
		if p, err := exec.LookPath(name); err != nil {
			missing = append(missing, name)
		} else {
			found = append(found, p)
		}
	}
	if len(missing) > 0 {
		return api.Check{Name: "path", Detail: fmt.Sprintf("%s not found in PATH=%s", strings.Join(missing, ", "), os.Getenv("PATH"))}
	}
	return api.Check{Name: "path", OK: true, Detail: strings.Join(found, ", ")}
}

func dockerChecks(ctx context.Context) []api.Check {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	d := &docker.CLI{}
	platform, err := d.ServerPlatform(ctx)
	if err != nil {
		return []api.Check{{Name: "docker", Detail: err.Error()}}
	}
	return []api.Check{{Name: "docker", OK: true, Detail: platform}, contextCheck(ctx, d)}
}

// contextCheck compares the context the hub's docker uses with the one a shell starts with: the current context in the
// docker config. An image pulled or a volume made in the shell's Docker is not there for the hub's, when they differ.
func contextCheck(ctx context.Context, d *docker.CLI) api.Check {
	mine, err := d.Context(ctx)
	if err != nil {
		return api.Check{Name: "docker-context", Detail: err.Error()}
	}
	theirs := shellContext()
	if mine != theirs {
		return api.Check{Name: "docker-context", Detail: fmt.Sprintf("the hub uses docker context %q, a shell uses %q (is DOCKER_CONTEXT set for the hub?)", mine, theirs)}
	}
	detail := mine
	if os.Getenv("DOCKER_HOST") != "" {
		detail += " (DOCKER_HOST is set for the hub and decides the endpoint)"
	}
	return api.Check{Name: "docker-context", OK: true, Detail: detail}
}

// shellContext is the docker context a shell with no DOCKER_CONTEXT starts with: the config's current one, else the
// default.
func shellContext() string {
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".docker")
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return "default"
	}
	var c struct {
		CurrentContext string `json:"currentContext"`
	}
	if json.Unmarshal(b, &c) != nil || c.CurrentContext == "" {
		return "default"
	}
	return c.CurrentContext
}

// tokenCheck reads a token the way a post does and throws it away.
func tokenCheck(ctx context.Context) api.Check {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := github.TokenContext(ctx); err != nil {
		return api.Check{Name: "github-token", Detail: err.Error()}
	}
	source := "gh auth token"
	if strings.TrimSpace(os.Getenv("GH_TOKEN")) != "" {
		source = "GH_TOKEN"
	}
	return api.Check{Name: "github-token", OK: true, Detail: "readable from " + source}
}

// diskCheck looks at the volume of each directory and reports the one with the least room.
func diskCheck(name string, dirs []string, minFree uint64) api.Check {
	var low uint64
	var where string
	for _, d := range dirs {
		free, at, err := freeSpace(d)
		if err != nil {
			return api.Check{Name: name, Detail: err.Error()}
		}
		if where == "" || free < low {
			low, where = free, at
		}
	}
	detail := fmt.Sprintf("%.1f GiB free on %s", float64(low)/(1<<30), where)
	if low < minFree {
		return api.Check{Name: name, Detail: fmt.Sprintf("%s: under %.1f GiB", detail, float64(minFree)/(1<<30))}
	}
	return api.Check{Name: name, OK: true, Detail: detail}
}

// freeSpace is the room available to this user on dir's volume. A directory that is not there yet is judged by the
// nearest parent that is.
func freeSpace(dir string) (free uint64, at string, err error) {
	for at = dir; ; at = filepath.Dir(at) {
		var st syscall.Statfs_t
		if err = syscall.Statfs(at, &st); err == nil {
			return uint64(st.Bavail) * uint64(st.Bsize), at, nil
		}
		if parent := filepath.Dir(at); parent == at {
			return 0, dir, fmt.Errorf("cannot read free space of %s: %w", dir, err)
		}
	}
}
