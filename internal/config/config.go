// Package config reads gate's per-project configuration.
//
// A project's manifests are its config for WHAT to run, and internal/detect
// reads them. What they cannot express is a check detection could never infer
// -- an e2e suite, a migration check -- or an order one gate needs against
// another.
//
// Config therefore ADDS and OVERRIDES, and never replaces. Detection always
// runs, so `--list` keeps answering why each gate is there, and a config file
// cannot remove a gate a project genuinely has.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/fsutil"
	"github.com/pelletier/go-toml/v2"
)

// ProjectFile is the per-project configuration, found from the DETECTED
// project root -- which is what makes `gate -C <elsewhere>` pick up that
// project's config for free.
const ProjectFile = ".gate.toml"

// Gate is one gate's configuration.
type Gate struct {
	// Run is a shell command for a gate detection could not infer. Empty
	// means this entry only overrides a detected gate.
	Run string

	// Serial sequences this gate against the other serial ones instead of
	// running it concurrently. HasSerial distinguishes "not set" from a
	// deliberate false, so a project can opt back out of a user-level
	// default. It is the only way a gate is sequenced: gate runs everything
	// concurrently unless something says otherwise.
	Serial    bool
	HasSerial bool

	// Needs names gates that must pass before this one starts; if one does
	// not pass, this gate is skipped. The nearer file's list replaces the
	// further one's whole, because a union could not be shortened.
	Needs []string

	// Inert replaces the top-level inert list for this gate; HasInert
	// distinguishes "not set" from a deliberate empty list, which opts out.
	Inert    []string
	HasInert bool

	// Timeout bounds this gate alone; zero means no limit. HasTimeout
	// distinguishes "not set" from a deliberate 0, which mean opposite
	// things: inherit the default, versus run with no limit at all.
	Timeout    time.Duration
	HasTimeout bool

	// Env carries per-gate environment variables, layered per variable
	// rather than per table: a project that sets one variable still
	// inherits the user's values for the rest. Values are literal -- no
	// $VAR expansion -- so what runs is what the file says. HasEnv
	// distinguishes "not set" from a table that happens to be empty.
	Env    map[string]string
	HasEnv bool

	// Dir runs this gate in a directory other than its default (the
	// project root for detected and configured gates). Relative paths
	// resolve against the project root. HasDir distinguishes "not set"
	// from an empty value, which is refused rather than guessed at.
	Dir    string
	HasDir bool

	// AllowFailure keeps a failing gate from failing the run: the gate's
	// own verdict is still reported -- the FAIL line, the NDJSON status
	// word, the log trailer -- but the aggregate exit status ignores it,
	// and a serial group runs on past it. HasAllowFailure distinguishes
	// "not set" from a deliberate false, so a project can opt back out
	// of a user-level default the way serial does.
	AllowFailure    bool
	HasAllowFailure bool

	// E2E settles whether this gate is a browser e2e suite, which a default
	// run leaves out, where detection's reading of its name and command is
	// wrong. HasE2E distinguishes "not set", which leaves detection's answer
	// standing, from a deliberate false.
	E2E    bool
	HasE2E bool

	// CI false marks a gate that runs only outside CI: a run in CI leaves it
	// out and says so, where a `[ -n "$CI" ] ||` guard would report a pass
	// for a command that never ran. HasCI tells "not set" from a deliberate value.
	CI    bool
	HasCI bool

	// Isolate settles whether this gate runs in the throwaway environment a
	// pre-push hook asks for. HasIsolate distinguishes "not set", which
	// takes the run's answer, from a gate that must read this machine:
	// a signing step, or a test of the developer's own config.
	Isolate    bool
	HasIsolate bool

	// Requires is a probe run before the gate, in its directory and
	// environment. A probe that exits non-zero skips the gate and leaves
	// the run partial, where a guard inside `run` would report a pass for
	// a command that never ran.
	Requires string

	// Source is the file this gate's settings came from, so --list can name
	// it. A gate that loses its source silently undoes the point of --list.
	Source string

	// needsSource is the file that wrote this gate's Needs list, which a
	// nearer file can replace or leave standing while re-declaring the gate
	// itself: a cycle is reported against the file that declares the edge,
	// not the last one read.
	needsSource string
}

// Config is the merged result of every layer that was found.
type Config struct {
	Gates map[string]Gate

	// Files lists what was read, nearest last, for --list to report.
	Files []string

	// Budget is the wall time a passing run without e2e gates may take
	// before gate warns; zero disables the warning. HasBudget distinguishes
	// "not set", which takes the default, from a deliberate 0.
	Budget    time.Duration
	HasBudget bool

	// FuzzBudget is the total wall time a local run gives the fuzz gate's
	// targets; zero fuzzes every target.
	FuzzBudget    time.Duration
	HasFuzzBudget bool

	// Jobs caps how many gates run at once. Zero means no cap (today's
	// default). HasJobs distinguishes "not set" from a value the file named.
	// Only N >= 1 is stored; 0 and negatives refuse the file.
	Jobs    int
	HasJobs bool

	// FailFast interrupts every still-running gate when the first
	// non-allowed failure lands. HasFailFast distinguishes "not set" from
	// a deliberate false, so a project can turn off a user-level default.
	FailFast    bool
	HasFailFast bool

	// Inert lists repo-relative path globs ("**" spans directories) whose
	// change leaves a stored pass of a gate standing. A gate's own list
	// replaces it; convention gates ignore it.
	Inert []string

	// Inputs are folders, relative to the project root, whose content a pass
	// also depends on.
	Inputs []string

	// GoTestCache leaves Go's test-result cache on for every gate instead of
	// appending -count=1 to GOFLAGS. Default off.
	GoTestCache bool

	// LockScope is "worktree" to give each worktree its own lock; empty or
	// "repo" serialises runs across every worktree of one repository. Set at
	// all, it also locks a wrapped command.
	LockScope string

	// MaxLoad is the 1-minute loadavg above which a run waits before its
	// first gate, and MaxLoadWait the longest it waits. Zero takes the app
	// default (3 x the CPU count, 2m).
	MaxLoad     float64
	MaxLoadWait time.Duration

	// Exclude names directories detection found that the project does not
	// want gated: patterns for the name of a nested or CI-run gate (its
	// directory), layered user file first. See Excluded.
	Exclude []string
	// excludeFrom is the file each Exclude entry came from, index for index.
	excludeFrom []string

	// TrustedOrgs replaces DefaultTrustedOrgs when HasTrustedOrgs: the
	// GitHub orgs and Azure DevOps namespaces whose repos a bare run may
	// install and gate without --trust. Lowercase.
	TrustedOrgs    []string
	HasTrustedOrgs bool

	// Memory is the systemd MemoryMax the whole run runs under. Empty means
	// the app default; "0" disables. HasMemory distinguishes "not set"
	// from a deliberate 0, the same way timeout does.
	Memory    string
	HasMemory bool

	// Quick names the gates `gate quick` runs, in order. Empty with
	// HasQuick is a deliberate empty set; unset takes format, lint,
	// typecheck.
	Quick    []string
	HasQuick bool

	// InstallPre is a shell command run in the project root before the
	// frozen install, for a checkout that needs setup the install reads.
	InstallPre string
}

// DefaultTrustedOrgs are the origins a repo without a .gate.toml is trusted from.
var DefaultTrustedOrgs = []string{
	"rethunk-tech", "rethunk-ai", "albino-geek-services", "citadel-inc",
	"peleos-llc", "albinogeek", "lethalmodding", "totative",
}

// File is the on-disk shape. Both optional settings are pointers so an absent
// key is distinguishable from a deliberate false or 0, which is what lets a
// project turn off a user-level default. Timeout stays a string here so a
// malformed duration is reported like an unknown key rather than decoded into
// something that silently means "no limit".
//
// `dir` and `allow-failure` are the only spellings: a retired alias such as
// `workdir` or `continue-on-error` is refused as an unknown key by
// DisallowUnknownFields, the same as any typo, rather than silently accepted.
type File struct {
	Budget      *string   `toml:"budget"`
	FuzzBudget  *string   `toml:"fuzz-budget"`
	Jobs        *int      `toml:"jobs"`
	FailFast    *bool     `toml:"fail-fast"`
	GoTestCache *bool     `toml:"go-test-cache"`
	Trusted     *[]string `toml:"trusted-orgs"`
	Inert       *[]string `toml:"inert"`
	Inputs      *[]string `toml:"inputs"`
	MaxLoad     *float64  `toml:"max-load"`
	MaxLoadWait *string   `toml:"max-load-wait"`
	Detect      struct {
		Exclude []string `toml:"exclude"`
	} `toml:"detect"`
	Lock struct {
		Scope *string `toml:"scope"`
	} `toml:"lock"`
	Limits struct {
		Memory *string `toml:"memory"`
	} `toml:"limits"`
	Quick struct {
		Gates []string `toml:"gates"`
	} `toml:"quick"`
	Install struct {
		Pre *string `toml:"pre"`
	} `toml:"install"`
	Gates map[string]FileGate `toml:"gates"`
}

// FileGate is one [gates.<name>] table as written.
type FileGate struct {
	Run          string            `toml:"run"`
	Serial       *bool             `toml:"serial"`
	Needs        []string          `toml:"needs"`
	Inert        *[]string         `toml:"inert"`
	Timeout      *string           `toml:"timeout"`
	Env          map[string]string `toml:"env"`
	Dir          *string           `toml:"dir"`
	AllowFailure *bool             `toml:"allow-failure"`
	E2E          *bool             `toml:"e2e"`
	CI           *bool             `toml:"ci"`
	Isolate      *bool             `toml:"isolate"`
	Requires     *string           `toml:"requires"`
}

// ParseTimeout reads a timeout wherever one is written -- the --timeout flag
// and a gate's own `timeout` key both come through here, so `5m`, `90s` and a
// disabling `0` mean the same thing in either place.
func ParseTimeout(value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("wants a duration like 90s or 5m, got %q", value)
	}
	return d, nil
}

// maxMemoryBytes is the ceiling ParseMemory accepts.
const maxMemoryBytes = 4 << 60

// ParseMemory reads a memory ceiling wherever one is written -- the --mem
// flag and [limits] memory both come through here, so `24G`, `16G` and a
// disabling `0` mean the same thing in either place. The string is kept as
// systemd MemoryMax wants it: bytes, or a number with an uppercase K, M, G, T,
// P or E suffix. systemd rejects `g`, `GiB` and `GB`, so they are refused here
// rather than failing the run later.
func ParseMemory(value string) (string, error) {
	if _, err := ParseSizeBytes(value); err != nil {
		return "", err
	}
	return value, nil
}

// ParseSizeBytes is the byte count of a size ParseMemory accepts, 1024-based
// as systemd reads it; it is the one grammar for both.
func ParseSizeBytes(value string) (uint64, error) {
	if value == "0" {
		return 0, nil
	}
	if value == "" || value[0] < '1' || value[0] > '9' {
		return 0, fmt.Errorf("wants a size like 24G or 0, got %q", value)
	}
	i := 1
	for i < len(value) && value[i] >= '0' && value[i] <= '9' {
		i++
	}
	shift := uint(0)
	if i < len(value) {
		unit := strings.Index("KMGTPE", value[i:])
		if len(value[i:]) != 1 || unit < 0 {
			return 0, fmt.Errorf("wants a size like 24G or 0, got %q", value)
		}
		shift = 10 * uint(unit+1)
	}
	// The kernel reads a ceiling of 2^63 bytes or more back as "max", which
	// makes the re-exec under systemd-run look uncapped and loop; systemd
	// itself refuses 16E.
	n, err := strconv.ParseUint(value[:i], 10, 64)
	if err != nil || n > maxMemoryBytes>>shift {
		return 0, fmt.Errorf("wants a size like 24G or 0, got %q", value)
	}
	return n << shift, nil
}

// Load reads the user-level config, then the project's, layering the nearer
// file over the further one PER KEY rather than per file: a project that sets
// only one gate's timeout still inherits the user's defaults.
//
// A missing file is not an error. An unreadable or malformed one is: falling
// back to defaults after failing to understand a file the caller wrote is the
// classic configuration failure, and it is silent.
func Load(e env.Env, projectRoot string) (Config, error) {
	cfg, err := loadFiles(userPath(e), filepath.Join(projectRoot, ProjectFile))
	if err != nil {
		return cfg, err
	}
	for _, in := range cfg.Inputs {
		if info, err := os.Stat(filepath.Join(projectRoot, in)); err != nil || !info.IsDir() {
			return Config{}, fmt.Errorf("%s: unusable setting(s):\ninputs: %q is not a folder beside %s", ProjectFile, in, projectRoot)
		}
	}
	return cfg, nil
}

// LoadUser reads the user-level config alone, for what holds outside any
// project.
func LoadUser(e env.Env) (Config, error) {
	return loadFiles(userPath(e))
}

func loadFiles(paths ...string) (Config, error) {
	cfg := Config{Gates: map[string]Gate{}}

	for _, path := range paths {
		if path == "" {
			continue
		}
		data, err := fsutil.ReadSmall(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", path, err)
		}
		if err := cfg.merge(path, data); err != nil {
			return Config{}, err
		}
		cfg.Files = append(cfg.Files, path)
	}
	if err := cfg.checkNeeds(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// checkNeeds refuses a needs list that waits on its own gate, directly or
// through other configured gates: such a gate could never start. Names that
// are not configured here are the app's to resolve, since detection supplies
// gates the file never mentions.
func (c *Config) checkNeeds() error {
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var path []string
	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case done:
			return nil
		case visiting:
			i := slices.Index(path, name)
			by := c.Gates[name].needsSource
			if by == "" {
				by = c.Gates[name].Source
			}
			return fmt.Errorf("%s: unusable setting(s):\ngates.%s.needs forms a cycle: %s", by, name, strings.Join(append(slices.Clone(path[i:]), name), " -> "))
		}
		state[name] = visiting
		path = append(path, name)
		for _, need := range c.Gates[name].Needs {
			if _, ok := c.Gates[need]; !ok {
				continue
			}
			if err := visit(need); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		state[name] = done
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(c.Gates)) {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

// userPath is the user-level config location: $XDG_CONFIG_HOME/gate/config.toml,
// falling back to ~/.config/gate/config.toml. A relative XDG_CONFIG_HOME is
// treated as unset, which is what the XDG spec requires -- otherwise Load
// would read a config from whatever directory the caller happened to stand in.
func userPath(e env.Env) string {
	base, err := e.XDGDir("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return ""
	}
	return filepath.Join(base, "gate", "config.toml")
}

// DecodeFile strictly decodes gate configuration without applying it.
func DecodeFile(data []byte) (File, error) {
	var f File
	dec := toml.NewDecoder(bytes.NewReader(data))
	// Reject misspelled keys instead of silently ignoring them.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return File{}, err
	}
	return f, nil
}

// merge layers one file's settings over what is already there.
func (c *Config) merge(path string, data []byte) error {
	f, err := DecodeFile(data)
	if err != nil {
		if strict, ok := errors.AsType[*toml.StrictMissingError](err); ok {
			return fmt.Errorf("%s: unknown setting(s):\n%s", path, strict.String())
		}
		return fmt.Errorf("%s: %w", path, err)
	}

	// Collected rather than returned at the first one, so a file with two bad
	// durations is fixed in one pass -- the same reason unknown keys are
	// reported all at once.
	before := len(c.Exclude)
	unusable := c.mergeSettings(f)
	for range c.Exclude[before:] {
		c.excludeFrom = append(c.excludeFrom, path)
	}

	for name, g := range f.Gates {
		merged, problems := mergeGate(name, c.Gates[name], g, path)
		unusable = append(unusable, problems...)
		c.Gates[name] = merged
	}

	if len(unusable) > 0 {
		// Sorted because map iteration is not: the same file must report the
		// same message every time.
		slices.Sort(unusable)
		return fmt.Errorf("%s: unusable setting(s):\n%s", path, strings.Join(unusable, "\n"))
	}
	return nil
}

// mergeLoadWait layers max-load and max-load-wait and returns the ones it
// refused.
func (c *Config) mergeLoadWait(f File) (unusable []string) {
	if f.MaxLoad != nil {
		if *f.MaxLoad <= 0 || math.IsNaN(*f.MaxLoad) || math.IsInf(*f.MaxLoad, 0) {
			unusable = append(unusable, fmt.Sprintf("max-load wants a load average above 0, got %g", *f.MaxLoad))
		} else {
			c.MaxLoad = *f.MaxLoad
		}
	}
	if f.MaxLoadWait != nil {
		d, err := ParseTimeout(*f.MaxLoadWait)
		switch {
		case err != nil:
			unusable = append(unusable, fmt.Sprintf("max-load-wait %v", err))
		case d == 0:
			unusable = append(unusable, fmt.Sprintf("max-load-wait wants a duration above 0, got %q", *f.MaxLoadWait))
		default:
			c.MaxLoadWait = d
		}
	}
	return unusable
}

// mergeSettings layers the run-wide keys and returns the ones it refused.
// mergeInert takes the top-level inert list; the nearer file's replaces.
func (c *Config) mergeInert(f File) {
	if f.Inert != nil {
		c.Inert = slices.Clone(*f.Inert)
	}
}

func (c *Config) mergeGoTestCache(f File) {
	if f.GoTestCache != nil {
		c.GoTestCache = *f.GoTestCache
	}
}

func (c *Config) mergeInstall(f File) {
	if f.Install.Pre != nil {
		c.InstallPre = *f.Install.Pre
	}
}

// mergeInputs takes the linked folders; the nearer file's list replaces.
func (c *Config) mergeInputs(f File) (unusable []string) {
	if f.Inputs == nil {
		return nil
	}
	c.Inputs = nil
	for _, in := range *f.Inputs {
		if in == "" || filepath.IsAbs(in) {
			unusable = append(unusable, fmt.Sprintf("inputs wants folders relative to the project root, got %q", in))
			continue
		}
		c.Inputs = append(c.Inputs, in)
	}
	return unusable
}

func (c *Config) mergeSettings(f File) (unusable []string) {
	// Same parse as a gate's timeout, and the same refusal for a value that
	// is not a duration.
	if f.Budget != nil {
		d, err := ParseTimeout(*f.Budget)
		if err != nil {
			unusable = append(unusable, fmt.Sprintf("budget %v", err))
		} else {
			c.Budget, c.HasBudget = d, true
		}
	}

	if f.FuzzBudget != nil {
		d, err := ParseTimeout(*f.FuzzBudget)
		if err != nil {
			unusable = append(unusable, fmt.Sprintf("fuzz-budget %v", err))
		} else {
			c.FuzzBudget, c.HasFuzzBudget = d, true
		}
	}

	if f.Jobs != nil {
		if *f.Jobs < 1 {
			unusable = append(unusable, fmt.Sprintf("jobs wants an integer >= 1, got %d", *f.Jobs))
		} else {
			c.Jobs, c.HasJobs = *f.Jobs, true
		}
	}

	if f.Lock.Scope != nil {
		if *f.Lock.Scope != "repo" && *f.Lock.Scope != "worktree" {
			unusable = append(unusable, fmt.Sprintf("lock.scope wants \"worktree\" or \"repo\", got %q", *f.Lock.Scope))
		} else {
			c.LockScope = *f.Lock.Scope
		}
	}

	if f.FailFast != nil {
		c.FailFast, c.HasFailFast = *f.FailFast, true
	}

	c.mergeGoTestCache(f)
	c.mergeInert(f)

	unusable = append(unusable, c.mergeLoadWait(f)...)

	if f.Limits.Memory != nil {
		s, err := ParseMemory(*f.Limits.Memory)
		if err != nil {
			unusable = append(unusable, fmt.Sprintf("limits.memory %v", err))
		} else {
			c.Memory, c.HasMemory = s, true
		}
	}

	c.mergeInstall(f)

	if f.Quick.Gates != nil {
		c.Quick, c.HasQuick = slices.Clone(f.Quick.Gates), true
	}

	if f.Trusted != nil {
		c.TrustedOrgs, c.HasTrustedOrgs = nil, true
		for _, o := range *f.Trusted {
			c.TrustedOrgs = append(c.TrustedOrgs, strings.ToLower(o))
		}
	}

	unusable = append(unusable, c.mergeInputs(f)...)
	for _, pattern := range f.Detect.Exclude {
		if _, err := pathpkg.Match(pattern, ""); err != nil || pattern == "" {
			unusable = append(unusable, fmt.Sprintf("detect.exclude has an unusable pattern %q", pattern))
			continue
		}
		c.Exclude = append(c.Exclude, pattern)
	}
	return unusable
}

// mergeGate layers one file's table for a gate over what is already known
// about it, and returns the settings it refused.
func mergeGate(name string, merged Gate, g FileGate, path string) (Gate, []string) {
	var unusable []string
	merged.Source = path
	if g.Run != "" {
		merged.Run = g.Run
	}
	if g.Serial != nil {
		merged.Serial, merged.HasSerial = *g.Serial, true
	}
	if g.Needs != nil {
		merged.Needs, merged.needsSource = slices.Clone(g.Needs), path
	}
	if g.Inert != nil {
		merged.Inert, merged.HasInert = slices.Clone(*g.Inert), true
		if merged.Inert == nil {
			merged.Inert = []string{}
		}
	}
	if g.Timeout != nil {
		d, err := ParseTimeout(*g.Timeout)
		if err != nil {
			unusable = append(unusable, fmt.Sprintf("gates.%s.timeout %v", name, err))
		} else {
			merged.Timeout, merged.HasTimeout = d, true
		}
	}
	// Env layers per variable, not per table: the nearer file overrides
	// the variables it names and inherits the rest, the same promise
	// Load makes per key. Sorted by the caller with the rest, because map
	// iteration would otherwise report the same file differently each
	// time.
	if g.Env != nil {
		if merged.Env == nil {
			merged.Env = map[string]string{}
		}
		unusable = append(unusable, mergeEnv(name, merged.Env, g.Env)...)
		merged.HasEnv = true
	}
	// `dir` is the one spelling, and an empty directory is refused
	// rather than resolved against nothing, which would run the gate
	// wherever the caller happened to stand.
	if g.Dir != nil {
		if *g.Dir == "" {
			unusable = append(unusable, fmt.Sprintf("gates.%s.dir is empty", name))
		} else {
			merged.Dir, merged.HasDir = *g.Dir, true
		}
	}
	if g.AllowFailure != nil {
		merged.AllowFailure, merged.HasAllowFailure = *g.AllowFailure, true
	}
	if g.E2E != nil {
		merged.E2E, merged.HasE2E = *g.E2E, true
	}
	if g.CI != nil {
		merged.CI, merged.HasCI = *g.CI, true
	}
	if g.Isolate != nil {
		merged.Isolate, merged.HasIsolate = *g.Isolate, true
	}
	if g.Requires != nil {
		if strings.TrimSpace(*g.Requires) == "" {
			unusable = append(unusable, fmt.Sprintf("gates.%s.requires is empty", name))
		} else {
			merged.Requires = *g.Requires
		}
	}
	return merged, unusable
}

// mergeEnv copies the usable variables into dst and returns the refused ones.
func mergeEnv(gate string, dst, src map[string]string) (unusable []string) {
	for k, v := range src {
		if k == "" || strings.ContainsAny(k, "=\x00\n") || k == env.ActiveRootsVar {
			unusable = append(unusable, fmt.Sprintf("gates.%s.env has an unusable variable name %q", gate, k))
			continue
		}
		if strings.ContainsRune(v, 0) {
			unusable = append(unusable, fmt.Sprintf("gates.%s.env %q has a NUL in its value", gate, k))
			continue
		}
		dst[k] = v
	}
	return unusable
}

// Excluded reports whether a nested or CI-run gate, named for its directory
// (`.github/test-fixtures/python-app-broken`), is one the project asked
// detection to leave out. A pattern matches the whole name or its last path
// segment, with path.Match's wildcards, so `python-app-broken` and
// `.github/test-fixtures/*-broken` both name it.
func (c *Config) Excluded(name string) bool {
	return c.ExcludedBy(name) != ""
}

// ExcludedBy names the config file whose detect.exclude entry leaves name
// out, or "" when none does.
func (c *Config) ExcludedBy(name string) string {
	// A nested project's vulnerability scan is its own gate, named
	// <dir>-vuln, and goes with the directory.
	if dir, ok := strings.CutSuffix(name, "-vuln"); ok {
		if by := c.ExcludedBy(dir); by != "" {
			return by
		}
	}
	for i, pattern := range c.Exclude {
		if ok, _ := pathpkg.Match(pattern, name); ok {
			return c.excludeFrom[i]
		}
		if ok, _ := pathpkg.Match(pattern, pathpkg.Base(name)); ok {
			return c.excludeFrom[i]
		}
	}
	return ""
}
