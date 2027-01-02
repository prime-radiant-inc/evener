package schedule

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	DefaultSession   = "sticky"
	DefaultGrace     = 6 * time.Hour
	DefaultMaxRun    = 45 * time.Minute
	DefaultKeepRuns  = 20
	DefaultCreatedBy = "file"
	MinDuration      = time.Minute
	SessionSticky    = "sticky"
	SessionFresh     = "fresh"
	SandboxOff       = "off"
	SandboxReadOnly  = "read-only"
)

var jobIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Definition is a validated scheduled-job definition.
type Definition struct {
	ID        string
	Name      string
	Enabled   bool
	Cron      string
	Timezone  string
	Session   string
	Model     string
	Effort    string
	CWD       string
	Prompt    string
	Sandbox   string
	Grace     time.Duration
	MaxRun    time.Duration
	KeepRuns  int
	CreatedBy string
	CreatedAt time.Time
	Project   *appwire.SessionCallerScope
	// Manual dispatch and a definition edit can share a timestamp. Compare
	// the file itself, before applying the caller's project restriction.
	stickyRevision string
}

type FileError struct { // associates a load or validation error with a path
	Path string
	Err  error
}

func (e FileError) Error() string { return fmt.Sprintf("%s: %v", e.Path, e.Err) }
func (e FileError) Unwrap() error { return e.Err }

type rawDefinition struct {
	ID        *string `toml:"id"`
	Name      *string `toml:"name"`
	Enabled   *bool   `toml:"enabled"`
	Cron      *string `toml:"cron"`
	Timezone  *string `toml:"timezone"`
	Session   *string `toml:"session"`
	Model     *string `toml:"model"`
	Effort    *string `toml:"effort"`
	CWD       *string `toml:"cwd"`
	Prompt    *string `toml:"prompt"`
	Sandbox   *string `toml:"sandbox"`
	Grace     *string `toml:"grace"`
	MaxRun    *string `toml:"max_run"`
	KeepRuns  *int    `toml:"keep_runs"`
	CreatedBy *string `toml:"created_by"`
	CreatedAt *string `toml:"created_at"`
	// The optional project table restricts the job independently of its author.
	Project *appwire.SessionCallerScope `toml:"project"`
}

// LoadDefinition reads, defaults, and validates one TOML definition. Unknown keys
// and an id differing from the filename stem are errors; errors wrap ErrValidation.
func LoadDefinition(path string) (Definition, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Definition{}, err
	}
	def, err := parseDefinition(path, data)
	if err != nil {
		return Definition{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if def.Session == SessionSticky {
		def.stickyRevision = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	return def, nil
}

func parseDefinition(path string, data []byte) (Definition, error) {
	var raw rawDefinition
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return Definition{}, fmt.Errorf("decode toml: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return Definition{}, fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	stem := strings.TrimSuffix(filepath.Base(path), ".toml")
	if raw.ID != nil && *raw.ID != stem {
		return Definition{}, fmt.Errorf("id %q must match filename stem %q", *raw.ID, stem)
	}
	def := Definition{
		ID:        stem,
		Name:      stem,
		Enabled:   true,
		Session:   DefaultSession,
		Grace:     DefaultGrace,
		MaxRun:    DefaultMaxRun,
		KeepRuns:  DefaultKeepRuns,
		CreatedBy: DefaultCreatedBy,
		Project:   raw.Project,
	}
	if raw.Name != nil && strings.TrimSpace(*raw.Name) != "" {
		def.Name = *raw.Name
	}
	if raw.Enabled != nil {
		def.Enabled = *raw.Enabled
	}
	if raw.Cron != nil {
		def.Cron = *raw.Cron
	}
	if raw.Timezone != nil {
		def.Timezone = *raw.Timezone
	}
	if raw.Session != nil {
		def.Session = *raw.Session
	}
	if raw.Model != nil {
		def.Model = *raw.Model
	}
	if raw.Effort != nil {
		def.Effort = *raw.Effort
	}
	if raw.CWD != nil {
		def.CWD = *raw.CWD
	}
	if raw.Prompt != nil {
		def.Prompt = *raw.Prompt
	}
	if raw.Sandbox != nil {
		def.Sandbox = *raw.Sandbox
	}
	if raw.Grace != nil {
		d, err := time.ParseDuration(*raw.Grace)
		if err != nil {
			return Definition{}, fmt.Errorf("grace: %w", err)
		}
		def.Grace = d
	}
	if raw.MaxRun != nil {
		d, err := time.ParseDuration(*raw.MaxRun)
		if err != nil {
			return Definition{}, fmt.Errorf("max_run: %w", err)
		}
		def.MaxRun = d
	}
	if raw.KeepRuns != nil {
		def.KeepRuns = *raw.KeepRuns
	}
	if raw.CreatedBy != nil {
		def.CreatedBy = *raw.CreatedBy
	}
	if raw.CreatedAt != nil {
		ts, err := time.Parse(time.RFC3339, *raw.CreatedAt)
		if err != nil {
			return Definition{}, fmt.Errorf("created_at: %w", err)
		}
		def.CreatedAt = ts.UTC()
	}
	if err := validate(def); err != nil {
		return Definition{}, err
	}
	return def, nil
}

func LoadDir(dir string) ([]Definition, []FileError) { // lexical order; invalid files become FileErrors
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []FileError{{Path: dir, Err: err}}
	}
	var defs []Definition
	var errs []FileError
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".toml") {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		def, loadErr := LoadDefinition(fullPath)
		if loadErr != nil {
			errs = append(errs, FileError{Path: fullPath, Err: loadErr})
			continue
		}
		defs = append(defs, def)
	}
	return defs, errs
}

func validate(d Definition) error { // enforces semantic invariants without file I/O
	if d.Project != nil && !validProject(*d.Project) {
		return errors.New("project must specify a repository or a host and directory")
	}
	if !jobIDPattern.MatchString(d.ID) || strings.Contains(d.ID, "..") {
		return fmt.Errorf("id %q must match [a-z0-9][a-z0-9._-]{0,63} without '..'", d.ID)
	}
	if _, err := ParseCron(d.Cron); err != nil {
		return fmt.Errorf("cron: %w", err)
	}
	if d.Timezone == "" || strings.EqualFold(d.Timezone, "local") {
		return fmt.Errorf("timezone %q must be an explicit IANA timezone", d.Timezone)
	}
	if _, err := time.LoadLocation(d.Timezone); err != nil {
		return fmt.Errorf("timezone: %w", err)
	}
	explicitRef := false
	switch d.Session {
	case SessionSticky, SessionFresh:
	default:
		if !isCanonicalSessionRef(d.Session) {
			return fmt.Errorf("session %q must be %q, %q, or a canonical ref", d.Session, SessionSticky, SessionFresh)
		}
		explicitRef = true
	}
	if !explicitRef {
		if strings.TrimSpace(d.Model) == "" {
			return errors.New("model is required unless session is an explicit ref")
		}
		if strings.TrimSpace(d.CWD) == "" {
			return errors.New("cwd is required unless session is an explicit ref")
		}
	}
	if d.CWD != "" && !filepath.IsAbs(d.CWD) {
		return fmt.Errorf("cwd %q must be an absolute path", d.CWD)
	}
	if strings.TrimSpace(d.Prompt) == "" {
		return errors.New("prompt is required and must be non-empty")
	}
	if d.Sandbox != "" {
		if explicitRef {
			return fmt.Errorf("sandbox %q is not allowed when session is an explicit ref", d.Sandbox)
		}
		if d.Sandbox != SandboxOff && d.Sandbox != SandboxReadOnly {
			return fmt.Errorf("sandbox %q must be %q or %q", d.Sandbox, SandboxOff, SandboxReadOnly)
		}
	}
	if d.Grace < MinDuration {
		return fmt.Errorf("grace %v must be at least %v", d.Grace, MinDuration)
	}
	if d.MaxRun < MinDuration {
		return fmt.Errorf("max_run %v must be at least %v", d.MaxRun, MinDuration)
	}
	if d.KeepRuns < 1 {
		return fmt.Errorf("keep_runs %d must be at least 1", d.KeepRuns)
	}
	if !validCreatedBy(d.CreatedBy) {
		return fmt.Errorf("created_by %q must be %q, %q, or model:<canonical ref>", d.CreatedBy, "user", DefaultCreatedBy)
	}
	return nil
}

func isCanonicalSessionRef(s string) bool {
	if !strings.Contains(s, ":") {
		return false
	}
	ref, err := appwire.ParseRef(s)
	return err == nil && ref.String() == s
}

func validCreatedBy(s string) bool {
	if s == "user" || s == DefaultCreatedBy {
		return true
	}
	rawRef, ok := strings.CutPrefix(s, "model:")
	if !ok {
		return false
	}
	return isCanonicalSessionRef(rawRef)
}

func buildDefinition(id string, in JobInput, enabled bool, createdBy string, createdAt time.Time) (Definition, error) {
	def := Definition{
		ID: id, Name: cmp.Or(in.Name, id), Enabled: enabled, Cron: in.Cron, Timezone: in.Timezone,
		Session: cmp.Or(in.Session, DefaultSession), Model: in.Model, Effort: in.Effort,
		CWD: in.CWD, Prompt: in.Prompt, Sandbox: in.Sandbox, Grace: DefaultGrace,
		MaxRun: DefaultMaxRun, KeepRuns: DefaultKeepRuns, CreatedBy: createdBy, CreatedAt: createdAt.UTC(),
	}
	var err error
	if def.Grace, err = parseOptionalDuration(in.Grace, "grace", DefaultGrace); err != nil {
		return Definition{}, err
	}
	if def.MaxRun, err = parseOptionalDuration(in.MaxRun, "max_run", DefaultMaxRun); err != nil {
		return Definition{}, err
	}
	if in.KeepRuns != nil {
		def.KeepRuns = *in.KeepRuns
	}
	if err := validate(def); err != nil {
		return Definition{}, err
	}
	return def, nil
}

func parseOptionalDuration(raw, field string, fallback time.Duration) (time.Duration, error) {
	d, err := time.ParseDuration(cmp.Or(raw, fallback.String()))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return d, nil
}

type tomlDefinition struct {
	ID        string `toml:"id"`
	Name      string `toml:"name"`
	Enabled   bool   `toml:"enabled"`
	Cron      string `toml:"cron"`
	Timezone  string `toml:"timezone"`
	Session   string `toml:"session"`
	Model     string `toml:"model,omitempty"`
	Effort    string `toml:"effort,omitempty"`
	CWD       string `toml:"cwd,omitempty"`
	Prompt    string `toml:"prompt"`
	Sandbox   string `toml:"sandbox,omitempty"`
	Grace     string `toml:"grace"`
	MaxRun    string `toml:"max_run"`
	KeepRuns  int    `toml:"keep_runs"`
	CreatedBy string `toml:"created_by"`
	CreatedAt string `toml:"created_at,omitempty"`
	// Tables follow all scalar fields in a TOML document.
	Project *appwire.SessionCallerScope `toml:"project,omitempty"`
}

func writeDefinitionFile(path string, def Definition) error {
	doc := tomlDefinition{
		ID: def.ID, Name: def.Name, Enabled: def.Enabled, Cron: def.Cron, Timezone: def.Timezone,
		Session: def.Session, Model: def.Model, Effort: def.Effort, CWD: def.CWD, Prompt: def.Prompt,
		Sandbox: def.Sandbox, Grace: FormatDuration(def.Grace), MaxRun: FormatDuration(def.MaxRun),
		KeepRuns: def.KeepRuns, CreatedBy: def.CreatedBy, CreatedAt: FormatUTCTime(def.CreatedAt),
		Project: def.Project,
	}
	data, err := toml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode schedule %s: %w", def.ID, err)
	}
	if err := fsatomic.MkdirAll(filepath.Dir(path), stateDirMode); err != nil {
		return fmt.Errorf("create schedule dir: %w", err)
	}
	if err := fsatomic.Write(path, data, stateFileMode); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
		return fmt.Errorf("write schedule %s: %w", path, err)
	}
	return nil
}

func FormatDuration(d time.Duration) string { // renders d as hours or minutes when exact
	if d > 0 && d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	if d > 0 && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
