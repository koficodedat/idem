package sample

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ParseCgroup reads one step container's own cgroup files, as one `cat` of cpu.stat, io.stat, io.pressure and
// memory.pressure prints them on Docker Desktop (design §4.8.6).
func TestParseCgroup(t *testing.T) {
	for _, c := range []struct {
		file string
		want CgroupRead
	}{
		// A fresh container has an empty io.stat: nothing separates cpu.stat from io.pressure.
		{"fresh-no-io.txt", CgroupRead{UsageUsec: 20755}},
		{"wrote-20mib.txt", CgroupRead{UsageUsec: 8038086, IOBytes: 163840 + 20971520}},
		{"io-pressure.txt", CgroupRead{UsageUsec: 1002788, IOBytes: 3087736832 + 3057930240, IOSome60: 4.65}},
		{"two-devices.txt", CgroupRead{UsageUsec: 8038086, IOBytes: 163840 + 20971520 + 4096 + 8192, MemSome60: 12.5}},
	} {
		t.Run(c.file, func(t *testing.T) {
			got, err := ParseCgroup(fixture(t, "cgroup", c.file))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

// A read that lacks a file is an error, never a reading of zero: a zero would look like no CPU or no I/O.
func TestParseCgroupMissingFile(t *testing.T) {
	full := fixture(t, "cgroup", "wrote-20mib.txt")
	lines := strings.SplitAfter(full, "\n")
	for name, text := range map[string]string{
		"no cpu.stat":          strings.Join(lines[9:], ""),
		"no io.pressure":       strings.Join(append(append([]string{}, lines[:10]...), lines[12:]...), ""),
		"no memory.pressure":   strings.Join(lines[:12], ""),
		"empty":                "",
		"an error from docker": "Error response from daemon: No such container: idem-R-a-0\n",
	} {
		t.Run(name, func(t *testing.T) {
			if r, err := ParseCgroup(text); err == nil {
				t.Errorf("read %+v from %q", r, text)
			}
		})
	}
}

// ReadCgroup is one `docker exec <ctr> cat …` of the four files; any failure of it is an error.
func TestReadCgroup(t *testing.T) {
	var got []string
	o := Options{Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		got = append([]string{name}, args...)
		return []byte(fixture(t, "cgroup", "wrote-20mib.txt")), nil
	}}
	r, err := o.ReadCgroup(context.Background(), "idem-R-a-0")
	if err != nil || r.UsageUsec != 8038086 {
		t.Fatalf("read %+v, %v", r, err)
	}
	want := []string{"docker", "exec", "idem-R-a-0", "cat", "/sys/fs/cgroup/cpu.stat", "/sys/fs/cgroup/io.stat",
		"/sys/fs/cgroup/io.pressure", "/sys/fs/cgroup/memory.pressure"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ran %q", got)
	}
}

func TestReadCgroupFails(t *testing.T) {
	for name, run := range map[string]Runner{
		// What Docker Desktop prints (captured): a container that is gone, one created but not started, an image
		// with no cat, and cat missing one file (it still prints the others, and exits 1).
		"no such container": func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("docker: exit status 1: Error response from daemon: No such container: idem-R-a-0")
		},
		"not running": func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("docker: exit status 1: Error response from daemon: container 5560bd8e is not running")
		},
		"no cat": func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New(`docker: exit status 127: OCI runtime exec failed: exec failed: unable to start container process: exec: "cat": executable file not found in $PATH`)
		},
		"a file missing": func(context.Context, string, ...string) ([]byte, error) {
			return []byte(fixture(t, "cgroup", "wrote-20mib.txt")), errors.New("docker: exit status 1: cat: can't open '/sys/fs/cgroup/io.stat': No such file or directory")
		},
	} {
		t.Run(name, func(t *testing.T) {
			if r, err := (Options{Run: run}).ReadCgroup(context.Background(), "idem-R-a-0"); err == nil {
				t.Errorf("read %+v", r)
			}
		})
	}
}

// The read is bounded by CgroupTimeout: a stalled Docker gives an error, not a wait.
func TestReadCgroupIsBounded(t *testing.T) {
	var d time.Duration
	o := Options{Run: func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		if deadline, ok := ctx.Deadline(); ok {
			d = time.Until(deadline)
		}
		return []byte(fixture(t, "cgroup", "fresh-no-io.txt")), nil
	}}
	if _, err := o.ReadCgroup(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	if d <= CgroupTimeout-time.Second || d > CgroupTimeout {
		t.Errorf("deadline in %s, want at most %s", d, CgroupTimeout)
	}
}
