package launchconfig

import (
	"os"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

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
		return identifier.Project{}, appwire.InvalidParams("the ACP process cannot enforce the configured native sandbox")
	}
	return resolved.Project, nil
}
