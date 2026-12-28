// Package config loads stormo.yaml and stormo.services.yml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lorexoff/stormo/internal/nowait"
)

const (
	ProjectFile  = "stormo.yaml"
	ServicesFile = "stormo.services.yml"

	WeightHeavy   = "heavy"
	WeightLight   = "light"
	RetryNever    = "never"
	LocationLocal = "local"
)

// ErrNoProject means no stormo.yaml exists at or above the directory.
var ErrNoProject = errors.New("no stormo.yaml found: in the folder of the project, stormo init proposes one and stormo init --write saves it")

// Project is a parsed stormo.yaml.
type Project struct {
	// Version is the format of the file: left out, or 1.
	Version *int   `yaml:"version" json:"-"`
	Name    string `yaml:"project" json:"project"`
	// Load splits what the file says under setup into these two.
	Setup        string         `yaml:"-" json:"setup,omitempty"`
	SetupSecrets []string       `yaml:"-" json:"setup_secrets,omitempty"`
	SetupInputs  []string       `yaml:"-" json:"setup_inputs,omitempty"`
	RawSetup     Setup          `yaml:"setup" json:"-"`
	Jobs         map[string]Job `yaml:"jobs" json:"jobs"`
	// CacheDirs are kept from one job to the next, for every job.
	CacheDirs []string `yaml:"cache_dirs" json:"cache_dirs,omitempty"`
	// Snapshot shapes the copy of the tree; a job does not carry it.
	Snapshot Snapshot `yaml:"snapshot" json:"-"`
}

// Snapshot is what of the tree is copied to run a job.
type Snapshot struct {
	Exclude []string `yaml:"exclude"` // patterns of paths to leave out
	// Allow lists tracked files that look like keys and may be copied.
	Allow []string `yaml:"allow"`
}

// Setup is a command that prepares the tree: in the file the command alone, or
// with the names of the secrets it needs and, for that of the project, of the
// files it reads without naming them.
type Setup struct {
	Run     string   `yaml:"run"`
	Secrets []string `yaml:"secrets"`
	Inputs  []string `yaml:"inputs"`
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (s *Setup) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return n.Decode(&s.Run)
	}
	return decodeKeys(n, "Setup", map[string]any{"run": &s.Run, "secrets": &s.Secrets, "inputs": &s.Inputs})
}

// Job describes one unit of work. Exactly one of Run and Suite is set.
type Job struct {
	Run string `yaml:"run" json:"run,omitempty"`
	// Load splits what the file says under setup into these two. This setup gets
	// Secrets too.
	Setup        string   `yaml:"-" json:"setup,omitempty"`
	SetupSecrets []string `yaml:"-" json:"setup_secrets,omitempty"`
	RawSetup     Setup    `yaml:"setup" json:"-"`
	// Secrets names what the node gives the job; values are never in the file.
	Secrets   []string          `yaml:"secrets" json:"secrets,omitempty"`
	Cwd       string            `yaml:"cwd" json:"cwd,omitempty"`
	Weight    string            `yaml:"weight" json:"weight,omitempty"`
	Retry     string            `yaml:"retry" json:"retry,omitempty"`
	Needs     Needs             `yaml:"needs" json:"needs"`
	Env       map[string]string `yaml:"env" json:"env,omitempty"`
	Suite     *Suite            `yaml:"suite" json:"suite,omitempty"`
	CacheDirs []string          `yaml:"cache_dirs" json:"cache_dirs,omitempty"`
	// Shards is in how many parts the client cuts the suite: see Parts. A job
	// that travels has none, so it is not in the JSON.
	Shards    *int          `yaml:"shards" json:"-"`
	Artifacts []string      `yaml:"artifacts" json:"artifacts,omitempty"`
	Timeout   time.Duration `yaml:"timeout" json:"timeout,omitempty"`

	// ProjectSetupSecrets are Project.SetupSecrets, for the setup of the project
	// that travels with the job. Whoever starts or submits the job sets them.
	ProjectSetupSecrets []string `yaml:"-" json:"project_setup_secrets,omitempty"`
	// ProjectSetupInputs are Project.SetupInputs, which travel the same way.
	ProjectSetupInputs []string `yaml:"-" json:"project_setup_inputs,omitempty"`
}

// SecretNames are all the secrets that must be there for the job to start.
func (j Job) SecretNames() []string {
	names := slices.Concat(j.ProjectSetupSecrets, j.SetupSecrets, j.Secrets)
	slices.Sort(names)
	return slices.Compact(names)
}

// Needs is what a node must offer to run the job.
type Needs struct {
	OS       []string          `yaml:"os" json:"os,omitempty"`
	Tools    map[string]string `yaml:"tools" json:"tools,omitempty"`
	Services []string          `yaml:"services" json:"services,omitempty"`
	Devices  []string          `yaml:"devices" json:"devices,omitempty"`
	Location string            `yaml:"location" json:"location,omitempty"`
}

// Suite types.
const (
	SuiteJUnit = "junit"
	SuitePnpm  = "pnpm-packages"
)

// Suite is a test suite whose reports say whether it really ran.
type Suite struct {
	Type string `yaml:"type" json:"type"`
	// Run and Reports belong to junit: the command, and the patterns of the
	// report files it writes, relative to the project root.
	Run     string   `yaml:"run" json:"run,omitempty"`
	Reports []string `yaml:"reports" json:"reports,omitempty"`
	// Rerun is the command of a junit suite that runs only some tests, with
	// {{files}}, {{names}} or {{regex}} in the place of what to run. If it is a
	// package script that joins its arguments, {{files}} is the safe choice.
	Rerun string `yaml:"rerun" json:"rerun,omitempty"`
	// Filter and NoTests belong to pnpm-packages.
	Filter          []string      `yaml:"filter" json:"filter,omitempty"`
	NoTests         []string      `yaml:"no_tests" json:"no_tests,omitempty"`
	RequireExecuted []Requirement `yaml:"require_executed" json:"require_executed,omitempty"`
}

// Requirement is a test that must have run. With pnpm-packages it is a pattern
// of file paths, written as a string; with junit a field and its pattern.
type Requirement struct {
	Field string `yaml:"field" json:"field,omitempty"`
	Match string `yaml:"match" json:"match"`
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (r *Requirement) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return n.Decode(&r.Match)
	}
	return decodeKeys(n, "Requirement", map[string]any{"field": &r.Field, "match": &r.Match})
}

// Services is a parsed stormo.services.yml, which is a Compose file. Compose
// ignores the x-stormo block that declares the variables each service needs.
type Services struct {
	Compose  string
	Names    []string
	Provides map[string][]string
}

// FindRoot walks up from dir to the nearest stormo.yaml.
func FindRoot(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ProjectFile)); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ErrNoProject
		}
		dir = parent
	}
}

// Load reads the project and its optional services file. Maps are never nil
// and defaults are applied. Every job gets the caches of the whole project: they
// share one workspace, and none may delete what another keeps there.
func Load(root string) (*Project, *Services, error) {
	b, err := os.ReadFile(filepath.Join(root, ProjectFile)) //nolint:gosec // G304: fixed file name in the project root
	if err != nil {
		return nil, nil, err
	}
	var p Project
	// A misspelt key would switch a check off without a word.
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(&p); err != nil && !errors.Is(err, io.EOF) { // EOF: nothing in the file
		return nil, nil, fmt.Errorf("%s: %w", ProjectFile, suggest(err))
	}
	var more yaml.Node
	switch err := d.Decode(&more); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return nil, nil, fmt.Errorf("%s: %w", ProjectFile, err)
	case len(more.Content) > 0 && more.Content[0].Tag != "!!null":
		return nil, nil, fmt.Errorf("%s: line %d: a second document, which would be ignored: remove the --- line before it", ProjectFile, more.Line)
	}
	if p.Version != nil && *p.Version != 1 {
		return nil, nil, fmt.Errorf("%s: unknown version %d: write version: 1, or leave the line out", ProjectFile, *p.Version)
	}
	p.Setup, p.SetupSecrets, p.SetupInputs = p.RawSetup.Run, p.RawSetup.Secrets, p.RawSetup.Inputs
	// "./node_modules/" is node_modules: paths are compared as they are.
	for i, dir := range p.CacheDirs {
		p.CacheDirs[i] = path.Clean(dir)
	}
	caches := slices.Clone(p.CacheDirs)
	for _, j := range p.Jobs {
		for i, dir := range j.CacheDirs {
			j.CacheDirs[i] = path.Clean(dir)
		}
		caches = append(caches, j.CacheDirs...)
	}
	slices.Sort(caches)
	caches = slices.Compact(caches)
	for name, j := range p.Jobs {
		j.CacheDirs = caches
		j.ProjectSetupInputs = p.SetupInputs
		j.Setup, j.SetupSecrets = j.RawSetup.Run, j.RawSetup.Secrets
		if j.Weight == "" {
			j.Weight = WeightHeavy
		}
		if j.Env == nil {
			j.Env = map[string]string{}
		}
		p.Jobs[name] = j
	}
	s, err := LoadServices(root)
	if err != nil {
		return nil, nil, err
	}
	return &p, s, nil
}

// LoadServices reads stormo.services.yml, if the project has one.
func LoadServices(root string) (*Services, error) {
	b, err := nowait.ReadFile(filepath.Join(root, ServicesFile))
	if errors.Is(err, os.ErrNotExist) {
		return &Services{Provides: map[string][]string{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var raw struct {
		Stormo struct {
			Provides map[string][]string `yaml:"provides"`
		} `yaml:"x-stormo"`
		Services map[string]yaml.Node `yaml:"services"`
	}
	if err := yaml.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", ServicesFile, err)
	}
	s := &Services{Compose: ServicesFile, Provides: raw.Stormo.Provides}
	if s.Provides == nil {
		s.Provides = map[string][]string{}
	}
	for name := range raw.Services {
		s.Names = append(s.Names, name)
	}
	sort.Strings(s.Names)
	return s, nil
}
