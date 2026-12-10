package envvars

import "testing"

// TestEVENERLaunchConfigRootIsRegistered pins the launch-config root the hub
// forwards to its spawned sessions as a supported environment variable, so
// Find() answers for it and its production reader is registered.
func TestEVENERLaunchConfigRootIsRegistered(t *testing.T) {
	v, ok := Find("EVENER_LAUNCH_CONFIG_ROOT")
	if !ok {
		t.Fatal("EVENER_LAUNCH_CONFIG_ROOT is not registered")
	}
	if v.Name != "EVENER_LAUNCH_CONFIG_ROOT" {
		t.Fatalf("Find(%q).Name = %q, want EVENER_LAUNCH_CONFIG_ROOT", "EVENER_LAUNCH_CONFIG_ROOT", v.Name)
	}
}
