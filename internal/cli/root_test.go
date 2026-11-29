package cli

import (
	"bytes"
	"errors"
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
