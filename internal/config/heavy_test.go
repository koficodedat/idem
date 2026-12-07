package config

import (
	"strings"
	"testing"
	"time"
)

func TestHeavyAndHang(t *testing.T) {
	c, err := Parse([]byte(head + `jobs:
  a: {heavy: true, hang: 5m, steps: [{run: x}]}
  b: {heavy: false, hang: off, steps: [{run: x}]}
  c: {steps: [{run: x}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if h := c.Jobs["a"].Heavy; h == nil || !*h {
		t.Errorf("a.Heavy = %v, want true", h)
	}
	if h := c.Jobs["b"].Heavy; h == nil || *h {
		t.Errorf("b.Heavy = %v, want false", h)
	}
	if c.Jobs["c"].Heavy != nil {
		t.Errorf("c.Heavy = %v, want nil", c.Jobs["c"].Heavy)
	}
	for name, want := range map[string]time.Duration{"a": 5 * time.Minute, "b": HangOff, "c": 0} {
		if got := c.Jobs[name].Hang; got != want {
			t.Errorf("%s.Hang = %v, want %v", name, got, want)
		}
	}
	if HangOff != -1 || DefaultHang != 3*time.Minute {
		t.Errorf("HangOff = %v, DefaultHang = %v", HangOff, DefaultHang)
	}
}

func TestHangErrors(t *testing.T) {
	for _, tc := range []struct{ hang, want string }{
		{"1s", "jobs.a.hang: 1s is shorter than 10s"},
		{"9s", "jobs.a.hang"},
		{"soon", "jobs.a.hang"},
		{"0", "jobs.a.hang"},
	} {
		_, err := Parse([]byte(head + "jobs: {a: {hang: " + tc.hang + ", steps: [{run: x}]}}\n"))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("hang %s: err = %v, want it to contain %q", tc.hang, err, tc.want)
		}
	}
	if _, err := Parse([]byte(head + "jobs: {a: {hang: 10s, steps: [{run: x}]}}\n")); err != nil {
		t.Errorf("hang 10s: %v", err)
	}
}

func TestHangErrorSaysWhatToDo(t *testing.T) {
	_, err := Parse([]byte(head + "jobs: {a: {hang: 1s, steps: [{run: x}]}}\n"))
	if err == nil || !strings.Contains(err.Error(), "use 10s or longer, or off") {
		t.Errorf("err = %v", err)
	}
}

func TestHeavyMustBeBool(t *testing.T) {
	_, err := Parse([]byte(head + "jobs: {a: {heavy: maybe, steps: [{run: x}]}}\n"))
	if err == nil || !strings.Contains(err.Error(), "jobs.a") {
		t.Errorf("err = %v", err)
	}
}
