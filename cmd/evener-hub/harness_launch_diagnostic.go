package hub

import (
	"context"
	"errors"
	"os"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
)

// launchDiagnosticError is a launch failure that carries the diagnostic built
// for it. It adds no text to the message and keeps the error chain, so the
// refused-before-creation and exit-code lookups see through it.
type launchDiagnosticError struct {
	err        error
	diagnostic acpdiag.Diagnostic
}

func (e launchDiagnosticError) Error() string { return e.err.Error() }
func (e launchDiagnosticError) Unwrap() error { return e.err }

// withLaunchDiagnostic attaches d to err. It returns err unchanged when there
// is no diagnostic.
func withLaunchDiagnostic(err error, d acpdiag.Diagnostic, ok bool) error {
	if !ok {
		return err
	}
	return launchDiagnosticError{err: err, diagnostic: d}
}

func launchDiagnosticOf(err error) (acpdiag.Diagnostic, bool) {
	e, ok := errors.AsType[launchDiagnosticError](err)
	if !ok {
		return acpdiag.Diagnostic{}, false
	}
	return e.diagnostic, true
}

// hubRefusalDiagnostic diagnoses a launch the hub refused before any worker
// ran. The profile did not resolve, so there is nothing to probe and the agent
// never runs. It writes no profile record: nothing was launched.
func hubRefusalDiagnostic(ctx context.Context, id string, launcher acpdiag.Launcher, workingDir string, err error, sandboxRefused bool) (acpdiag.Diagnostic, bool) {
	root, rootErr := userdirs.DefaultStateRoot()
	if rootErr != nil {
		return acpdiag.Diagnostic{}, false
	}
	return acplaunch.Diagnose(ctx, acplaunch.Input{
		Root: root, ID: id, Launcher: launcher, WorkingDir: workingDir,
		Env: os.Environ(), Err: err, Now: time.Now(), SandboxRefused: sandboxRefused,
	})
}

// withWireDiagnostic puts d on a launch refusal as data, beside the rendered
// text clients show and copy. The error's code, message, standard data and any
// missing-program fact stay. It returns wire unchanged when there is no
// diagnostic.
func withWireDiagnostic(wire appwire.WireError, d acpdiag.Diagnostic, ok bool) appwire.WireError {
	if !ok {
		return wire
	}
	data, _ := wire.Data.(appwire.HarnessMissingErrorData)
	data.ErrorData, _ = appwire.ErrorDataOf(wire.Data)
	diagnostic := harnessDiagnosticWire(d)
	data.Diagnostic = &diagnostic
	data.DiagnosticText = acpdiag.Render(d)
	wire.Data = data
	return wire
}
