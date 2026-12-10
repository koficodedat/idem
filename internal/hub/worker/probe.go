package worker

import (
	"context"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/hub/core"
)

// DefaultDockerTimeout bounds one Docker check of the probe. Docker that answers does so in well under a second; one
// that takes longer is as good as down for a hub that is about to start containers.
const DefaultDockerTimeout = 5 * time.Second

// ProbeOptions say what the probe looks at. The zero value looks at this machine's state directory and its Docker.
type ProbeOptions struct {
	StateDir string // default app.StateDir()
	// GitDirs are the git dirs of the repositories the hub serves, asked at each reading: the hub learns of a repository
	// when its first run arrives. Nil: the state directory only.
	GitDirs func() []string
	// Docker is the cheap check: nil error means Docker answered. Default: `docker version` for the server's platform.
	Docker func(ctx context.Context) error
	// DockerTimeout bounds the check; default DefaultDockerTimeout.
	DockerTimeout time.Duration
	// FreeSpace is the room on a directory's volume; default freeSpace (statfs). A hung mount makes statfs hang, so it is
	// called in a goroutine of its own.
	FreeSpace func(dir string) (uint64, error)
	// DiskTimeout bounds all the volume reads together; default DefaultDiskTimeout. A volume that has not answered by
	// then is left behind and the reading says so (Vitals.DiskHung).
	DiskTimeout time.Duration
}

// DefaultDiskTimeout bounds the volume reads of one reading.
const DefaultDiskTimeout = 5 * time.Second

// Probe is the engine's health source (hub plan section 8, "Docker down" and "Disk full"): one cheap Docker call with a
// bound, and the least free space over the state volume and the volumes of the git dirs. It reads nothing else and
// changes nothing.
func Probe(o ProbeOptions) core.HealthSource {
	if o.StateDir == "" {
		o.StateDir = app.StateDir()
	}
	if o.Docker == nil {
		d := &docker.CLI{}
		o.Docker = func(ctx context.Context) error {
			_, err := d.ServerPlatform(ctx)
			return err
		}
	}
	if o.DockerTimeout <= 0 {
		o.DockerTimeout = DefaultDockerTimeout
	}
	if o.DiskTimeout <= 0 {
		o.DiskTimeout = DefaultDiskTimeout
	}
	if o.FreeSpace == nil {
		o.FreeSpace = func(dir string) (uint64, error) {
			free, _, err := freeSpace(dir)
			return free, err
		}
	}
	return core.HealthFunc(func(ctx context.Context) core.Vitals {
		var v core.Vitals
		dctx, cancel := context.WithTimeout(ctx, o.DockerTimeout)
		defer cancel()
		if err := o.Docker(dctx); err != nil {
			v.DockerErr = err.Error()
		} else {
			v.DockerOK = true
		}
		dirs := []string{o.StateDir}
		if o.GitDirs != nil {
			dirs = append(dirs, o.GitDirs()...)
		}
		type answer struct {
			free uint64
			err  error
		}
		got := make(chan answer, len(dirs)) // buffered: a volume that answers late must not block its goroutine
		for _, dir := range dirs {
			go func() {
				free, err := o.FreeSpace(dir)
				got <- answer{free, err}
			}()
		}
		limit := time.NewTimer(o.DiskTimeout)
		defer limit.Stop()
		for range dirs {
			select {
			case a := <-got:
				if a.err != nil {
					continue // an unreadable volume is not a reason to stop; the self-check names it
				}
				if !v.FreeKnown || a.free < v.FreeBytes {
					v.FreeBytes, v.FreeKnown = a.free, true
				}
			case <-limit.C:
				v.DiskHung = true
			}
			if v.DiskHung {
				break
			}
		}
		return v
	})
}
