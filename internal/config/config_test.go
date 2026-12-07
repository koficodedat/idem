package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExampleParses(t *testing.T) {
	c, err := Load("testdata/example.yml")
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{"install", "check", "typecheck", "unit", "build", "e2e", "audit", "secrets"}
	if !slices.Equal(c.JobOrder, wantOrder) {
		t.Errorf("JobOrder = %v, want %v", c.JobOrder, wantOrder)
	}
	if c.Limits.Run != 9*time.Minute || c.Limits.Job != 5*time.Minute {
		t.Errorf("limits = %+v", c.Limits)
	}
	if c.AttestWindow != DefaultAttestWindow || c.Retention != DefaultRetention {
		t.Errorf("defaults: attest %s retention %s", c.AttestWindow, c.Retention)
	}
	if !c.Image.Pinned() || len(c.Image.Platforms) != 2 {
		t.Errorf("image not pinned: %+v", c.Image)
	}
	e2e := c.Jobs["e2e"]
	if e2e.Timeout != 7*time.Minute || e2e.Exclusive != "e2e" || e2e.Shm != "1g" {
		t.Errorf("e2e = %+v", e2e)
	}
	if got := c.Jobs["secrets"].Steps; len(got) != 1 || got[0].Uses != "idem/secrets" {
		t.Errorf("secrets steps = %+v", got)
	}
	if !c.Jobs["audit"].Live || c.Jobs["check"].Live {
		t.Error("live flags wrong")
	}
	if c.Jobs["check"].Shm != DefaultShm {
		t.Errorf("default shm = %q", c.Jobs["check"].Shm)
	}
	if !slices.Equal(c.Jobs["build"].Outputs, []string{"dist/"}) {
		t.Errorf("outputs = %v", c.Jobs["build"].Outputs)
	}
}

const head = "version: 1\nimage: {ref: ghcr.io/o/r-ci}\n"

func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, want string
	}{
		{"unknown top key", head + "jobs: {a: {steps: [{run: x}]}}\nextra: 1\n", "field extra not found"},
		{"unknown job key", head + "jobs: {a: {steps: [{run: x}], nope: 1}}\n", "field nope not found"},
		{"unknown step key", head + "jobs: {a: {steps: [{run: x, shell: bash}]}}\n", "field shell not found"},
		{"version 2", "version: 2\nimage: {ref: ghcr.io/o/r}\njobs: {a: {steps: [{run: x}]}}\n", "version: must be 1"},
		{"no jobs", head, "at least one job"},
		{"empty", "", "empty config"},
		{"cycle", head + "jobs:\n  a: {needs: [b], steps: [{run: x}]}\n  b: {needs: [a], steps: [{run: x}]}\n", "cycle: a → b → a"},
		{"unknown need", head + "jobs: {a: {needs: [zz], steps: [{run: x}]}}\n", `unknown job "zz"`},
		{"self need", head + "jobs: {a: {needs: [a], steps: [{run: x}]}}\n", "can't need itself"},
		{"non-live needs live", head + "jobs:\n  l: {live: true, steps: [{run: x}]}\n  a: {needs: [l], steps: [{run: x}]}\n", "can't need live job"},
		{"cache without network", head + "jobs: {a: {cache: [/c], steps: [{run: x}]}}\n", "cache is only allowed on network jobs"},
		{"run and uses", head + "jobs: {a: {steps: [{run: x, uses: idem/secrets}]}}\n", "exactly one of run or uses"},
		{"neither run nor uses", head + "jobs: {a: {steps: [{env: {A: b}}]}}\n", "exactly one of run or uses"},
		{"unknown builtin", head + "jobs: {a: {uses: actions/checkout@v4}}\n", "unknown built-in"},
		{"uses and steps", head + "jobs: {a: {uses: idem/secrets, steps: [{run: x}]}}\n", "either uses or steps"},
		{"no steps", head + "jobs: {a: {needs: []}}\n", "needs steps or uses"},
		{"bad job name", head + "jobs: {Build: {steps: [{run: x}]}}\n", "job names use"},
		{"bad index digest", head[:11] + "image: {ref: ghcr.io/o/r, index: sha256:abc, platforms: {linux/arm64: sha256:abc}}\njobs: {a: {steps: [{run: x}]}}\n", "not sha256:<64 hex>"},
		{"ref with digest", "version: 1\nimage: {ref: 'ghcr.io/o/r@sha256:aa'}\njobs: {a: {steps: [{run: x}]}}\n", "without tag or digest"},
		{"ref with tag", "version: 1\nimage: {ref: 'ghcr.io/o/r:latest'}\njobs: {a: {steps: [{run: x}]}}\n", "without tag or digest"},
		{"missing ref", "version: 1\njobs: {a: {steps: [{run: x}]}}\n", "image.ref: required"},
		{"bad platform", "version: 1\nimage: {ref: ghcr.io/o/r, index: sha256:" + strings.Repeat("a", 64) + ", platforms: {windows/amd64: sha256:" + strings.Repeat("a", 64) + "}}\njobs: {a: {steps: [{run: x}]}}\n", "not linux/amd64 or linux/arm64"},
		{"retention below window", head + "attest-window: 48h\nretention: 1d\njobs: {a: {steps: [{run: x}]}}\n", "retention (24h0m0s) must be at least attest-window (48h0m0s)"},
		{"bad duration", head + "limits: {run: forever}\njobs: {a: {steps: [{run: x}]}}\n", `limits.run: invalid duration "forever"`},
		{"bad idem version", head + "idem: latest\njobs: {a: {steps: [{run: x}]}}\n", "not a semver"},
		{"proxy with credentials", head + "env: {HTTPS_PROXY: 'http://u:p@proxy:3128'}\njobs: {a: {steps: [{run: x}]}}\n", "proxy URLs with credentials"},
		{"step proxy with credentials", head + "jobs: {a: {steps: [{run: x, env: {http_proxy: 'http://u:p@h'}}]}}\n", "proxy URLs with credentials"},
		{"bad shm", head + "jobs: {a: {shm: lots, steps: [{run: x}]}}\n", "not a size"},
		{"second document", head + "jobs: {a: {steps: [{run: x}]}}\n---\nbogus: 1\n", "only one YAML document"},
		{"empty jobs", head + "jobs: {}\n", "at least one job"},
		{"null need", head + "jobs: {a: {needs: [~], steps: [{run: x}]}}\n", "empty list item"},
		{"null step", head + "jobs: {a: {steps: [{run: x}, ~]}}\n", "empty list item"},
		{"null job", head + "jobs:\n  a:\n", "a job needs steps or uses"},
		{"anchor", head + "env: &e {A: b}\njobs: {a: {env: *e, steps: [{run: x}]}}\n", "anchors and aliases are not supported"},
		{"proxy creds without scheme", head + "env: {HTTPS_PROXY: 'user:pass@proxy:8080'}\njobs: {a: {steps: [{run: x}]}}\n", "proxy URLs with credentials"},
		{"proxy creds scheme-relative", head + "env: {HTTPS_PROXY: '//user:pass@proxy:8080'}\njobs: {a: {steps: [{run: x}]}}\n", "proxy URLs with credentials"},
		{"ca in repo config", head + "ca: /Users/me/.ssh/id_rsa\njobs: {a: {steps: [{run: x}]}}\n", "field ca not found"},
		{"output escapes", head + "jobs: {a: {outputs: [../x], steps: [{run: x}]}}\n", "relative path inside the workspace"},
		{"absolute artifact", head + "jobs: {a: {artifacts: [/etc], steps: [{run: x}]}}\n", "relative path inside the workspace"},
		{"relative cache", head + "jobs: {a: {network: true, cache: [store], steps: [{run: x}]}}\n", "absolute container path"},
		{"with on run step", head + "jobs: {a: {steps: [{run: x, with: {a: b}}]}}\n", "with is only allowed next to uses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestProxyWithoutCredentialsAllowed(t *testing.T) {
	for _, v := range []string{"http://proxy:3128", "proxy.internal:3128", "localhost,.example.com"} {
		if _, err := Parse([]byte(head + "env: {HTTPS_PROXY: '" + v + "', NO_PROXY: '" + v + "'}\njobs: {a: {steps: [{run: x}]}}\n")); err != nil {
			t.Errorf("%q rejected: %v", v, err)
		}
	}
}

func TestUnpinnedImageIsValid(t *testing.T) {
	c, err := Parse([]byte(head + "jobs: {a: {steps: [{run: x}]}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Image.Pinned() {
		t.Error("image without digests reported pinned")
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"90s": 90 * time.Second, "7m": 7 * time.Minute, "24h": 24 * time.Hour, "30d": 30 * 24 * time.Hour,
	} {
		if got, err := ParseDuration(in); err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "0s", "-1m", "1.5d", "d", "0d", "soon", "200000d", "213504d"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) succeeded", bad)
		}
	}
}

// Minimum reads `idem:` alone, so a config with keys this idem does not know still names the idem it needs.
func TestMinimumReadsOnlyTheIdemKey(t *testing.T) {
	for _, c := range []struct{ yaml, want string }{
		{"version: 1\nidem: 99.0.0\njobs: {a: {later: true, steps: [{run: x}]}}\n", "99.0.0"},
		{"version: 1\njobs: {a: {steps: [{run: x}]}}\n", ""},
		{"idem: [", ""},
	} {
		if got := Minimum([]byte(c.yaml)); got != c.want {
			t.Errorf("Minimum(%q) = %q, want %q", c.yaml, got, c.want)
		}
	}
}
