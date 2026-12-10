package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProbeSaysDockerAnswers(t *testing.T) {
	p := Probe(ProbeOptions{StateDir: t.TempDir(), Docker: func(context.Context) error { return nil }})
	v := p.Read(context.Background())
	if !v.DockerOK || v.DockerErr != "" {
		t.Errorf("docker: %+v", v)
	}
	if !v.FreeKnown || v.FreeBytes == 0 {
		t.Errorf("free space of a temp directory: known %v, %d bytes", v.FreeKnown, v.FreeBytes)
	}
}

func TestProbeSaysWhyDockerDoesNotAnswer(t *testing.T) {
	p := Probe(ProbeOptions{StateDir: t.TempDir(), Docker: func(context.Context) error {
		return errors.New("Cannot connect to the Docker daemon")
	}})
	v := p.Read(context.Background())
	if v.DockerOK || !strings.Contains(v.DockerErr, "Cannot connect") {
		t.Errorf("docker: %+v", v)
	}
}

// A Docker that accepts the call and never answers must cost the bound, not the hub: this is the case the pause exists
// for, and a reading that hangs would hold the queue as it was.
func TestProbeBoundsADockerThatHangs(t *testing.T) {
	p := Probe(ProbeOptions{StateDir: t.TempDir(), DockerTimeout: 50 * time.Millisecond, Docker: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}})
	start := time.Now()
	v := p.Read(context.Background())
	if v.DockerOK {
		t.Error("a hung Docker was called healthy")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the reading took %v", d)
	}
}

// The state volume and every git volume count; the git dirs are asked for at each reading, because the hub learns of
// repositories as runs arrive.
func TestProbeAsksForTheGitDirsEachTime(t *testing.T) {
	asked := 0
	p := Probe(ProbeOptions{StateDir: t.TempDir(), Docker: func(context.Context) error { return nil },
		GitDirs: func() []string { asked++; return []string{t.TempDir()} }})
	p.Read(context.Background())
	p.Read(context.Background())
	if asked != 2 {
		t.Errorf("GitDirs asked %d times, want 2", asked)
	}
}
