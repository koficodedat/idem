// Package config reads the hub's settings, ~/.config/idem/hub.yml (plan 9). They live apart from config.yml because
// 0.4 reads that file strictly and, on a key it does not know, silently runs on the defaults. This loader reports
// every unknown key and the hub refuses to start on it.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// Limits and names.
const (
	DefaultConcurrency = policy.DefaultCap
	MaxConcurrency     = 64
	DefaultKeepDays    = 14
	MaxKeepDays        = 3650
	PolicyFIFO         = "fifo"
	PolicyFair         = "fair"
	DefaultAging       = policy.DefaultAging
	MinAging           = time.Minute
	MaxAging           = 72 * time.Hour
	DefaultPagePort    = 7717
	MinPagePort        = 1024 // below it a port needs privileges
	MaxPagePort        = 65535
	DefaultMinFreeGiB  = 2
	MinMinFreeGiB      = 0.5 // below it a git fetch or an image layer can fill the disk between two readings
	MaxMinFreeGiB      = 4096
)

// Config is the parsed hub.yml.
type Config struct {
	KeepRunning bool   // a newer push does not interrupt a run that already started
	Notify      bool   // a macOS notification at the end of a run
	Concurrency int    // runs the hub works on at once
	Policy      string // "fair" (the order of slice 2: classes, fair share, aging, ETA, progress) or "fifo" (slice 1)
	KeepDays    int    // finished runs older than this are forgotten (run files and event logs)
	// Aging is how long a normal run waits before it goes ahead of fair share. Only `policy: fair` reads it.
	Aging time.Duration
	// Page is the read-only run page on 127.0.0.1 (slice 2b). PagePort is its port. With the page off, no status
	// links to it.
	//
	// The page has no login of its own: anyone who can open a connection to 127.0.0.1 on this machine can read it. On a
	// machine with other users, turn it off (page: false) or set PageToken.
	Page     bool
	PagePort int
	// PageToken makes the hub write a random token to <state>/page-token (0600) and the page ask for it (design 4.10).
	PageToken bool
	// PRComment posts one comment on the pull request of a commit whose run failed, naming the failed jobs. Off by
	// default.
	PRComment bool
	// MinFreeGiB is the free space on the state and git volumes under which the hub starts no runs (design 4.10). It
	// need not be a whole number.
	MinFreeGiB float64
}

// MinFree is MinFreeGiB in bytes.
func (c Config) MinFree() uint64 { return uint64(c.MinFreeGiB * (1 << 30)) }

// Defaults is the config of a machine with no file.
func Defaults() Config {
	return Config{Concurrency: DefaultConcurrency, Policy: PolicyFair, KeepDays: DefaultKeepDays, Aging: DefaultAging,
		Page: true, PagePort: DefaultPagePort, MinFreeGiB: DefaultMinFreeGiB}
}

// Settings turns the config into the knobs the engine takes.
func (c Config) Settings() policy.Settings {
	return policy.Settings{Cap: c.Concurrency, KeepRunning: c.KeepRunning, Fair: c.Policy == PolicyFair, Aging: c.Aging}
}

var knownKeys = []string{"aging", "concurrency", "keep-days", "keep-running", "min-free-gib", "notify", "page", "page-port", "page-token", "policy", "pr-comment"}

// Parse decodes strictly. A key left out takes its default; a key that is not known, or a value of the wrong kind,
// is an error that names it.
func Parse(data []byte) (Config, error) {
	c := Defaults()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		if errors.Is(err, io.EOF) { // empty, or only comments
			return c, nil
		}
		return Config{}, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return Config{}, err
		}
		return Config{}, fmt.Errorf("line %d: only one YAML document is allowed", extra.Line)
	}
	if err := checkKeys(m); err != nil {
		return Config{}, err
	}
	return apply(c, m)
}

func checkKeys(m map[string]any) error {
	var unknown []string
	for k := range m {
		if !isKnown(k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return fmt.Errorf("unknown key %s (known keys: %s)", strings.Join(unknown, ", "), strings.Join(knownKeys, ", "))
}

func isKnown(k string) bool {
	for _, n := range knownKeys {
		if n == k {
			return true
		}
	}
	return false
}

func apply(c Config, m map[string]any) (Config, error) {
	for _, f := range []struct {
		key string
		set func(any) error
	}{
		{"keep-running", func(v any) error { return setBool(&c.KeepRunning, v) }},
		{"notify", func(v any) error { return setBool(&c.Notify, v) }},
		{"concurrency", func(v any) error { return setConcurrency(&c.Concurrency, v) }},
		{"policy", func(v any) error { return setPolicy(&c.Policy, v) }},
		{"aging", func(v any) error { return setAging(&c.Aging, v) }},
		{"keep-days", func(v any) error { return setKeepDays(&c.KeepDays, v) }},
		{"page", func(v any) error { return setBool(&c.Page, v) }},
		{"page-port", func(v any) error { return setPagePort(&c.PagePort, v) }},
		{"page-token", func(v any) error { return setBool(&c.PageToken, v) }},
		{"pr-comment", func(v any) error { return setBool(&c.PRComment, v) }},
		{"min-free-gib", func(v any) error { return setMinFree(&c.MinFreeGiB, v) }},
	} {
		v, ok := m[f.key]
		if !ok {
			continue
		}
		if err := f.set(v); err != nil {
			return Config{}, fmt.Errorf("%s: %w", f.key, err)
		}
	}
	return c, nil
}

func setBool(dst *bool, v any) error {
	b, ok := v.(bool)
	if !ok {
		return fmt.Errorf("%v is not true or false", v)
	}
	*dst = b
	return nil
}

func setConcurrency(dst *int, v any) error {
	n, ok := v.(int)
	if !ok {
		return fmt.Errorf("%v is not a whole number between 1 and %d", v, MaxConcurrency)
	}
	if n < 1 || n > MaxConcurrency {
		return fmt.Errorf("%d is not between 1 and %d", n, MaxConcurrency)
	}
	*dst = n
	return nil
}

func setPagePort(dst *int, v any) error {
	n, ok := v.(int)
	if !ok || n < MinPagePort || n > MaxPagePort {
		return fmt.Errorf("%v is not a whole number between %d and %d", v, MinPagePort, MaxPagePort)
	}
	*dst = n
	return nil
}

// setMinFree takes a whole number or a fraction of GiB, from MinMinFreeGiB to MaxMinFreeGiB. A NaN fails every
// comparison, so the test is written as "not within the range", never as "outside it".
func setMinFree(dst *float64, v any) error {
	var g float64
	switch n := v.(type) {
	case int:
		g = float64(n)
	case float64:
		g = n
	default:
		return fmt.Errorf("%v is not a number of GiB such as 2", v)
	}
	if !(g >= MinMinFreeGiB && g <= MaxMinFreeGiB) {
		return fmt.Errorf("%v is not between %v and %d GiB", v, MinMinFreeGiB, MaxMinFreeGiB)
	}
	*dst = g
	return nil
}

func setKeepDays(dst *int, v any) error {
	n, ok := v.(int)
	if !ok || n < 1 || n > MaxKeepDays {
		return fmt.Errorf("%v is not a whole number of days between 1 and %d", v, MaxKeepDays)
	}
	*dst = n
	return nil
}

func setPolicy(dst *string, v any) error {
	s, ok := v.(string)
	if !ok || (s != PolicyFIFO && s != PolicyFair) {
		return fmt.Errorf("%v is not supported; use %q or %q", v, PolicyFair, PolicyFIFO)
	}
	*dst = s
	return nil
}

func setAging(dst *time.Duration, v any) error {
	s, ok := v.(string)
	if !ok {
		return fmt.Errorf("%v is not a duration such as 30m", v)
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("%q is not a duration such as 30m", s)
	}
	if d < MinAging || d > MaxAging {
		return fmt.Errorf("%s is not between %s and %s", s, MinAging, MaxAging)
	}
	*dst = d
	return nil
}

// Load reads the file at path. A file that does not exist is the defaults; any other error is an error, and it names
// the file.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Defaults(), nil
		}
		return Config{}, err
	}
	c, err := Parse(data)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Path is hub.yml: $IDEM_CONFIG_DIR/hub.yml, else ~/.config/idem/hub.yml. It does not follow XDG_CONFIG_HOME, which
// launchd does not set.
func Path() (string, error) {
	dir, err := paths.ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "hub.yml"), nil
}

// LoadDefault loads the config at Path().
func LoadDefault() (Config, error) {
	p, err := Path()
	if err != nil {
		return Config{}, err
	}
	return Load(p)
}
