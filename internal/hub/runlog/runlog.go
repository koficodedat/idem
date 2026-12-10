// Package runlog reads what a run leaves for a person to look at: the jobs and their timings as the worker's progress
// lines tell them, and the job logs on disk. The run page and `idem watch` both use it.
//
// Reading a log is the only place the hub opens a file whose name came from outside its own state, so it is strict:
// the log directory must be the run's own (under its repository's idem/logs/<sha>/), a job name must look like a job
// name, a link is never followed, and what comes out has no terminal codes and no very long lines.
package runlog

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/koficodedat/idem/internal/hub/api"
)

// Limit is the most bytes of a log a page or a watch shows: its end.
const Limit = 64 << 10

// MaxLine is the most characters of one line that are shown; the rest of the line is cut and marked.
const MaxLine = 1000

// Job states.
const (
	StateWaiting = "waiting"
	StateRunning = "running"
	StatePassed  = "passed"
	StateFailed  = "failed"
	StateSkipped = "skipped"
	StateStopped = "stopped"
)

// Job is one job of a run.
type Job struct {
	Name    string
	State   string
	Why     string    // what a waiting job waits for
	Started time.Time // when its progress line said it began; zero for a job that has not
	Took    string    // how long it took, as the progress line wrote it ("6s"); empty while it runs
}

// Finished reports a job that is over.
func (j Job) Finished() bool { return j.State != StateWaiting && j.State != StateRunning }

var (
	jobName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`) // internal/config's rule for a job name
	started   = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*) started$`)
	ended     = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*) (passed|failed|skipped|stopped) in (\S+)$`)
	waiting   = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*): (.+)$`)
	logDirID  = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z-]*$`)
	partSplit = " · "
)

// Jobs reads a run's jobs from its event log, in the order they first appear. The worker writes the lines
// (internal/hub/worker/view.go): "running 1/3 · lint started · 1s in", "running 2/3 · lint passed in 6s · 8s in" and
// "waiting · lint: <why>". Anything else is not about a job.
func Jobs(evs []api.Event) []Job {
	var out []Job
	at := map[string]int{}
	get := func(name string) *Job {
		i, ok := at[name]
		if !ok {
			i = len(out)
			at[name] = i
			out = append(out, Job{Name: name})
		}
		return &out[i]
	}
	for _, ev := range evs {
		if ev.Kind != api.EventJob {
			continue
		}
		parts := strings.Split(ev.Text, partSplit)
		if len(parts) > 0 && parts[0] == "waiting" && len(parts) >= 2 {
			if m := waiting.FindStringSubmatch(strings.Join(parts[1:], partSplit)); m != nil {
				if j := get(m[1]); j.State == "" || j.State == StateWaiting {
					j.State, j.Why = StateWaiting, m[2]
				}
			}
			continue
		}
		for _, p := range parts {
			if m := started.FindStringSubmatch(p); m != nil {
				j := get(m[1])
				j.State, j.Why, j.Started, j.Took = StateRunning, "", ev.Time, ""
			} else if m := ended.FindStringSubmatch(p); m != nil {
				j := get(m[1])
				j.State, j.Why, j.Took = m[2], "", m[3]
			}
		}
	}
	return out
}

// ValidJob reports whether name can be a job name: nothing in it can leave a directory.
func ValidJob(name string) bool { return jobName.MatchString(name) }

// Dir returns the run's log directory when it is the one the worker writes to: <git common dir>/idem/logs/<sha>/<id>,
// clean and absolute. A run with no log directory, or a recorded one that points anywhere else, has none.
func Dir(run api.Run) (string, bool) {
	d := run.LogDir
	if d == "" || run.Repo.CommonDir == "" || run.Sha == "" {
		return "", false
	}
	if !filepath.IsAbs(d) || filepath.Clean(d) != d || filepath.Clean(run.Repo.CommonDir) != run.Repo.CommonDir {
		return "", false
	}
	shaDir := filepath.Join(run.Repo.CommonDir, "idem", "logs", run.Sha)
	if filepath.Dir(d) != shaDir || !logDirID.MatchString(filepath.Base(d)) {
		return "", false
	}
	return d, true
}

// Path is the log file of a job in a log directory. The name must be a job name.
func Path(dir, job string) (string, error) {
	if !ValidJob(job) {
		return "", fmt.Errorf("%q is not a job name", job)
	}
	return filepath.Join(dir, job+".log"), nil
}

// Tail returns the end of a job's log, at most limit bytes and whole lines, with terminal codes removed and long lines
// cut. The log must be a plain file inside dir: a link, to a file or to the directory, is refused. A log that does not
// exist is an error that os.IsNotExist knows.
func Tail(dir, job string, limit int) (string, error) {
	f, size, err := open(dir, job)
	if err != nil {
		return "", err
	}
	defer f.Close()
	cut := size > int64(limit)
	if cut {
		if _, err := f.Seek(size-int64(limit), io.SeekStart); err != nil {
			return "", err
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil {
		return "", err
	}
	s := string(raw)
	if cut {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:] // the first line is cut in the middle
		}
	}
	return Clean(s), nil
}

// open opens a job's log for reading and returns it with its size. It is the one way the package opens a log.
func open(dir, job string) (*os.File, int64, error) {
	p, err := Path(dir, job)
	if err != nil {
		return nil, 0, err
	}
	if err := contained(dir, p); err != nil {
		return nil, 0, err
	}
	return openFile(p)
}

// openFile opens a log that contained has looked at, without trusting that look: the file may have been swapped since.
// O_NOFOLLOW refuses a link at the last name, O_NONBLOCK keeps the open of a pipe from waiting for a writer, and the
// Fstat of the open file (not of the name) must say it is a plain file.
func openFile(p string) (*os.File, int64, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = errors.New("the log is not a plain file")
		}
		return nil, 0, err
	}
	return f, st.Size(), nil
}

// contained checks that the log is a plain file and that the log directory is a real directory, so neither a linked log
// nor a linked directory leads out. The directories above it are the owner's own path and may be links (macOS's /var).
func contained(dir, path string) error {
	di, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !di.IsDir() {
		return errors.New("the log directory is a link or not a directory")
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("the log is not a plain file")
	}
	return nil
}

var (
	csi = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	osc = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	esc = regexp.MustCompile(`\x1b[@-Z\\-_]|\x1b.`)
)

// Clean makes log text safe to show: terminal codes go, a carriage return keeps the last thing written on the line
// (a progress bar), other control characters go, bad UTF-8 becomes the replacement character, and a line over MaxLine
// characters is cut and marked.
func Clean(s string) string {
	s = osc.ReplaceAllString(s, "")
	s = csi.ReplaceAllString(s, "")
	s = esc.ReplaceAllString(s, "")
	s = strings.ToValidUTF8(s, "�")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if j := strings.LastIndexByte(line, '\r'); j >= 0 {
			line = line[j+1:]
		}
		lines[i] = capLine(dropControls(line))
	}
	return strings.Join(lines, "\n")
}

func dropControls(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0) {
			return r
		}
		return -1
	}, s)
}

func capLine(s string) string {
	if utf8.RuneCountInString(s) <= MaxLine {
		return s
	}
	return string([]rune(s)[:MaxLine]) + "…"
}
