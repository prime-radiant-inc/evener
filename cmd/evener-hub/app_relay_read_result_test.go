package hub

import (
	"testing"
)

// finish settles a relay read's handoff exactly once and releases the relay
// lease exactly once, whichever way the first call decides it. A second call is
// a no-op that reports false.
func TestHubThreadReadResultFinishSettlesOnce(t *testing.T) {
	tests := []struct {
		name        string
		result      func(handoff *guardedRelayHandoff, release func()) *hubThreadReadResult
		commit      bool
		wantFirst   bool
		wantCommits int
		wantAborts  int
		wantRelease int
	}{
		{
			name:   "nil result",
			result: func(*guardedRelayHandoff, func()) *hubThreadReadResult { return nil },
			commit: true,
		},
		{
			name: "no handoff",
			result: func(_ *guardedRelayHandoff, release func()) *hubThreadReadResult {
				return &hubThreadReadResult{release: release}
			},
			commit: true,
		},
		{
			name: "commit",
			result: func(handoff *guardedRelayHandoff, release func()) *hubThreadReadResult {
				return &hubThreadReadResult{handoff: handoff, release: release}
			},
			commit:      true,
			wantFirst:   true,
			wantCommits: 1,
			wantRelease: 1,
		},
		{
			name: "abort",
			result: func(handoff *guardedRelayHandoff, release func()) *hubThreadReadResult {
				return &hubThreadReadResult{handoff: handoff, release: release}
			},
			commit:      false,
			wantFirst:   true,
			wantAborts:  1,
			wantRelease: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handoff := &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true}
			if !handoff.Prepare() {
				t.Fatal("fixture handoff refused to prepare")
			}
			releases := 0
			result := tt.result(handoff, func() { releases++ })

			if got := result.finish(tt.commit); got != tt.wantFirst {
				t.Fatalf("first finish = %v, want %v", got, tt.wantFirst)
			}
			if got := result.finish(tt.commit); got {
				t.Fatal("second finish reported a settlement")
			}
			_, commits, aborts := handoff.callCounts()
			if commits != tt.wantCommits || aborts != tt.wantAborts || releases != tt.wantRelease {
				t.Fatalf("commits=%d aborts=%d releases=%d, want %d/%d/%d", commits, aborts, releases, tt.wantCommits, tt.wantAborts, tt.wantRelease)
			}
		})
	}
}
