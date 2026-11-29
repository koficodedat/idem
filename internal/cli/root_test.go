package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/version"
)

func TestVersionCommand(t *testing.T) {
	var out, errOut bytes.Buffer
	code := Execute([]string{"version"}, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if want := "idem " + version.Version + "\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

func TestUnknownCommandIsUsageError(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Execute([]string{"nope"}, &out, &errOut); code != ExitUsage {
		t.Fatalf("exit %d, want %d", code, ExitUsage)
	}
	if !bytes.HasPrefix(errOut.Bytes(), []byte("idem: ")) {
		t.Fatalf("stderr %q lacks the idem: prefix", errOut.String())
	}
}

func TestExitErrorCodePropagates(t *testing.T) {
	root := NewRoot()
	root.AddCommand(&cobra.Command{
		Use: "refuse",
		RunE: func(*cobra.Command, []string) error {
			return &ExitError{Code: ExitRefused, Err: errors.New("no record")}
		},
	})
	var errOut bytes.Buffer
	root.SetArgs([]string{"refuse"})
	root.SetErr(&errOut)
	err := root.Execute()
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != ExitRefused {
		t.Fatalf("got %v, want ExitError code %d", err, ExitRefused)
	}
}

func TestImageInputs(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".idem.yml", "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  inputs: {files: [.nvmrc]}\njobs: {a: {steps: [{run: x}]}}\n")
	write(".nvmrc", "24.19.0\n")
	var out, errOut bytes.Buffer
	if code := Execute([]string{"image", "inputs", "-C", dir}, &out, &errOut); code != ExitOK {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if got := strings.TrimSpace(out.String()); !strings.HasPrefix(got, "sha256:") || len(got) != 71 {
		t.Fatalf("output %q", got)
	}
	write(".idem.yml", "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: x}]}}\n")
	if code := Execute([]string{"image", "inputs", "-C", dir}, &out, &errOut); code != ExitUsage {
		t.Fatalf("no inputs: exit %d, want %d", code, ExitUsage)
	}
}

func TestVerifyNeedsItsEnvironment(t *testing.T) {
	for _, k := range []string{"HEAD_SHA", "EVENT_NAME", "REPO", "GH_TOKEN"} {
		t.Setenv(k, "")
	}
	var out, errOut bytes.Buffer
	if code := Execute([]string{"verify"}, &out, &errOut); code != ExitUsage || !strings.Contains(errOut.String(), "HEAD_SHA is not set") {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
}
