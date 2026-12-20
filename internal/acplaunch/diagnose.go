package acplaunch

import (
	"context"
	"errors"
	"os/user"
	"time"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
)

// Input is everything Diagnose needs about one failed launch. Resolved is true
// when Lookup succeeded and Profile is the profile that was launched.
type Input struct {
	Root, ID   string
	Profile    acpprofile.Profile
	Resolved   bool
	Env        []string
	Launcher   acpdiag.Launcher
	WorkingDir string
	Err        error
	Now        time.Time
	// KeepCancelled reports a cancelled launch too, for a caller that is
	// stopped from outside and whose stopper decides what the stop means.
	KeepCancelled bool
	// SandboxRefused reports that the hub's launch admission refused the launch;
	// no harness ran.
	SandboxRefused bool
}

// Diagnose classifies a failed launch from the profile's inventory facts and
// the launch error. It returns false when there is nothing to report: no
// error, or a launch the caller cancelled unless Input.KeepCancelled is set.
// When the profile did not resolve there is no profile to probe, so Diagnose
// never runs the agent.
func Diagnose(ctx context.Context, in Input) (acpdiag.Diagnostic, bool) {
	if in.Err == nil || (errors.Is(in.Err, context.Canceled) && !in.KeepCancelled) {
		return acpdiag.Diagnostic{}, false
	}
	if in.KeepCancelled {
		// The probes below must outlive the cancellation they report.
		ctx = context.WithoutCancel(ctx)
	}
	d := acpdiag.Diagnostic{ID: in.ID, Time: in.Now, Launcher: in.Launcher, WorkingDir: in.WorkingDir, Error: in.Err.Error()}
	d.PATH, _ = acpdiag.LookupEnv(in.Env, "PATH")

	entry, found, inspectErr := acpprofile.Inspect(in.Root, in.ID)
	if inspectErr != nil {
		d.Resolution.RegistryError = inspectErr.Error()
	} else if found {
		d.Resolution = acpdiag.ResolutionFrom(entry)
	}
	resolved := in.Resolved && !in.SandboxRefused
	d.Class = classify(d.Resolution, in.SandboxRefused, found && entry.Registered, found && entry.Installed, resolved, inspectErr, in.Err)

	if le, ok := errors.AsType[*acpclient.LaunchError](in.Err); ok {
		d.Step, d.ElapsedMS, d.Exit, d.Stderr = string(le.Step), le.Elapsed.Milliseconds(), acpdiag.Exit(le.Exit), le.Stderr
		d.Peer = (*acpdiag.PeerError)(le.Peer)
		d.InitializeName, d.InitializeVersion = le.InitializeName, le.InitializeVersion
	}
	if resolved {
		secrets := in.Profile.Secrets(in.Profile.NewCommand(ctx, in.WorkingDir))
		d.AgentVersion = acpclient.ScrubIdentity(in.Profile.Version(ctx), secrets)
		for _, name := range in.Profile.DeclaredEnv() {
			_, set := acpdiag.LookupEnv(in.Env, name)
			d.DeclaredEnv = append(d.DeclaredEnv, acpdiag.EnvName{Name: name, Set: set})
		}
	}
	if u, err := user.Current(); err == nil {
		d.Account = u.Username
	}
	d.NextStep = acpdiag.NextStep(d)
	return d, true
}
