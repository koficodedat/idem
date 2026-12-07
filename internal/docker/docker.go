package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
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

// EnsureCacheVolume creates a persistent cache volume if it doesn't exist. Cache volumes carry no idem.run label,
// so Reap never removes them (design §4.3).
func (d *CLI) EnsureCacheVolume(ctx context.Context, name string, labels map[string]string) error {
	if _, err := d.output(ctx, nil, "volume", "inspect", name); err == nil {
		return nil
	}
	_, err := d.output(ctx, nil, append(append([]string{"volume", "create"}, LabelArgs(labels)...), name)...)
	return err
}

// StartNetHolder starts the run's network holder (see NetHolderArgs) and waits until its namespace is set up.
// Jobs without network access join it with `--network container:<name>` (design §4.4). Remove it like any of
// the run's containers; Reap removes it after a crash.
func (d *CLI) StartNetHolder(ctx context.Context, name string, labels map[string]string) error {
	if !d.HasImage(ctx, NetHolderImage) {
		if err := d.Pull(ctx, NetHolderImage, io.Discard); err != nil {
			return err
		}
	}
	if _, err := d.output(ctx, nil, NetHolderArgs(name, labels)...); err != nil {
		return err
	}
	for range 50 {
		out, err := d.output(ctx, nil, "exec", name, "ip", "route", "show", "default")
		if err == nil && strings.Contains(out, "idem0") {
			return nil
		}
		state, _ := d.output(ctx, nil, "inspect", "--format", "{{.State.Running}}", name)
		if state == "false" {
			logs, _ := d.output(ctx, nil, "logs", name)
			return fmt.Errorf("network holder exited: %s", logs)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("network holder did not come up in 5s")
}

// ImageUser is the image's configured user ("" when it runs as root by default).
func (d *CLI) ImageUser(ctx context.Context, image string) (string, error) {
	return d.output(ctx, nil, "image", "inspect", "--format", "{{.Config.User}}", image)
}

// ChownVolume gives a volume's contents to user (as the image resolves it), so a non-root image can write the
// workspace that VolumeFromTar filled as root.
func (d *CLI) ChownVolume(ctx context.Context, image, volume, user string, labels map[string]string) error {
	helper := volume + "-chown"
	// Named and removed whatever happens: a cancelled `docker run` client leaves the daemon's container running,
	// and a container still mounting the volume would keep the run's cleanup from removing it.
	defer d.output(context.WithoutCancel(ctx), nil, "rm", "-f", helper) //nolint:errcheck
	args := append([]string{"run", "--rm", "--name", helper, "--network", "none", "--user", "0", "--entrypoint", "sh"}, LabelArgs(labels)...)
	args = append(args, "--mount", "type=volume,source="+volume+",target=/work", image,
		// USER may be name, uid, name:group or uid:gid.
		"-c", `u=${1%%:*}; g=${1#*:}; [ "$g" = "$1" ] && g=$(id -g "$u" 2>/dev/null || echo "$u"); uid=$(id -u "$u" 2>/dev/null || echo "$u"); chown -R "$uid:$g" /work`, "sh", user)
	_, err := d.output(ctx, nil, args...)
	return err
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
	// Docker's stderr goes to the log as before, and its start is kept for a StartError. Two writers on one log
	// take turns.
	out := &lockedWriter{w: log}
	errHead := &headWriter{lockedWriter: out}
	cmd.Stdout, cmd.Stderr = out, errHead
	if !s.Network && !s.NetNone && s.NetHolder == "" {
		return -1, errors.New("run spec: NetHolder is required for a job without network access")
	}
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		code, err := exitCode(err)
		if code > 0 {
			line, own := errHead.dockerLine()
			return d.classifyExit(ctx, s.Name, code, err, line, own)
		}
		return code, err
	case <-ctx.Done():
		// The container may not exist yet when the kill is first tried: keep trying until `docker run` returns.
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			_, _ = d.output(kctx, nil, "kill", s.Name)
			select {
			case <-done:
				return -1, ctx.Err()
			case <-tick.C:
			case <-kctx.Done():
				_ = cmd.Process.Kill()
				<-done
				return -1, ctx.Err()
			}
		}
	}
}

// OOMKilled reports whether the kernel killed the (exited) container for memory.
func (d *CLI) OOMKilled(ctx context.Context, name string) bool {
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	out, err := d.output(ictx, nil, "inspect", "--format", "{{.State.OOMKilled}}", name)
	return err == nil && out == "true"
}

// StartError is a `docker run` that failed before its container started: docker's own error (exit 125), or a
// runtime that could not start the command (126, 127). The step's command never ran, so the job was not tested.
type StartError struct {
	Code int
	Msg  string // docker's first line on stderr
}

func (e *StartError) Error() string {
	return fmt.Sprintf("docker could not start the container (exit %d): %s", e.Code, e.Msg)
}

// IsStartError reports whether err is a container that Docker could not start.
func IsStartError(err error) bool {
	var se *StartError
	return errors.As(err, &se)
}

// classifyExit reads a failed `docker run`. Its exit code alone cannot tell Docker's failure from the step's: a
// step may exit 125, 126 or 127 itself, and a CLI that cannot reach its daemon exits 1 (older ones 125). So the
// container decides. One that exited ran the step, and its exit code is the step's own. One left in "created", or
// never made, did not start: a *StartError. When inspect cannot say (the daemon is gone too), idem cannot claim
// the code failed: Docker's own error exit (125), or any exit whose stderr is in Docker's own error format, is a
// *StartError, which is not tested and fails closed. Anything else keeps code and err.
func (d *CLI) classifyExit(ctx context.Context, name string, code int, err error, line string, own bool) (int, error) {
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	state, ierr := d.output(ictx, nil, "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", name)
	st, c, _ := strings.Cut(state, " ")
	switch {
	case ierr == nil && st == "exited":
		if n, cerr := strconv.Atoi(c); cerr == nil {
			return n, nil
		}
	case (ierr == nil && st == "created") || (ierr != nil && (noSuchContainer(ierr) || code == 125 || own)):
		if line == "" {
			line = "no message"
		}
		return code, &StartError{Code: code, Msg: line}
	}
	return code, err
}

// noSuchContainer reports whether inspect failed because the container does not exist. It is narrower than isNoSuch:
// a daemon that cannot be reached says "no such file or directory" about its socket.
func noSuchContainer(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such object") || strings.Contains(msg, "no such container")
}

// lockedWriter lets a command's stdout and stderr share one writer.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// headWriter writes through its lockedWriter and keeps the first 4 KiB it saw.
type headWriter struct {
	*lockedWriter
	head []byte
}

func (h *headWriter) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if room := 4096 - len(h.head); room > 0 {
		h.head = append(h.head, p[:min(room, len(p))]...)
	}
	return h.w.Write(p)
}

// dockerLine is docker's error line and whether it is in Docker's own error format: the first line that starts
// with "docker: " (without it) or says the CLI cannot reach its daemon; else the first line that is not blank, which
// may be the step's own output. Docker prints its usage hint and progress around its line.
func (h *headWriter) dockerLine() (line string, own bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	first := ""
	for _, l := range strings.Split(string(h.head), "\n") {
		l = strings.TrimSpace(l)
		if msg, ok := strings.CutPrefix(l, "docker: "); ok {
			return msg, true
		}
		if strings.HasPrefix(l, "failed to connect to the docker API") || strings.HasPrefix(l, "Cannot connect to the Docker daemon") {
			return l, true
		}
		if first == "" {
			first = l
		}
	}
	return first, false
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
	for _, c := range containers { // one at a time: a missing one must not hide another's error
		if _, err := d.output(ctx, nil, "rm", "-f", "-v", c); err != nil && !isNoSuch(err) {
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

// Reap removes this host's run-scoped idem containers (network holders included) and volumes whose idem process is gone
// (design §4.3). Objects labelled with another host are never touched: their pid can't be checked from here.
// Objects without an idem.run label (install caches) are never reaped.
func (d *CLI) Reap(ctx context.Context, alive func(pid int) bool) (int, error) {
	return d.reap(ctx, alive)
}

// ReapRun is Reap for one run's containers and volumes: what a waiter clears when it finds a lease whose idem is
// gone while that run's containers still run (design §4.8.3, "A holder that is gone").
func (d *CLI) ReapRun(ctx context.Context, runID string, alive func(pid int) bool) (int, error) {
	if runID == "" {
		return 0, errors.New("reap: no run id")
	}
	return d.reap(ctx, alive, "label="+LabelRun+"="+runID)
}

func (d *CLI) reap(ctx context.Context, alive func(pid int) bool, more ...string) (int, error) {
	if d.Host == "" {
		return 0, errors.New("reap: host id not set")
	}
	filters := []string{"--filter", "label=" + LabelHost + "=" + d.Host}
	for _, f := range more {
		filters = append(filters, "--filter", f)
	}
	// Labels are read one by one with .Label: the comma-joined .Labels listing is ambiguous when a value has a comma.
	format := `{{.%s}}\t{{.Label "` + LabelHost + `"}}\t{{.Label "` + LabelRun + `"}}\t{{.Label "` + LabelPID + `"}}`
	ps, err := d.output(ctx, nil, append(append([]string{"ps", "-a"}, filters...), "--format", fmt.Sprintf(format, "ID"))...)
	if err != nil {
		return 0, err
	}
	vols, err := d.output(ctx, nil, append(append([]string{"volume", "ls"}, filters...), "--format", fmt.Sprintf(format, "Name"))...)
	if err != nil {
		return 0, err
	}

	dead := func(line string) (string, bool) {
		f := strings.Split(line, "\t")
		if len(f) != 4 || f[1] != d.Host || f[2] == "" { // only this host's run-scoped objects; caches have no run label
			return "", false
		}
		pid, err := strconv.Atoi(f[3])
		return f[0], err != nil || !alive(pid)
	}
	var cs, vs []string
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
	if len(cs)+len(vs) == 0 {
		return 0, nil
	}
	return len(cs) + len(vs), d.Remove(ctx, cs, vs)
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

// HostID identifies this machine in the idem.host label. It must not change while objects exist (a renamed
// Mac would otherwise never reap its own leftovers), so it is the hardware/OS machine id when there is one,
// else an id generated once and kept in the state directory. The hostname is never part of it: macOS
// hostnames change with the network.
func HostID(stateDir string) string {
	if id := machineID(); id != "" {
		return id
	}
	file := stateDir + "/host-id"
	if b, err := os.ReadFile(file); err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b))
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	_ = os.MkdirAll(stateDir, 0o755)
	_ = os.WriteFile(file, []byte(id+"\n"), 0o644)
	return id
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
