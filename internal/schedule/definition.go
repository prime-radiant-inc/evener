package schedule

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"primeradiant.com/evener/appwire"
)

const (
	DefaultSession   = "sticky"
	DefaultGrace     = 6 * time.Hour
	DefaultMaxRun    = 45 * time.Minute
	DefaultKeepRuns  = 20
	DefaultCreatedBy = "file"

	MinDuration = time.Minute

	SessionSticky = "sticky"
	SessionFresh  = "fresh"

	SandboxOff      = "off"
	SandboxReadOnly = "read-only"
)

var jobIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Definition is a validated scheduled-job definition loaded from TOML or
// supplied through the schedule service.
type Definition struct {
	ID             string
	Name           string
	Enabled        bool
	Cron           string
	Timezone       string
	Session        string
	Model          string
	Effort         string
	CWD            string
	Prompt         string
	Sandbox        string
	Grace          time.Duration
	MaxRun         time.Duration
	KeepRuns       int
	DeclarationKey string
	CreatedBy      string
	CreatedAt      time.Time
}

// FileError associates a load or validation error with the path that failed.
// When the file's root-level `enabled` key could be read lexically despite the
// error, RootEnabled carries that value without masking Err.
type FileError struct {
	Path        string
	Err         error
	RootEnabled *bool
}

func (e FileError) Error() string {
	return fmt.Sprintf("%s: %v", e.Path, e.Err)
}

func (e FileError) Unwrap() error {
	return e.Err
}

type duplicateDeclarationKeyError struct {
	key       string
	claimedBy string
}

func (e duplicateDeclarationKeyError) Error() string {
	return fmt.Sprintf("%s: %q already claimed by %s", ErrDuplicateDeclarationKey, e.key, e.claimedBy)
}

func (e duplicateDeclarationKeyError) Unwrap() error {
	return ErrDuplicateDeclarationKey
}

type rawDefinition struct {
	ID             *string `toml:"id"`
	Name           *string `toml:"name"`
	Enabled        *bool   `toml:"enabled"`
	Cron           *string `toml:"cron"`
	Timezone       *string `toml:"timezone"`
	Session        *string `toml:"session"`
	Model          *string `toml:"model"`
	Effort         *string `toml:"effort"`
	CWD            *string `toml:"cwd"`
	Prompt         *string `toml:"prompt"`
	Sandbox        *string `toml:"sandbox"`
	Grace          *string `toml:"grace"`
	MaxRun         *string `toml:"max_run"`
	KeepRuns       *int    `toml:"keep_runs"`
	DeclarationKey *string `toml:"declaration_key"`
	CreatedBy      *string `toml:"created_by"`
	CreatedAt      *string `toml:"created_at"`
}

// LoadDefinition reads, decodes, applies defaults to, and validates a single
// TOML schedule definition file. Unknown keys and an id differing from the
// filename stem are errors.
func LoadDefinition(path string) (Definition, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Definition{}, err
	}

	def, err := parseDefinition(path, data)
	if err != nil {
		return Definition{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	return def, nil
}

type tolerantRootMeta struct {
	Enabled        *bool
	DeclarationKey string
	CreatedBy      string
	CreatedAt      time.Time
}

// readTolerantRootMeta extracts root-level enabled, declaration_key,
// created_by, and created_at from a TOML file that failed strict
// LoadDefinition validation, falling back to lexical root scanning when TOML
// syntax itself is invalid.
func readTolerantRootMeta(path string) tolerantRootMeta {
	data, err := os.ReadFile(path)
	if err != nil {
		return tolerantRootMeta{}
	}
	meta := tolerantRootMeta{Enabled: ReadRootEnabled(path)}
	var raw rawDefinition
	if _, decErr := toml.Decode(string(data), &raw); decErr == nil {
		if raw.Enabled != nil {
			v := *raw.Enabled
			meta.Enabled = &v
		}
		if raw.DeclarationKey != nil {
			meta.DeclarationKey = strings.TrimSpace(*raw.DeclarationKey)
		}
		if raw.CreatedBy != nil {
			meta.CreatedBy = strings.TrimSpace(*raw.CreatedBy)
		}
		if raw.CreatedAt != nil {
			if t, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(*raw.CreatedAt)); parseErr == nil {
				meta.CreatedAt = t.UTC()
			}
		}
		return meta
	}
	meta.DeclarationKey = readRootQuotedString(data, "declaration_key")
	meta.CreatedBy = readRootQuotedString(data, "created_by")
	if rawAt := readRootQuotedString(data, "created_at"); rawAt != "" {
		if t, parseErr := time.Parse(time.RFC3339, rawAt); parseErr == nil {
			meta.CreatedAt = t.UTC()
		}
	}
	return meta
}

func readRootQuotedString(src []byte, key string) string {
	for line := range strings.SplitSeq(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			break
		}
		k, rest, ok := strings.Cut(trimmed, "=")
		if !ok || strings.TrimSpace(k) != key {
			continue
		}
		val := strings.TrimSpace(rest)
		if len(val) < 2 {
			continue
		}
		switch val[0] {
		case '"':
			end := 1
			for end < len(val) {
				if val[end] == '\\' {
					end += 2
					continue
				}
				if val[end] == '"' {
					if unquoted, err := strconv.Unquote(val[:end+1]); err == nil {
						return strings.TrimSpace(unquoted)
					}
					break
				}
				end++
			}
		case '\'':
			if end := strings.IndexByte(val[1:], '\''); end >= 0 {
				return strings.TrimSpace(val[1 : 1+end])
			}
		}
	}
	return ""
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
	if raw.DeclarationKey != nil {
		def.DeclarationKey = *raw.DeclarationKey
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

// LoadDir loads every .toml definition in dir in lexical filename order.
// Corrupt or invalid files produce a FileError without blocking valid siblings.
// A duplicate declaration_key is recorded as a FileError on the later file.
func LoadDir(dir string) ([]Definition, []FileError) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []FileError{{Path: dir, Err: err}}
	}

	var defs []Definition
	var errs []FileError
	seenKeys := make(map[string]string)

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".toml") {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		def, err := LoadDefinition(fullPath)
		if err != nil {
			errs = append(errs, FileError{
				Path:        fullPath,
				Err:         err,
				RootEnabled: ReadRootEnabled(fullPath),
			})
			continue
		}
		if def.DeclarationKey != "" {
			if prev, dup := seenKeys[def.DeclarationKey]; dup {
				errs = append(errs, FileError{
					Path:        fullPath,
					Err:         duplicateDeclarationKeyError{key: def.DeclarationKey, claimedBy: prev},
					RootEnabled: ReadRootEnabled(fullPath),
				})
				continue
			}
			seenKeys[def.DeclarationKey] = entry.Name()
		}
		defs = append(defs, def)
	}

	return defs, errs
}

// validate enforces all semantic invariants on a Definition without file I/O so
// file loading and the schedule service share one validation path.
func validate(d Definition) error {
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
