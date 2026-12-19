package hub

import (
	"context"
	"errors"
	"os"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpdiag/diagwire"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/launchconfig"
)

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
	diagnostic := diagwire.Wire(d)
	data.Diagnostic = &diagnostic
	data.DiagnosticText = acpdiag.Render(d)
	wire.Data = data
	return wire
}

// admissionRefusal is the wire refusal for a launch that ACP admission
// rejected. Only a sandbox the ACP process cannot enforce is a harness
// diagnosis; an unreadable launch config keeps its own error, which names the
// cause.
func admissionRefusal(ctx context.Context, id string, launcher acpdiag.Launcher, workingDir string, err error) appwire.WireError {
	wire := appserver.WireError(err)
	if !errors.Is(err, launchconfig.ErrACPSandboxRequired) {
		return wire
	}
	d, ok := hubRefusalDiagnostic(ctx, id, launcher, workingDir, err, true)
	return withWireDiagnostic(wire, d, ok)
}
