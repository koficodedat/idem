// Package userconfig reads the machine-wide idem settings, ~/.config/idem/config.yml (design §4.8.8): the scheduler
// mode, the load ceiling, the default queue wait and the heavy-lane size. A missing file is the defaults.
package userconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"gopkg.in/yaml.v3"
)

// Mode is how the scheduler behaves (design §4.8.8).
type Mode string

const (
	Off     Mode = "off"
	Observe Mode = "observe"
	Enforce Mode = "enforce"
)

// Defaults (design §4.8.5, §4.8.8; the queue is Proposed until the first report).
const (
	DefaultCeiling   = 85.0
	DefaultQueue     = 15 * time.Minute
	MinCeiling       = 50.0
	MaxCeiling       = 100.0
	DefaultHeavyLane = 1
	MaxHeavyLane     = 8
)

// Config is the parsed user config.
type Config struct {
	Scheduler Mode
	Ceiling   float64 // percent of each pool
	Queue     time.Duration
	// HeavyLane is how many heavy jobs may run at once on this machine, 1 to 8 (design §4.8.8). Read by the scheduler
	// from 0.4. idem 0.3.2 does not know the key: it ignores the whole file and runs on the defaults (observe), so
	// add it only after no 0.3 idem remains.
	HeavyLane int
}

// Defaults is the config of a machine with no file.
func Defaults() Config {
	return Config{Scheduler: Observe, Ceiling: DefaultCeiling, Queue: DefaultQueue, HeavyLane: DefaultHeavyLane}
}

// QueueFor is how long a run may wait for the machine: the repo's limits.queue when it sets one, else this config's.
func (c Config) QueueFor(repo time.Duration) time.Duration {
	if repo > 0 {
		return repo
	}
	return c.Queue
}

type raw struct {
	Scheduler string `yaml:"scheduler"`
	Ceiling   string `yaml:"ceiling"` // a string so "high" is our error, not the decoder's
	Queue     string `yaml:"queue"`
	HeavyLane string `yaml:"heavy-lane"` // a string so "many" is our error, not the decoder's
}

// Parse decodes strictly and applies the defaults to every key left out.
func Parse(data []byte) (Config, error) {
	c := Defaults()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var r raw
	if err := dec.Decode(&r); err != nil {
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
	if r.Scheduler != "" {
		switch m := Mode(r.Scheduler); m {
		case Off, Observe, Enforce:
			c.Scheduler = m
		default:
			return Config{}, fmt.Errorf("scheduler: %q is not off, observe or enforce", r.Scheduler)
		}
	}
	if r.Ceiling != "" {
		v, err := strconv.ParseFloat(r.Ceiling, 64)
		if err != nil {
			return Config{}, fmt.Errorf("ceiling: %q is not a percentage between %v and %v", r.Ceiling, MinCeiling, MaxCeiling)
		}
		if !(v >= MinCeiling && v <= MaxCeiling) {
			return Config{}, fmt.Errorf("ceiling: %v is not between %v and %v", v, MinCeiling, MaxCeiling)
		}
		c.Ceiling = v
	}
	if r.Queue != "" {
		d, err := config.ParseDuration(r.Queue)
		if err != nil {
			return Config{}, fmt.Errorf("queue: %w", err)
		}
		c.Queue = d
	}
	if r.HeavyLane != "" {
		n, err := strconv.Atoi(r.HeavyLane)
		if err != nil {
			return Config{}, fmt.Errorf("heavy-lane: %q is not a whole number between 1 and %d; use 1 on a workstation", r.HeavyLane, MaxHeavyLane)
		}
		if n < 1 || n > MaxHeavyLane {
			return Config{}, fmt.Errorf("heavy-lane: %d is not between 1 and %d; use 1 on a workstation", n, MaxHeavyLane)
		}
		c.HeavyLane = n
	}
	return c, nil
}

// Load reads the file at path. A file that does not exist is the defaults; any other read error is an error.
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

// Path is where the user config lives: $XDG_CONFIG_HOME/idem/config.yml when that is an absolute path, else
// ~/.config/idem/config.yml (also on macOS, matching ~/.local/state/idem).
func Path() (string, error) {
	home, _ := os.UserHomeDir()
	return pathFrom(os.Getenv("XDG_CONFIG_HOME"), home)
}

func pathFrom(xdg, home string) (string, error) {
	if xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "idem", "config.yml"), nil
	}
	if home == "" {
		return "", errors.New("cannot find the home directory for the idem user config")
	}
	return filepath.Join(home, ".config", "idem", "config.yml"), nil
}

// LoadDefault loads the config at Path().
func LoadDefault() (Config, error) {
	p, err := Path()
	if err != nil {
		return Config{}, err
	}
	return Load(p)
}
