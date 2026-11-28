package appsource

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

// File input is a hub-level feature the forwarding hub must carry and the
// remote hub must advertise; the remote daemon's own claim is the other half.
func TestRemoteCapabilitiesFileInputMask(t *testing.T) {
	t.Parallel()
	daemon := appwire.ThreadCapabilities{FileInput: true}
	for _, tc := range []struct {
		name            string
		peerFeature     bool
		daemonSupported bool
		want            bool
	}{
		{"both sides support it", true, true, true},
		{"peer hub disclaims it", false, true, false},
		{"remote daemon does not claim it", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			features := appwire.FeatureSet{FileInput: tc.peerFeature}
			forwarded := forwardedRemoteThreadCapabilities(features)
			remoteDaemon := daemon
			remoteDaemon.FileInput = tc.daemonSupported
			got := maskRemoteThreadCapabilities(remoteDaemon, forwarded)
			if got.FileInput != tc.want {
				t.Fatalf("masked FileInput = %v, want %v", got.FileInput, tc.want)
			}
		})
	}
}
