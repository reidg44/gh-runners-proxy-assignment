package config

import (
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/reidg44/gh-runners-proxy-assignment/internal/units"
	"gopkg.in/yaml.v3"
)

// Gate defaults, applied when the gate section omits them.
const (
	DefaultGateListenAddr  = ":8081"
	DefaultGateWaitTimeout = 180 * time.Second
)

// Config is the top-level configuration.
type Config struct {
	GitHub         GitHubConfig        `yaml:"github"`
	Runner         RunnerConfig        `yaml:"runner"`
	Profiles       map[string]*Profile `yaml:"profiles"`
	DefaultProfile string              `yaml:"default_profile"`
	Proxy          ProxyConfig         `yaml:"proxy"`
	Adaptive       AdaptiveConfig      `yaml:"adaptive"`
	Gate           GateConfig          `yaml:"gate"`

	// OrderedProfiles is populated after loading for deterministic matching.
	OrderedProfiles []NamedProfile `yaml:"-"`
}

type GitHubConfig struct {
	RepositoryURL string `yaml:"repository_url"`
	ScaleSetName  string `yaml:"scale_set_name"`
	RunnerLabel   string `yaml:"runner_label"`
	RunnerGroup   string `yaml:"runner_group"`
}

type RunnerConfig struct {
	Image      string `yaml:"image"`
	MaxRunners int    `yaml:"max_runners"`
	WorkFolder string `yaml:"work_folder"`
	// HostCapacity caps the summed CPU/memory limits of all runners. When
	// set, the job-start gate waits for room before growing a container.
	// Unset means no cap: profile limits are ceilings, not reservations, so
	// they normally add up to more than the host has.
	HostCapacity *HostCapacity `yaml:"host_capacity"`
}

// HostCapacity is the allocatable CPU and memory for all runners together.
type HostCapacity struct {
	CPUs   string `yaml:"cpus"`
	Memory string `yaml:"memory"`
}

// GateConfig configures the job-start gate: a runner hook holds each job
// before its first step until the listener has resized the container to the
// job GitHub actually assigned.
type GateConfig struct {
	Enabled     bool          `yaml:"enabled"`
	ListenAddr  string        `yaml:"listen_addr"`
	WaitTimeout time.Duration `yaml:"wait_timeout"`
}

type Profile struct {
	CPUs          string   `yaml:"cpus"`
	Memory        string   `yaml:"memory"`
	MatchPatterns []string `yaml:"match_patterns"`
	MaxCPUs       string   `yaml:"max_cpus"`
	MaxMemory     string   `yaml:"max_memory"`
}

type ProxyConfig struct {
	ListenAddr string `yaml:"listen_addr"`
}

type AdaptiveConfig struct {
	Enabled            bool    `yaml:"enabled"`
	DBPath             string  `yaml:"db_path"`
	ScaleUpThreshold   float64 `yaml:"scale_up_threshold"`
	ScaleDownThreshold float64 `yaml:"scale_down_threshold"`
	ScaleFactor        float64 `yaml:"scale_factor"`
	HistoryWindow      int     `yaml:"history_window"`
	MaxCPUs            string  `yaml:"max_cpus"`
	MaxMemory          string  `yaml:"max_memory"`
}

// NamedProfile pairs a profile name with its definition for ordered iteration.
type NamedProfile struct {
	Name    string
	Profile *Profile
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	cfg.buildOrderedProfiles()
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Gate.ListenAddr == "" {
		c.Gate.ListenAddr = DefaultGateListenAddr
	}
	if c.Gate.WaitTimeout == 0 {
		c.Gate.WaitTimeout = DefaultGateWaitTimeout
	}
}

func (c *Config) validate() error {
	if c.GitHub.RepositoryURL == "" {
		return fmt.Errorf("github.repository_url is required")
	}
	if c.GitHub.ScaleSetName == "" {
		return fmt.Errorf("github.scale_set_name is required")
	}
	if c.GitHub.RunnerLabel == "" {
		return fmt.Errorf("github.runner_label is required")
	}
	if c.Runner.Image == "" {
		return fmt.Errorf("runner.image is required")
	}
	if c.Runner.MaxRunners <= 0 {
		return fmt.Errorf("runner.max_runners must be positive")
	}
	if len(c.Profiles) == 0 {
		return fmt.Errorf("at least one profile is required")
	}
	if c.DefaultProfile == "" {
		return fmt.Errorf("default_profile is required")
	}
	if _, ok := c.Profiles[c.DefaultProfile]; !ok {
		return fmt.Errorf("default_profile %q does not reference an existing profile", c.DefaultProfile)
	}
	for name, p := range c.Profiles {
		if len(p.MatchPatterns) == 0 {
			return fmt.Errorf("profile %q must have at least one match_pattern", name)
		}
		if p.CPUs == "" {
			return fmt.Errorf("profile %q must specify cpus", name)
		}
		if p.Memory == "" {
			return fmt.Errorf("profile %q must specify memory", name)
		}
		if err := validateProfileUnits(name, p); err != nil {
			return err
		}
	}
	if c.Gate.Enabled && c.Gate.WaitTimeout <= 0 {
		return fmt.Errorf("gate.wait_timeout must be positive")
	}
	if hc := c.Runner.HostCapacity; hc != nil {
		if err := c.validateHostCapacity(hc); err != nil {
			return err
		}
	}
	if c.Proxy.ListenAddr == "" {
		return fmt.Errorf("proxy.listen_addr is required")
	}
	if c.Adaptive.Enabled {
		if c.Adaptive.ScaleUpThreshold <= 0 || c.Adaptive.ScaleUpThreshold > 1 {
			return fmt.Errorf("adaptive.scale_up_threshold must be between 0 and 1")
		}
		if c.Adaptive.ScaleDownThreshold < 0 || c.Adaptive.ScaleDownThreshold >= c.Adaptive.ScaleUpThreshold {
			return fmt.Errorf("adaptive.scale_down_threshold must be >= 0 and less than scale_up_threshold")
		}
		if c.Adaptive.ScaleFactor <= 1 {
			return fmt.Errorf("adaptive.scale_factor must be greater than 1")
		}
		if c.Adaptive.HistoryWindow <= 0 {
			return fmt.Errorf("adaptive.history_window must be positive")
		}
	}
	return nil
}

// validateProfileUnits checks that a profile's resource strings parse.
func validateProfileUnits(name string, p *Profile) error {
	if _, err := units.ParseCPU(p.CPUs); err != nil {
		return fmt.Errorf("profile %q cpus: %w", name, err)
	}
	if _, err := units.ParseMemory(p.Memory); err != nil {
		return fmt.Errorf("profile %q memory: %w", name, err)
	}
	if p.MaxCPUs != "" {
		if _, err := units.ParseCPU(p.MaxCPUs); err != nil {
			return fmt.Errorf("profile %q max_cpus: %w", name, err)
		}
	}
	if p.MaxMemory != "" {
		if _, err := units.ParseMemory(p.MaxMemory); err != nil {
			return fmt.Errorf("profile %q max_memory: %w", name, err)
		}
	}
	return nil
}

// validateHostCapacity checks that host_capacity parses and that every
// profile's baseline and ceiling fit inside it: a single runner that can
// never fit would wait at the gate until it times out.
func (c *Config) validateHostCapacity(hc *HostCapacity) error {
	capCPU, err := units.ParseCPU(hc.CPUs)
	if err != nil || capCPU <= 0 {
		return fmt.Errorf("runner.host_capacity.cpus must be a positive CPU count (got %q)", hc.CPUs)
	}
	capMem, err := units.ParseMemory(hc.Memory)
	if err != nil || capMem <= 0 {
		return fmt.Errorf("runner.host_capacity.memory must be a positive size (got %q)", hc.Memory)
	}
	for name, p := range c.Profiles {
		for _, v := range []string{p.CPUs, p.MaxCPUs} {
			if v == "" {
				continue
			}
			if n, _ := units.ParseCPU(v); n > capCPU {
				return fmt.Errorf("profile %q CPU limit %s exceeds runner.host_capacity.cpus %s", name, v, hc.CPUs)
			}
		}
		for _, v := range []string{p.Memory, p.MaxMemory} {
			if v == "" {
				continue
			}
			if n, _ := units.ParseMemory(v); n > capMem {
				return fmt.Errorf("profile %q memory limit %s exceeds runner.host_capacity.memory %s", name, v, hc.Memory)
			}
		}
	}
	return nil
}

// Capacity returns host_capacity as NanoCPUs and bytes; zero values (no
// host_capacity) mean unlimited. Values were validated at load.
func (c *Config) Capacity() (nanoCPUs, memoryBytes int64) {
	if c.Runner.HostCapacity == nil {
		return 0, 0
	}
	nanoCPUs, _ = units.ParseCPU(c.Runner.HostCapacity.CPUs)
	memoryBytes, _ = units.ParseMemory(c.Runner.HostCapacity.Memory)
	return nanoCPUs, memoryBytes
}

func (c *Config) buildOrderedProfiles() {
	names := make([]string, 0, len(c.Profiles))
	for name := range c.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)

	c.OrderedProfiles = make([]NamedProfile, 0, len(names))
	for _, name := range names {
		c.OrderedProfiles = append(c.OrderedProfiles, NamedProfile{
			Name:    name,
			Profile: c.Profiles[name],
		})
	}
}
