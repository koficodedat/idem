// Package config parses and validates .idem.yml (design §3).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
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
	// DefaultHang is the hang window of a job that sets no `hang:` (design §4.8.6).
	DefaultHang = 3 * time.Minute
	// MinHang is the shortest `hang:` a config may set.
	MinHang = 10 * time.Second
	// HangOff is Job.Hang for `hang: off`.
	HangOff time.Duration = -1
)

// Config is a parsed, validated .idem.yml.
type Config struct {
	Version      int
	Idem         string // minimum idem version, semver without "v"
	Image        Image
	Env          map[string]string
	Jobs         map[string]*Job
	JobOrder     []string // job names in file order
	Limits       Limits
	AttestWindow time.Duration
	Retention    time.Duration
	Targets      map[string]*Target // post-deploy targets (design §4.9)
	TargetOrder  []string           // target names in file order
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
	Name       string
	Needs      []string
	Steps      []Step
	Env        map[string]string
	Network    bool
	Live       bool
	PostDeploy bool // runs only inside post-deploy targets (design §4.9)
	Cache      []string
	Artifacts  []string
	Outputs    []string
	Exclusive  string
	Timeout    time.Duration // 0: Limits.Job
	Shm        string
	Weight     *Weight // nil: the memory ask is learned from past runs (design §4.8.4)
	// Heavy pins the job's lane (design §4.8.4): true is heavy, false is light, nil is learned from past runs.
	Heavy *bool
	// Hang is the hang window (design §4.8.6): 0 means DefaultHang, HangOff means no hang detection.
	Hang time.Duration
}

// Weight is what a job asks of the machine: bytes of memory, and cores that 0.4 reads and ignores (design §4.8.4).
type Weight struct { // CPU is 0 when the config sets no cpu
	CPU float64
	Mem int64
}

// Bounds of a declared CPU weight, in cores.
const (
	MinWeightCPU = 0.1
	MaxWeightCPU = 256
)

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
	// Queue is the repo's override of how long a run may wait for the machine (design §4.8.5). 0 means unset:
	// the user config's queue applies (userconfig.Config.QueueFor).
	Queue time.Duration
}

// raw mirrors the YAML; KnownFields rejects anything else.
type raw struct {
	Version      int               `yaml:"version"`
	Idem         string            `yaml:"idem"`
	Image        rawImage          `yaml:"image"`
	Env          map[string]string `yaml:"env"`
	Jobs         yaml.Node         `yaml:"jobs"`
	Limits       rawLimits         `yaml:"limits"`
	AttestWindow string            `yaml:"attest-window"`
	Retention    string            `yaml:"retention"`
	PostDeploy   yaml.Node         `yaml:"post-deploy"`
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
	Run   string `yaml:"run"`
	Job   string `yaml:"job"`
	Queue string `yaml:"queue"`
}

type rawWeight struct {
	CPU *float64 `yaml:"cpu"`
	Mem string   `yaml:"mem"`
}

type rawJob struct {
	Needs      []string          `yaml:"needs"`
	Steps      []rawStep         `yaml:"steps"`
	Uses       string            `yaml:"uses"`
	With       map[string]string `yaml:"with"`
	Env        map[string]string `yaml:"env"`
	Network    bool              `yaml:"network"`
	Live       bool              `yaml:"live"`
	PostDeploy bool              `yaml:"post-deploy"`
	Cache      []string          `yaml:"cache"`
	Artifacts  []string          `yaml:"artifacts"`
	Outputs    []string          `yaml:"outputs"`
	Exclusive  string            `yaml:"exclusive"`
	Timeout    string            `yaml:"timeout"`
	Shm        string            `yaml:"shm"`
	Weight     *rawWeight        `yaml:"weight"`
	Heavy      *bool             `yaml:"heavy"`
	Hang       string            `yaml:"hang"`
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

// Minimum reads only the config's `idem:` minimum, ignoring every other key, or "" when it has none or the file
// does not parse. A config written for a newer idem may use keys this one does not know: reading the minimum first
// lets idem ask for the upgrade instead (design §5).
func Minimum(data []byte) string {
	var v struct {
		Idem string `yaml:"idem"`
	}
	if yaml.Unmarshal(data, &v) != nil {
		return ""
	}
	return v.Idem
}

// Parse decodes strictly, applies defaults and validates.
func Parse(data []byte) (*Config, error) {
	if err := checkShape(data); err != nil {
		return nil, err
	}
	var r raw
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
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
		Jobs: map[string]*Job{},
	}
	var err error
	if c.Limits.Run, err = durationOr(r.Limits.Run, DefaultRunLimit, "limits.run"); err != nil {
		return nil, err
	}
	if c.Limits.Job, err = durationOr(r.Limits.Job, DefaultJobLimit, "limits.job"); err != nil {
		return nil, err
	}
	if c.Limits.Queue, err = durationOr(r.Limits.Queue, 0, "limits.queue"); err != nil {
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
	if err := decodeTargets(&r.PostDeploy, c); err != nil {
		return nil, err
	}
	if err := validate(c); err != nil {
		return nil, err
	}
	return c, nil
}

func decodeJobs(node *yaml.Node, c *Config) error {
	if node.Kind == 0 || (node.Kind == yaml.MappingNode && len(node.Content) == 0) {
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
			Name: name, Needs: rj.Needs, Env: rj.Env, Network: rj.Network, Live: rj.Live, PostDeploy: rj.PostDeploy,
			Cache: rj.Cache, Artifacts: rj.Artifacts, Outputs: rj.Outputs, Exclusive: rj.Exclusive,
			Shm: rj.Shm, Heavy: rj.Heavy,
		}
		if rj.Hang == "off" {
			j.Hang = HangOff
		} else if rj.Hang != "" {
			d, err := ParseDuration(rj.Hang)
			if err != nil {
				return fmt.Errorf("jobs.%s.hang: %w; use a duration like 3m, or off", name, err)
			}
			j.Hang = d
		}
		if j.Shm == "" {
			j.Shm = DefaultShm
		}
		if rj.Weight != nil {
			w, err := parseWeight(rj.Weight)
			if err != nil {
				return fmt.Errorf("jobs.%s.weight%w", name, err)
			}
			j.Weight = w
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

// checkShape rejects what strict decoding alone lets through: an empty file, more than one YAML document,
// anchors and aliases (they would also break per-job strict decoding), and null values in lists or as a job.
func checkShape(data []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("empty config")
		}
		return err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return fmt.Errorf("line %d: only one YAML document is allowed", extra.Line)
	}
	var walk func(n *yaml.Node, inSeq bool, path string) error
	walk = func(n *yaml.Node, inSeq bool, path string) error {
		if n.Anchor != "" || n.Kind == yaml.AliasNode {
			return fmt.Errorf("line %d: anchors and aliases are not supported in %s", n.Line, FileName)
		}
		if inSeq && n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
			return fmt.Errorf("line %d: %s: empty list item", n.Line, path)
		}
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				if err := walk(c, false, path); err != nil {
					return err
				}
			}
		case yaml.SequenceNode:
			for _, c := range n.Content {
				if err := walk(c, true, path); err != nil {
					return err
				}
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				p := strings.TrimPrefix(path+"."+k.Value, ".")
				if strings.Count(p, ".") == 1 && strings.HasPrefix(p, "jobs.") && v.Tag == "!!null" {
					return fmt.Errorf("line %d: %s: a job needs steps or uses", v.Line, p)
				}
				if err := walk(k, false, p); err != nil {
					return err
				}
				if err := walk(v, false, p); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(&doc, false, "")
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

// parseWeight validates a declared weight. Its errors start with the field suffix (": ..." or ".cpu: ..."), so the
// caller prefixes the job path.
func parseWeight(r *rawWeight) (*Weight, error) {
	if r.Mem == "" {
		return nil, errors.New(": mem is required (for example weight: {mem: 4g})")
	}
	var cpu float64 // 0: not declared
	if r.CPU != nil {
		if !(*r.CPU >= MinWeightCPU && *r.CPU <= MaxWeightCPU) {
			return nil, fmt.Errorf(".cpu: %v is not between %v and %v", *r.CPU, MinWeightCPU, MaxWeightCPU)
		}
		cpu = *r.CPU
	}
	mem, err := ParseSize(r.Mem)
	if err != nil {
		return nil, fmt.Errorf(".mem: %w", err)
	}
	return &Weight{CPU: cpu, Mem: mem}, nil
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
