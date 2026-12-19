package hub

import (
	"encoding/json"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
)

// harnessCandidatesWire converts the copies of a program that are not the one
// launched. An empty input yields nil so the field stays off the wire.
func harnessCandidatesWire(cs []acpprofile.Candidate) []appwire.HarnessCandidate {
	if len(cs) == 0 {
		return nil
	}
	out := make([]appwire.HarnessCandidate, len(cs))
	for i, c := range cs {
		out[i] = appwire.HarnessCandidate{Program: c.Program, Path: c.Path, State: string(c.State)}
	}
	return out
}

// harnessMissingWire converts the program a harness needs. Nil stays nil.
func harnessMissingWire(m *acpprofile.MissingFact) *appwire.HarnessMissing {
	if m == nil {
		return nil
	}
	return &appwire.HarnessMissing{Program: m.Program, Install: m.Install}
}

// harnessDiagnosticWire converts a recorded failure. It reads fields by name
// so the record's types can change without touching it. Pass Summary() for a
// Settings row: every Detail field it copies is empty then.
func harnessDiagnosticWire(d acpdiag.Diagnostic) appwire.HarnessDiagnostic {
	w := appwire.HarnessDiagnostic{
		ID: d.ID, Launcher: string(d.Launcher), WorkingDir: d.WorkingDir,
		Class: string(d.Class), Headline: acpdiag.Headline(d), NextStep: d.NextStep,
		Step: d.Step, ElapsedMS: d.ElapsedMS,
		Exit: appwire.HarnessExit{Code: d.Exit.Code, Signal: d.Exit.Signal, ByEvener: d.Exit.ByEvener, Confirmed: d.Exit.Confirmed},
		Resolution: appwire.HarnessResolution{
			Source: d.Resolution.Source, RegistryPath: d.Resolution.RegistryPath,
			Connector: d.Resolution.Connector, ConnectorVersion: d.Resolution.ConnectorVersion,
			Agent: d.Resolution.Agent, AgentPath: d.Resolution.AgentPath, Command: d.Resolution.Command,
			AgentRealPath: d.Resolution.AgentRealPath, Node: d.Resolution.Node,
			Missing:       harnessMissingWire(d.Resolution.Missing),
			LaunchBlocked: d.Resolution.LaunchBlocked,
			Shadowed:      harnessCandidatesWire(d.Resolution.Shadowed),
			RegistryError: d.Resolution.RegistryError,
		},
		InitializeName: d.InitializeName, InitializeVersion: d.InitializeVersion, AgentVersion: d.AgentVersion,
		Path: d.PATH, Account: d.Account, Stderr: d.Stderr, Error: d.Error,
	}
	if !d.Time.IsZero() {
		w.Time = d.Time.UnixMilli()
	}
	for _, e := range d.DeclaredEnv {
		w.DeclaredEnv = append(w.DeclaredEnv, appwire.HarnessEnvName{Name: e.Name, Set: e.Set})
	}
	if d.Peer != nil {
		w.Peer = &appwire.HarnessPeerError{Code: d.Peer.Code, Message: d.Peer.Message, Data: json.RawMessage(d.Peer.Data)}
	}
	return w
}
