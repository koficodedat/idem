package sample

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CgroupRead is one read of a step container's own cgroup (design §4.8.6): cpu.stat usage_usec; io.stat rbytes and
// wbytes summed over every device (0 when io.stat is empty: no block I/O yet); io.pressure and memory.pressure
// "some avg60", in percent.
type CgroupRead struct {
	UsageUsec, IOBytes  int64
	IOSome60, MemSome60 float64
}

// CgroupTimeout bounds one read: a slower one is an error.
const CgroupTimeout = 10 * time.Second

// cgroupFiles are the files one read prints, in this order. In a container with its own cgroup namespace (the default
// on cgroup v2) /sys/fs/cgroup is the container's own cgroup.
var cgroupFiles = []string{"/sys/fs/cgroup/cpu.stat", "/sys/fs/cgroup/io.stat", "/sys/fs/cgroup/io.pressure", "/sys/fs/cgroup/memory.pressure"}

// ReadCgroup reads container's own cgroup files with one `docker exec <container> cat …`, within CgroupTimeout. It
// fails when the container is not running, the image has no cat, a file is missing, or Docker is slow.
func ReadCgroup(ctx context.Context, container string) (CgroupRead, error) {
	return Options{}.ReadCgroup(ctx, container)
}

// ReadCgroup is the package's ReadCgroup with o's Runner.
func (o Options) ReadCgroup(ctx context.Context, container string) (CgroupRead, error) {
	ctx, cancel := context.WithTimeout(ctx, CgroupTimeout)
	defer cancel()
	out, err := o.run(ctx, "docker", append([]string{"exec", container, "cat"}, cgroupFiles...)...)
	if err != nil {
		// cat exits non-zero when it cannot open a file, after printing the others: a part is not a read.
		return CgroupRead{}, err
	}
	return ParseCgroup(out)
}

// ParseCgroup reads what ReadCgroup's cat prints: cpu.stat, io.stat, io.pressure and memory.pressure with nothing
// between them. io.stat is empty until the container's first block I/O, so each line is placed by its shape: a
// usage_usec line is cpu.stat's, a "MAJ:MIN key=value…" line io.stat's, and the first and second "some" lines are
// io.pressure's and memory.pressure's. Anything else (cpu.stat's other keys, the "full" lines) is skipped. It is an
// error unless usage_usec and exactly two "some" lines are there: a missing file must never read as no use.
func ParseCgroup(text string) (CgroupRead, error) {
	var r CgroupRead
	haveUsage := false
	var some []float64
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch {
		case f[0] == "usage_usec" && len(f) == 2:
			n, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return CgroupRead{}, fmt.Errorf("cpu.stat: %q: %w", line, err)
			}
			r.UsageUsec, haveUsage = n, true
		case isDevice(f[0]):
			for _, kv := range f[1:] {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || (k != "rbytes" && k != "wbytes") {
					continue
				}
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					return CgroupRead{}, fmt.Errorf("io.stat: %q: %w", line, err)
				}
				r.IOBytes += n
			}
		case f[0] == "some":
			v, err := avg60(f[1:])
			if err != nil {
				return CgroupRead{}, fmt.Errorf("pressure: %q: %w", line, err)
			}
			some = append(some, v)
		}
	}
	if !haveUsage {
		return CgroupRead{}, fmt.Errorf("no usage_usec in the cgroup read")
	}
	if len(some) != 2 {
		return CgroupRead{}, fmt.Errorf("the cgroup read has %d pressure lines, want 2 (io and memory)", len(some))
	}
	r.IOSome60, r.MemSome60 = some[0], some[1]
	return r, nil
}

// isDevice reports whether s is an io.stat device, "MAJ:MIN".
func isDevice(s string) bool {
	maj, min, ok := strings.Cut(s, ":")
	if !ok {
		return false
	}
	_, err1 := strconv.ParseUint(maj, 10, 32)
	_, err2 := strconv.ParseUint(min, 10, 32)
	return err1 == nil && err2 == nil
}

// avg60 is the avg60 of a pressure line's fields ("avg10=0.00 avg60=4.65 avg300=1.03 total=3207780").
func avg60(fields []string) (float64, error) {
	for _, kv := range fields {
		if v, ok := strings.CutPrefix(kv, "avg60="); ok {
			return strconv.ParseFloat(v, 64)
		}
	}
	return 0, fmt.Errorf("no avg60")
}
