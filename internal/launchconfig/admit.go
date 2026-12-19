package launchconfig

import (
	"errors"
	"os"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// ErrACPSandboxRequired marks the refusal AdmitACPLaunch returns when the
// configured native sandbox is one the ACP process cannot enforce. Any other
// error from AdmitACPLaunch is a launch config that could not be resolved.
var ErrACPSandboxRequired = errors.New("the ACP process cannot enforce the configured native sandbox")

// acpSandboxRefusalError is the wire refusal for ErrACPSandboxRequired. It keeps the
// invalid-params wire error and lets errors.Is find the sentinel.
type acpSandboxRefusalError struct{ wire appwire.WireError }

func (e acpSandboxRefusalError) Error() string { return e.wire.Error() }

func (e acpSandboxRefusalError) Unwrap() []error { return []error{e.wire, ErrACPSandboxRequired} }

// AdmitACPLaunch reads the launch layers only to detect isolation the ACP
// owner cannot enforce. A checkout cannot change the profile, its process env,
// or its state root; admitting the launch is what refuses a sandbox mode the
// ACP process cannot honor.
func AdmitACPLaunch(configRoot, workingDir string) (identifier.Project, error) {
	resolved, err := Resolve(configRoot, workingDir, Layer{})
	if err != nil {
		return identifier.Project{}, err
	}
	// Network egress is a sandbox setting; it has no effect with the mode off.
	// A checkout can request confinement but cannot waive the host's mode.
	host := Resolved{Effective: resolved.Layers[LayerGlobal]}
	host = ApplyRuntimeDefaults(host, os.Getenv, LaunchOptionSchema())
	needsSandbox := !SandboxIsOff(host.Effective.Sandbox)
	for _, layer := range resolved.Layers {
		if layer.Sandbox != "" && !SandboxIsOff(layer.Sandbox) {
			needsSandbox = true
			break
		}
	}
	if needsSandbox {
		return identifier.Project{}, acpSandboxRefusalError{wire: appwire.InvalidParams(ErrACPSandboxRequired.Error())}
	}
	return resolved.Project, nil
}
