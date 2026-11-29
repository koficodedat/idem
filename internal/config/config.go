// Package config parses and validates .idem.yml (design §3).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// FileName is the config file at the repository root.
const FileName = ".idem.yml"

// Defaults (design §3, plan Global Constraints).
const (
	DefaultRunLimit     = 9 * time.Minute
	DefaultJobLimit     = 5 * time.Minute
	DefaultAttestWindow = 24 * time.Hour
	DefaultRetention    = 30 * 24 * time.Hour
	DefaultShm          = "1g"
)

// Config is a parsed, validated .idem.yml.
type Config struct {
	Version      int
	Idem         string // minimum idem version, semver without "v"
	Image        Image
	Env          map[string]string
	CA           string
	Jobs         map[string]*Job
	JobOrder     []string // job names in file order
	Limits       Limits
	AttestWindow time.Duration
	Retention    time.Duration
}

// Image pins the gate image (design §4.2, §8).
type Image struct {
	Ref        string
	Inputs     Inputs
	InputsHash string
	Index      string
	Platforms  map[string]string // "linux/arm64" -> "sha256:..."
}

// Pinned reports whether `idem image bump` has written the digests.
func (i Image) Pinned() bool { return i.Index != "" && len(i.Platforms) > 0 }

// Inputs are what the image is built from (design §8).
type Inputs struct {
	Files            []string
	PackageJSON      []string
	LockfilePackages []string
}

// Job is one job of the DAG.
type Job struct {
	Name      string
	Needs     []string
	Steps     []Step
	Env       map[string]string
	Network   bool
	Live      bool
	Cache     []string
	Artifacts []string
	Outputs   []string
	Exclusive string
	Timeout   time.Duration // 0: Limits.Job
	Shm       string
}

// Step runs a shell line or an idem built-in.
type Step struct {
	Run  string
	Uses string
	With map[string]string
	Env  map[string]string
}

// Limits are the run-wide and default per-job time limits.
type Limits struct {
	Run time.Duration
	Job time.Duration
}

// raw mirrors the YAML; KnownFields rejects anything else.
type raw struct {
	Version      int               `yaml:"version"`
	Idem         string            `yaml:"idem"`
	Image        rawImage          `yaml:"image"`
	Env          map[string]string `yaml:"env"`
	CA           string            `yaml:"ca"`
	Jobs         yaml.Node         `yaml:"jobs"`
	Limits       rawLimits         `yaml:"limits"`
	AttestWindow string            `yaml:"attest-window"`
	Retention    string            `yaml:"retention"`
}

type rawImage struct {
	Ref        string            `yaml:"ref"`
	Inputs     rawInputs         `yaml:"inputs"`
	InputsHash string            `yaml:"inputs-hash"`
	Index      string            `yaml:"index"`
	Platforms  map[string]string `yaml:"platforms"`
}

type rawInputs struct {
	Files            []string `yaml:"files"`
	PackageJSON      []string `yaml:"package-json"`
	LockfilePackages []string `yaml:"lockfile-packages"`
}

type rawLimits struct {
	Run string `yaml:"run"`
	Job string `yaml:"job"`
}

type rawJob struct {
	Needs     []string          `yaml:"needs"`
	Steps     []rawStep         `yaml:"steps"`
	Uses      string            `yaml:"uses"`
	With      map[string]string `yaml:"with"`
	Env       map[string]string `yaml:"env"`
	Network   bool              `yaml:"network"`
	Live      bool              `yaml:"live"`
	Cache     []string          `yaml:"cache"`
	Artifacts []string          `yaml:"artifacts"`
	Outputs   []string          `yaml:"outputs"`
	Exclusive string            `yaml:"exclusive"`
	Timeout   string            `yaml:"timeout"`
	Shm       string            `yaml:"shm"`
}

type rawStep struct {
	Run  string            `yaml:"run"`
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

// Load reads and parses the config at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse decodes strictly, applies defaults and validates.
func Parse(data []byte) (*Config, error) {
	var r raw
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("empty config")
		}
		return nil, err
	}
	c := &Config{
		Version: r.Version,
		Idem:    r.Idem,
		Image: Image{
			Ref:        r.Image.Ref,
			InputsHash: r.Image.InputsHash,
			Index:      r.Image.Index,
			Platforms:  r.Image.Platforms,
			Inputs: Inputs{
				Files:            r.Image.Inputs.Files,
				PackageJSON:      r.Image.Inputs.PackageJSON,
				LockfilePackages: r.Image.Inputs.LockfilePackages,
			},
		},
		Env:  r.Env,
		CA:   r.CA,
		Jobs: map[string]*Job{},
	}
	var err error
	if c.Limits.Run, err = durationOr(r.Limits.Run, DefaultRunLimit, "limits.run"); err != nil {
		return nil, err
	}
	if c.Limits.Job, err = durationOr(r.Limits.Job, DefaultJobLimit, "limits.job"); err != nil {
		return nil, err
	}
	if c.AttestWindow, err = durationOr(r.AttestWindow, DefaultAttestWindow, "attest-window"); err != nil {
		return nil, err
	}
	if c.Retention, err = durationOr(r.Retention, DefaultRetention, "retention"); err != nil {
		return nil, err
	}
	if err := decodeJobs(&r.Jobs, c); err != nil {
		return nil, err
	}
	if err := validate(c); err != nil {
		return nil, err
	}
	return c, nil
}

func decodeJobs(node *yaml.Node, c *Config) error {
	if node.Kind == 0 {
		return errors.New("jobs: at least one job is required")
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("jobs: line %d: must be a mapping of job names", node.Line)
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		name := node.Content[i].Value
		var rj rawJob
		if err := decodeStrict(node.Content[i+1], &rj); err != nil {
			return fmt.Errorf("jobs.%s: %w", name, err)
		}
		if _, dup := c.Jobs[name]; dup {
			return fmt.Errorf("jobs.%s: defined twice", name)
		}
		j := &Job{
			Name: name, Needs: rj.Needs, Env: rj.Env, Network: rj.Network, Live: rj.Live,
			Cache: rj.Cache, Artifacts: rj.Artifacts, Outputs: rj.Outputs, Exclusive: rj.Exclusive,
			Shm: rj.Shm,
		}
		if j.Shm == "" {
			j.Shm = DefaultShm
		}
		if rj.Timeout != "" {
			d, err := ParseDuration(rj.Timeout)
			if err != nil {
				return fmt.Errorf("jobs.%s.timeout: %w", name, err)
			}
			j.Timeout = d
		}
		switch {
		case rj.Uses != "" && len(rj.Steps) > 0:
			return fmt.Errorf("jobs.%s: use either uses or steps, not both", name)
		case rj.Uses != "":
			j.Steps = []Step{{Uses: rj.Uses, With: rj.With}}
		default:
			if len(rj.With) > 0 {
				return fmt.Errorf("jobs.%s: with is only allowed next to uses", name)
			}
			for _, s := range rj.Steps {
				j.Steps = append(j.Steps, Step(s))
			}
		}
		c.Jobs[name] = j
		c.JobOrder = append(c.JobOrder, name)
	}
	return nil
}

// decodeStrict decodes a node with unknown fields rejected (Node.Decode ignores KnownFields).
func decodeStrict(n *yaml.Node, v any) error {
	data, err := yaml.Marshal(n)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	return dec.Decode(v)
}

func durationOr(s string, def time.Duration, field string) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	d, err := ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return d, nil
}
