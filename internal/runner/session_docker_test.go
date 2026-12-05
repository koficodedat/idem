//go:build docker

package runner

import (
	"context"
	"strings"
	"testing"
)

func TestSessionSharesAWorkspace(t *testing.T) {
	o, out := setup(t, `
  build:
    steps:
      - run: test "$A" = 2 && test "$B" = 3 && mkdir -p dist && echo "<p>hi</p>" > dist/index.html && head -c 4194305 /dev/zero > big
    env: {B: '3'}
  check:
    needs: [build]
    steps:
      - run: grep -q hi dist/index.html && echo again >> dist/index.html
`)
	o.Config.Env = map[string]string{"A": "1"}
	o.Env = map[string]string{"A": "2", "B": "2"}
	ctx := context.Background()
	s, err := Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.RunJobs(ctx, []string{"build"})
	if err != nil || !res.OK {
		s.Close()
		t.Fatalf("%v %+v\n%s", err, res, out)
	}
	b, err := s.ReadFile(ctx, "dist/index.html")
	if err != nil || string(b) != "<p>hi</p>\n" {
		t.Errorf("ReadFile = %q, %v", b, err)
	}
	if bb, err := s.ReadFile(ctx, "big"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("a file over 4 MiB: %d %v", len(bb), err)
	}
	if _, err := s.ReadFile(ctx, "no/such/file"); err == nil {
		t.Error("a missing file read as empty")
	}
	res, err = s.RunJobs(ctx, []string{"check"})
	if err != nil || !res.OK || len(res.Jobs) != 1 || res.Jobs[0].Name != "check" {
		t.Errorf("second batch: %v %+v\n%s", err, res, out)
	}
	if r := s.RunScript(ctx, "run", `grep -q again dist/index.html`); !r.OK {
		t.Errorf("script did not see the workspace: %+v\n%s", r, readLog(t, o.LogDir, r.Name))
	}
	b, err = s.ReadFile(ctx, "dist/index.html")
	if err != nil || string(b) != "<p>hi</p>\nagain\n" {
		t.Errorf("ReadFile after the second batch = %q, %v", b, err)
	}
	s.Close()
	if left := leftovers(t, o.Docker, o.RunID); left != "" {
		t.Errorf("containers or volumes left after Close: %s", left)
	}
}
