// Package docker drives a Docker-API runtime through the docker CLI (design §4.1).
package docker

import (
	"sort"
	"strings"
)

// InternalNetwork is the network non-network jobs join: `docker network create --internal`, so containers have
// an interface (browsers report online; `--network none` makes Chromium's navigator.onLine false and breaks
// e2e) but no route out. Loopback works as usual.
const InternalNetwork = "idem-internal"

// Label keys on every container and volume idem creates (design §4.3).
const (
	LabelRun  = "idem.run"
	LabelPID  = "idem.pid"
	LabelHost = "idem.host"
)

// proxyVars are always passed explicitly, so the docker CLI never injects ~/.docker/config.json proxies
// (design §4.4). Empty unless the job's env sets them.
var proxyVars = []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "FTP_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "ftp_proxy", "all_proxy"}

// Mount is a volume or a read-only bind mount.
type Mount struct {
	Source, Target string
	Volume         bool // named volume (read-write); otherwise a read-only bind mount
}

// RunSpec is one job container.
type RunSpec struct {
	Name    string
	Image   string // digest reference
	Workdir string
	Script  string // run with sh -c
	Env     map[string]string
	Network bool
	Shm     string
	Mounts  []Mount
	Labels  map[string]string
}

// RunArgs is the `docker` argv (without the binary) that starts spec. Deterministic: env and labels are sorted.
// No --rm: artifacts are copied out after the job, then idem removes the container.
func RunArgs(s RunSpec) []string {
	args := []string{"run", "--name", s.Name, "--init"}
	if !s.Network {
		args = append(args, "--network", InternalNetwork)
	}
	if s.Shm != "" {
		args = append(args, "--shm-size", s.Shm)
	}
	if s.Workdir != "" {
		args = append(args, "--workdir", s.Workdir)
	}
	env := map[string]string{}
	for _, k := range proxyVars {
		env[k] = ""
	}
	for k, v := range s.Env {
		env[k] = v
	}
	for _, k := range sortedKeys(env) {
		args = append(args, "--env", k+"="+env[k])
	}
	for _, k := range sortedKeys(s.Labels) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	for _, m := range s.Mounts {
		if m.Volume {
			args = append(args, "--mount", "type=volume,source="+m.Source+",target="+m.Target)
		} else {
			args = append(args, "--mount", "type=bind,source="+m.Source+",target="+m.Target+",readonly")
		}
	}
	return append(args, s.Image, "sh", "-c", s.Script)
}

// LabelArgs turns labels into sorted --label flags.
func LabelArgs(labels map[string]string) []string {
	var args []string
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args
}

// parseLabels reads docker's "k=v,k=v" label listing.
func parseLabels(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
