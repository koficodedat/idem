// Package docker drives a Docker-API runtime through the docker CLI (design §4.1).
package docker

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// NetHolderImage runs the per-run network holder: busybox 1.37, pinned by index digest. It only needs `ip`
// and `sleep`.
const NetHolderImage = "busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

// netHolderScript gives the holder's network namespace one dummy interface with an address and a default route
// into it: browsers see a connection (Chromium and WebKit report navigator.onLine === true; with no interface
// they report offline), while every packet to anything but loopback is dropped. DNS points at 127.0.0.1, so
// lookups fail at once instead of timing out.
const netHolderScript = "ip link add idem0 type dummy && ip addr add 10.254.254.1/32 dev idem0 && " +
	"ip link set idem0 up && ip route add default dev idem0 && exec sleep 2147483647"

// NetHolderArgs is the `docker` argv that starts a run's network holder. Only the holder gets NET_ADMIN, inside
// its own empty namespace; jobs join that namespace without extra capabilities.
func NetHolderArgs(name string, labels map[string]string) []string {
	args := []string{"run", "--detach", "--name", name, "--network", "none", "--dns", "127.0.0.1", "--cap-add", "NET_ADMIN"}
	args = append(args, LabelArgs(labels)...)
	return append(args, "--entrypoint", "sh", NetHolderImage, "-c", netHolderScript)
}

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
	Name      string
	Image     string // digest reference
	Workdir   string
	Script    string // run with sh -c
	Env       map[string]string
	Network   bool   // true: the default bridge network (internet access)
	NetHolder string // when !Network: the run's network holder container (see CLI.StartNetHolder)
	NetNone   bool   // no network at all (for tools that need no online state, like gitleaks); overrides NetHolder
	Shm       string
	// CPUs and MemoryBytes are the container's limits (--cpus, --memory); zero means unlimited (design §4.8.4).
	CPUs        float64
	MemoryBytes int64
	// CPUShares is the container's CPU weight (--cpu-shares); zero means Docker's default (design §4.8.4).
	CPUShares int
	Mounts    []Mount
	Labels    map[string]string
}

// RunArgs is the `docker` argv (without the binary) that starts spec. Deterministic: env and labels are sorted.
// No --rm: artifacts are copied out after the job, then idem removes the container.
func RunArgs(s RunSpec) []string {
	args := []string{"run", "--name", s.Name, "--init"}
	switch {
	case s.Network:
	case s.NetNone:
		args = append(args, "--network", "none")
	default:
		args = append(args, "--network", "container:"+s.NetHolder)
	}
	if s.Shm != "" {
		args = append(args, "--shm-size", s.Shm)
	}
	if s.CPUs > 0 {
		args = append(args, "--cpus", FormatCPUs(s.CPUs))
	}
	if s.CPUShares > 0 {
		args = append(args, "--cpu-shares", strconv.Itoa(s.CPUShares))
	}
	if s.MemoryBytes > 0 {
		args = append(args, "--memory", strconv.FormatInt(s.MemoryBytes, 10)+"b")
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
	// The image's ENTRYPOINT is replaced, so `sh -c` runs the step itself whatever the image declares.
	return append(args, "--entrypoint", "sh", s.Image, "-c", s.Script)
}

// FormatCPUs is the --cpus value for a positive CPU limit: rounded down to 0.01 core, and never below 0.01.
// Docker refuses a value with more than nine decimals ("value is too precise"), and a quota worked out from the
// VM's CPUs is a raw float such as 10.200000000000001 (design §4.8.4). Docker's CPU quota is no finer than 0.01 core
// anyway. Rounding down never raises a limit, so one capped at the VM's CPUs stays within them.
func FormatCPUs(cpus float64) string {
	// Clamped first, so the int64 conversion below is always defined (+Inf, NaN, sizes no machine has).
	switch {
	case math.IsNaN(cpus) || cpus < 0.01:
		return "0.01"
	case cpus > maxFormatCPUs:
		cpus = maxFormatCPUs
	}
	// The small nudge keeps a value such as 0.29, whose float times 100 is 28.999…, at 0.29.
	n := int64(math.Floor(cpus*100 + 1e-9))
	if n < 1 {
		n = 1
	}
	whole, frac := n/100, n%100
	if frac == 0 {
		return strconv.FormatInt(whole, 10)
	}
	return strings.TrimSuffix(fmt.Sprintf("%d.%02d", whole, frac), "0")
}

// maxFormatCPUs is far above any machine's CPU count; FormatCPUs never formats more.
const maxFormatCPUs = 1 << 20

// LabelArgs turns labels into sorted --label flags.
func LabelArgs(labels map[string]string) []string {
	var args []string
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
