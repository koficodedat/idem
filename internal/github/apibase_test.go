package github

import (
	"strings"
	"testing"
)

// IDEM_GITHUB_API points idem at another API: tests, or a GitHub Enterprise Server. The token goes with every request,
// so only https is allowed, and http only for this machine.
func TestAPIBaseFromEnv(t *testing.T) {
	for _, c := range []struct {
		env, want, err string
	}{
		{"", "", ""},
		{"https://ghe.example.com/api/v3", "https://ghe.example.com/api/v3", ""},
		{"http://localhost:8080", "http://localhost:8080", ""},
		{"http://127.0.0.1:9", "http://127.0.0.1:9", ""},
		{"http://[::1]:9", "http://[::1]:9", ""},
		{"http://ghe.example.com", "", "must use https"},
		{"ftp://localhost", "", "must use https"},
		{"not a url", "", "is not a URL"},
		{"https://", "", "is not a URL"},
	} {
		t.Setenv("IDEM_GITHUB_API", c.env)
		got, err := APIBaseFromEnv()
		if c.err == "" && (err != nil || got != c.want) {
			t.Errorf("%q: got %q, %v, want %q", c.env, got, err, c.want)
		}
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err) || !strings.Contains(err.Error(), "IDEM_GITHUB_API")) {
			t.Errorf("%q: err %v, want one with %q", c.env, err, c.err)
		}
	}
}
