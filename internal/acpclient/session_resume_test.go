//go:build unix

package acpclient

import (
	"testing"
)

// TestSessionSupportsResumeReadsInitializeCapabilities pins the per-session
// capability fact: a peer that advertises sessionCapabilities.resume on
// initialize reports it, and a peer that advertises nothing does not. Reading
// the advertisement is a session-local fact; it never closes resumability.
func TestSessionSupportsResumeReadsInitializeCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		want bool
	}{
		{name: "advertised", mode: "resume-new", want: true},
		{name: "not advertised", mode: "stream", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := deadline(t)
			cmd := command(t, tc.mode)
			s, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil)
			if err != nil {
				t.Fatalf("open the %s peer: %v", tc.mode, err)
			}
			t.Cleanup(func() { _ = s.Close() })

			advertised, ok := any(s).(interface{ SupportsResume() bool })
			if !ok {
				t.Fatalf("*acpclient.Session does not expose SupportsResume()")
			}
			if got := advertised.SupportsResume(); got != tc.want {
				t.Fatalf("SupportsResume() = %v for a peer that advertised resume = %v", got, tc.want)
			}
		})
	}
}
