// Package acpdiag turns a failed ACP harness launch and the profile's
// inventory facts into one classified diagnostic, renders it per audience, and
// owns the per-profile record of the latest failure. Nothing here decides
// whether a harness may launch.
package acpdiag

import (
	"context"
	"encoding/json"
	"errors"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
)

// Launcher names the code path that attempted the launch.
type Launcher string

const (
	LauncherCheck    Launcher = "check"
	LauncherSession  Launcher = "session"
	LauncherResume   Launcher = "resume"
	LauncherDelegate Launcher = "delegate"
)

// Resolution is what Evener resolved for the profile, from the same facts
// Settings shows for its row.
type Resolution struct {
	// Source is "manual" or "path".
	Source           string `json:"source,omitempty"`
	RegistryPath     string `json:"registry_path,omitempty"`
	Connector        string `json:"connector,omitempty"`
	ConnectorVersion string `json:"connector_version,omitempty"`
	Agent            string `json:"agent,omitempty"`
	AgentPath        string `json:"agent_path,omitempty"`
	// Command is the path a manual registry entry names when it does not
	// resolve to an executable.
	Command       string                  `json:"command,omitempty"`
	AgentRealPath string                  `json:"agent_real_path,omitempty"`
	Node          string                  `json:"node,omitempty"`
	Missing       *acpprofile.MissingFact `json:"missing,omitempty"`
	LaunchBlocked bool                    `json:"launch_blocked,omitempty"`
	Shadowed      []acpprofile.Candidate  `json:"shadowed,omitempty"`
	RegistryError string                  `json:"registry_error,omitempty"`
}

// ResolutionFrom reads the resolution facts out of an inventory entry.
func ResolutionFrom(e acpprofile.InventoryEntry) Resolution {
	r := Resolution{
		Source: e.AgentSource, RegistryPath: e.ConfigPath,
		Connector: e.Connector, ConnectorVersion: e.ConnectorVersion,
		Agent: e.Agent, AgentPath: e.AgentPath, Command: e.ConfiguredCommand, Node: e.Node,
		Missing: e.Missing, LaunchBlocked: e.LaunchBlocked, Shadowed: e.Shadowed,
	}
	if e.AgentPath != "" {
		if realPath, err := filepath.EvalSymlinks(e.AgentPath); err == nil {
			r.AgentRealPath = realPath
		}
	}
	return r
}

// EnvName is a declared environment variable's name and whether the harness
// received it. Values are never recorded.
type EnvName struct {
	Name string `json:"name"`
	Set  bool   `json:"set"`
}

// Diagnostic describes one failed harness launch. ID is the profile id.
// NextStep is what the operator does about Class. PATH, Account, DeclaredEnv,
// Peer, Stderr and Error are the Detail tier. Error is Evener's own text for
// the failure, which never carries harness output.
type Diagnostic struct {
	ID         string    `json:"id"`
	Time       time.Time `json:"time"`
	Launcher   Launcher  `json:"launcher"`
	WorkingDir string    `json:"working_dir,omitempty"`
	Class      Class     `json:"class"`
	NextStep   string    `json:"next_step"`
	Step       string    `json:"step,omitempty"`
	// Elapsed is stored as whole milliseconds under elapsed_ms.
	Elapsed           time.Duration        `json:"-"`
	Exit              acpclient.Exit       `json:"exit"`
	Resolution        Resolution           `json:"resolution"`
	InitializeName    string               `json:"initialize_name,omitempty"`
	InitializeVersion string               `json:"initialize_version,omitempty"`
	AgentVersion      string               `json:"agent_version,omitempty"`
	PATH              string               `json:"path,omitempty"`
	Account           string               `json:"account,omitempty"`
	DeclaredEnv       []EnvName            `json:"declared_env,omitempty"`
	Peer              *acpclient.PeerError `json:"peer,omitempty"`
	Stderr            string               `json:"stderr,omitempty"`
	Error             string               `json:"error,omitempty"`
}

// diagnosticFields has Diagnostic's fields without its methods, so the JSON
// methods below do not recurse.
type diagnosticFields Diagnostic

type diagnosticWire struct {
	diagnosticFields
	ElapsedMS int64 `json:"elapsed_ms"`
}

func (d Diagnostic) MarshalJSON() ([]byte, error) {
	return json.Marshal(diagnosticWire{diagnosticFields(d), d.Elapsed.Milliseconds()})
}

func (d *Diagnostic) UnmarshalJSON(data []byte) error {
	var w diagnosticWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*d = Diagnostic(w.diagnosticFields)
	d.Elapsed = time.Duration(w.ElapsedMS) * time.Millisecond
	return nil
}

// Summary returns a diagnostic holding only the Summary fields. It names each
// field it keeps, so a field added to Diagnostic stays out of summary surfaces
// until it is added here.
func (d Diagnostic) Summary() Diagnostic {
	return Diagnostic{
		ID: d.ID, Time: d.Time, Launcher: d.Launcher, WorkingDir: d.WorkingDir,
		Class: d.Class, NextStep: d.NextStep, Step: d.Step, Elapsed: d.Elapsed,
		Exit: d.Exit, Resolution: d.Resolution,
		InitializeName: d.InitializeName, InitializeVersion: d.InitializeVersion,
		AgentVersion: d.AgentVersion,
	}
}

// Input is everything Build needs about one failed launch. Resolved is true
// when Lookup succeeded and Profile is the profile that was launched.
type Input struct {
	Root, ID   string
	Profile    acpprofile.Profile
	Resolved   bool
	Env        []string
	Launcher   Launcher
	WorkingDir string
	Err        error
	Now        time.Time
}

// Build classifies a failed launch from the profile's inventory facts and the
// launch error. It returns false when there is nothing to report: no error, or
// a launch the caller cancelled. When the profile did not resolve there is no
// profile to probe, so Build never runs the agent.
func Build(ctx context.Context, in Input) (Diagnostic, bool) {
	if in.Err == nil || errors.Is(in.Err, context.Canceled) {
		return Diagnostic{}, false
	}
	d := Diagnostic{ID: in.ID, Time: in.Now, Launcher: in.Launcher, WorkingDir: in.WorkingDir, Error: in.Err.Error()}
	d.PATH, _ = lookupEnv(in.Env, "PATH")

	entry, found, inspectErr := acpprofile.Inspect(in.Root, in.ID)
	if inspectErr != nil {
		d.Resolution.RegistryError = inspectErr.Error()
	} else if found {
		d.Resolution = ResolutionFrom(entry)
	}
	d.Class = classify(d.Resolution, found && entry.Registered, in.Resolved, inspectErr, in.Err)

	if le, ok := errors.AsType[*acpclient.LaunchError](in.Err); ok {
		d.Step, d.Elapsed, d.Exit, d.Peer, d.Stderr = string(le.Step), le.Elapsed, le.Exit, le.Peer, le.Stderr
		d.InitializeName, d.InitializeVersion = le.InitializeName, le.InitializeVersion
	}
	if in.Resolved {
		secrets := in.Profile.Secrets(in.Profile.NewCommand(ctx, in.WorkingDir))
		d.AgentVersion = acpclient.ScrubIdentity(in.Profile.Version(ctx), secrets)
		for _, name := range in.Profile.DeclaredEnv() {
			_, set := lookupEnv(in.Env, name)
			d.DeclaredEnv = append(d.DeclaredEnv, EnvName{Name: name, Set: set})
		}
	}
	if u, err := user.Current(); err == nil {
		d.Account = u.Username
	}
	d.NextStep = nextStep(d)
	return d, true
}

// LookupEnv returns the last value env assigns to name, as exec resolves
// duplicates.
func LookupEnv(env []string, name string) (value string, set bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value, set = v, true
		}
	}
	return value, set
}

func lookupEnv(env []string, name string) (value string, set bool) {
	return LookupEnv(env, name)
}
