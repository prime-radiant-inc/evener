// Package acpdiag defines the classified diagnostic of a failed ACP harness
// launch, renders it per audience, and owns the per-profile record of the
// latest failure. It imports neither the ACP client nor the SDK. Nothing here
// decides whether a harness may launch.
package acpdiag

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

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
	// Command is a manual entry's configured executable: resolved when it
	// exists, otherwise the path the entry names.
	Command       string                  `json:"command,omitempty"`
	AgentRealPath string                  `json:"agent_real_path,omitempty"`
	Node          string                  `json:"node,omitempty"`
	Missing       *acpprofile.MissingFact `json:"missing,omitempty"`
	LaunchBlocked bool                    `json:"launch_blocked,omitempty"`
	Shadowed      []acpprofile.Candidate  `json:"shadowed,omitempty"`
	// RegistryError is the registry's read error. It is Detail tier: the
	// parser can quote a mistyped manual-entry value.
	RegistryError string `json:"registry_error,omitempty"`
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

// Exit describes how the harness process ended. Code and Signal are valid only
// when Confirmed.
type Exit struct {
	Code   int    `json:"code"`
	Signal string `json:"signal"`
	// ByEvener means Evener killed the process: its teardown, its context, or
	// its command's own cancellation.
	ByEvener bool `json:"by_evener"`
	// Confirmed means the process was reaped.
	Confirmed bool `json:"confirmed"`
}

// PeerError is the JSON-RPC error the harness itself replied with.
type PeerError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	// Data is the peer's error data, omitted when larger than 4 KiB.
	Data json.RawMessage `json:"data,omitempty"`
}

// Diagnostic describes one failed harness launch. ID is the profile id.
// NextStep is what the operator does about Class. PATH, Account, DeclaredEnv,
// Peer, Stderr and Error are the Detail tier. Error is Evener's own text for
// the failure, which never carries harness output.
type Diagnostic struct {
	ID                string     `json:"id"`
	Time              time.Time  `json:"time"`
	Launcher          Launcher   `json:"launcher"`
	WorkingDir        string     `json:"working_dir,omitempty"`
	Class             Class      `json:"class"`
	NextStep          string     `json:"next_step"`
	Step              string     `json:"step,omitempty"`
	ElapsedMS         int64      `json:"elapsed_ms"`
	Exit              Exit       `json:"exit"`
	Resolution        Resolution `json:"resolution"`
	InitializeName    string     `json:"initialize_name,omitempty"`
	InitializeVersion string     `json:"initialize_version,omitempty"`
	AgentVersion      string     `json:"agent_version,omitempty"`
	PATH              string     `json:"path,omitempty"`
	Account           string     `json:"account,omitempty"`
	DeclaredEnv       []EnvName  `json:"declared_env,omitempty"`
	Peer              *PeerError `json:"peer,omitempty"`
	Stderr            string     `json:"stderr,omitempty"`
	Error             string     `json:"error,omitempty"`
}

// Summary returns a diagnostic holding only the Summary fields. It names each
// field it keeps, so a field added to Diagnostic stays out of summary surfaces
// until it is added here.
func (d Diagnostic) Summary() Diagnostic {
	return Diagnostic{
		ID: d.ID, Time: d.Time, Launcher: d.Launcher, WorkingDir: d.WorkingDir,
		Class: d.Class, NextStep: d.NextStep, Step: d.Step, ElapsedMS: d.ElapsedMS,
		Exit: d.Exit, Resolution: d.Resolution.summary(),
		InitializeName: d.InitializeName, InitializeVersion: d.InitializeVersion,
		AgentVersion: d.AgentVersion,
	}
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

// summary returns the Resolution fields a Summary keeps. It names each one, so
// a field added to Resolution stays out of summary surfaces until it is added
// here.
func (r Resolution) summary() Resolution {
	return Resolution{
		Source: r.Source, RegistryPath: r.RegistryPath,
		Connector: r.Connector, ConnectorVersion: r.ConnectorVersion,
		Agent: r.Agent, AgentPath: r.AgentPath, Command: r.Command,
		AgentRealPath: r.AgentRealPath, Node: r.Node, Missing: r.Missing,
		LaunchBlocked: r.LaunchBlocked, Shadowed: r.Shadowed,
	}
}
