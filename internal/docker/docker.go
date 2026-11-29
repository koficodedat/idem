package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// CLI runs the docker command-line client. Host is this machine's idem.host label value (see HostID).
type CLI struct {
	Bin  string // default "docker"
	Host string
}

func (d *CLI) bin() string {
	if d.Bin == "" {
		return "docker"
	}
	return d.Bin
}

func (d *CLI) output(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, d.bin(), args...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("docker %s: %s", args[0], msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Pull pulls an image by digest reference.
func (d *CLI) Pull(ctx context.Context, ref string, progress io.Writer) error {
	cmd := exec.CommandContext(ctx, d.bin(), "pull", ref)
	cmd.Stdout, cmd.Stderr = progress, progress
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker pull %s: %w", ref, err)
	}
	return nil
}

// HasImage reports whether ref is present locally.
func (d *CLI) HasImage(ctx context.Context, ref string) bool {
	_, err := d.output(ctx, nil, "image", "inspect", "--format", "{{.Id}}", ref)
	return err == nil
}

// ImageLabel reads one label from a local image's config.
func (d *CLI) ImageLabel(ctx context.Context, ref, key string) (string, error) {
	return d.output(ctx, nil, "image", "inspect", "--format", `{{ index .Config.Labels "`+key+`" }}`, ref)
}

// VolumeFromTar creates a volume and extracts tar into it, through a stopped helper container from image
// (`docker cp -` reads a tar stream, so the image needs no tar binary).
func (d *CLI) VolumeFromTar(ctx context.Context, name string, labels map[string]string, image string, tar io.Reader) error {
	if _, err := d.output(ctx, nil, append(append([]string{"volume", "create"}, LabelArgs(labels)...), name)...); err != nil {
		return err
	}
	helper := name + "-fill"
	args := append([]string{"create", "--name", helper, "--network", "none"}, LabelArgs(labels)...) // never started
	args = append(args, "--mount", "type=volume,source="+name+",target=/work", image, "true")
	if _, err := d.output(ctx, nil, args...); err != nil {
		return err
	}
	defer d.output(context.WithoutCancel(ctx), nil, "rm", "-f", helper) //nolint:errcheck // best-effort cleanup
	_, err := d.output(ctx, tar, "cp", "-", helper+":/work")
	return err
}

// CreateRunNetwork creates the run's own network for non-network jobs (design §4.4): --internal, so containers
// have an interface (browsers report online; with `--network none` Chromium's navigator.onLine is false) but no
// route out, and inter-container traffic off, so jobs can't reach each other. One per run, labelled like the
// run's other objects, so Remove and Reap clean it up.
func (d *CLI) CreateRunNetwork(ctx context.Context, name string, labels map[string]string) error {
	args := append([]string{"network", "create", "--internal", "-o", "com.docker.network.bridge.enable_icc=false"}, LabelArgs(labels)...)
	_, err := d.output(ctx, nil, append(args, name)...)
	return err
}

// RemoveNetwork removes a network; a missing one is not an error.
func (d *CLI) RemoveNetwork(ctx context.Context, name string) error {
	if _, err := d.output(ctx, nil, "network", "rm", name); err != nil && !isNoSuch(err) && !strings.Contains(err.Error(), "not found") {
		return err
	}
	return nil
}

// Run starts the container and streams its output to log until it exits. On ctx cancellation the container is
// killed. The container is left for CopyOut and Remove.
func (d *CLI) Run(ctx context.Context, s RunSpec, log io.Writer) (int, error) {
	for _, m := range s.Mounts {
		if strings.ContainsAny(m.Source+m.Target, ",") {
			return -1, fmt.Errorf("mount path %q contains a comma, which docker --mount can't express", m.Source)
		}
	}
	cmd := exec.Command(d.bin(), RunArgs(s)...)
	cmd.Stdout, cmd.Stderr = log, log
	if !s.Network && s.NetName == "" {
		return -1, errors.New("run spec: NetName is required for a job without network access")
	}
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return exitCode(err)
	case <-ctx.Done():
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = d.output(kctx, nil, "kill", s.Name)
		<-done
		return -1, ctx.Err()
	}
}

func exitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		// docker run exits 125 when the daemon or the run itself failed, 126/127 when the command couldn't run.
		if ee.ExitCode() == 125 {
			return 125, fmt.Errorf("docker run failed (exit 125)")
		}
		return ee.ExitCode(), nil
	}
	return -1, err
}

// CopyOut copies a path from a (stopped) container to hostDir. A path the job didn't create is not an error.
func (d *CLI) CopyOut(ctx context.Context, container, path, hostDir string) error {
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		return err
	}
	_, err := d.output(ctx, nil, "cp", container+":"+path, hostDir)
	if err != nil && strings.Contains(err.Error(), "Could not find the file") {
		return nil
	}
	return err
}

// Remove force-removes containers, then volumes. Missing objects are ignored.
func (d *CLI) Remove(ctx context.Context, containers, volumes []string) error {
	var errs []error
	if len(containers) > 0 {
		if _, err := d.output(ctx, nil, append([]string{"rm", "-f", "-v"}, containers...)...); err != nil && !isNoSuch(err) {
			errs = append(errs, err)
		}
	}
	for _, v := range volumes {
		if _, err := d.output(ctx, nil, "volume", "rm", "-f", v); err != nil && !isNoSuch(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func isNoSuch(err error) bool {
	return strings.Contains(err.Error(), "No such") || strings.Contains(err.Error(), "no such")
}

// Reap removes this host's run-scoped idem containers, volumes and networks whose idem process is gone
// (design §4.3). Objects labelled with another host are never touched: their pid can't be checked from here.
// Objects without an idem.run label (install caches) are never reaped.
func (d *CLI) Reap(ctx context.Context, alive func(pid int) bool) (int, error) {
	if d.Host == "" {
		return 0, errors.New("reap: host id not set")
	}
	filter := "label=" + LabelHost + "=" + d.Host
	ps, err := d.output(ctx, nil, "ps", "-a", "--filter", filter, "--format", "{{.ID}}\t{{.Labels}}")
	if err != nil {
		return 0, err
	}
	vols, err := d.output(ctx, nil, "volume", "ls", "--filter", filter, "--format", "{{.Name}}\t{{.Labels}}")
	if err != nil {
		return 0, err
	}
	nets, err := d.output(ctx, nil, "network", "ls", "--filter", filter, "--format", "{{.Name}}\t{{.Labels}}")
	if err != nil {
		return 0, err
	}
	dead := func(line string) (string, bool) {
		id, labels, ok := strings.Cut(line, "\t")
		if !ok {
			return "", false
		}
		l := parseLabels(labels)
		if l[LabelHost] != d.Host || l[LabelRun] == "" { // only run-scoped objects; caches have no run label
			return "", false
		}
		pid, err := strconv.Atoi(l[LabelPID])
		return id, err != nil || !alive(pid)
	}
	var cs, vs, ns []string
	for _, line := range lines(ps) {
		if id, ok := dead(line); ok {
			cs = append(cs, id)
		}
	}
	for _, line := range lines(vols) {
		if id, ok := dead(line); ok {
			vs = append(vs, id)
		}
	}
	for _, line := range lines(nets) {
		if id, ok := dead(line); ok {
			ns = append(ns, id)
		}
	}
	if len(cs)+len(vs)+len(ns) == 0 {
		return 0, nil
	}
	err = d.Remove(ctx, cs, vs) // containers first: a network in use can't be removed
	for _, n := range ns {
		err = errors.Join(err, d.RemoveNetwork(ctx, n))
	}
	return len(cs) + len(vs) + len(ns), err
}

// RunningForRun reports whether any container labelled with runID is running (lock staleness, design §4.5).
func (d *CLI) RunningForRun(ctx context.Context, runID string) (bool, error) {
	out, err := d.output(ctx, nil, "ps", "-q", "--filter", "label="+LabelRun+"="+runID)
	return out != "", err
}

// ServerPlatform is the daemon's OS/arch, e.g. "linux/arm64".
func (d *CLI) ServerPlatform(ctx context.Context) (string, error) {
	return d.output(ctx, nil, "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}")
}

// Context is the active docker context name.
func (d *CLI) Context(ctx context.Context) (string, error) {
	return d.output(ctx, nil, "context", "show")
}

func lines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// PIDAlive reports whether a process exists on this host (EPERM means it exists but isn't ours).
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// HostID is "<hostname>-<machine id>", stable for this machine.
func HostID() string {
	host, _ := os.Hostname()
	id := machineID()
	if id == "" {
		return host
	}
	return host + "-" + id
}

func machineID() string {
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(p); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	out, err := exec.Command("ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "IOPlatformUUID") {
			if _, v, ok := strings.Cut(line, "= "); ok {
				return strings.Trim(strings.TrimSpace(v), `"`)
			}
		}
	}
	return ""
}
