package server

import "testing"

// TestAppThreadFailureCount tables the count's measured and unmeasured cases:
// a measured count reaches thread/read, while an unmeasured figure stays
// absent whether its source reports zero or a non-zero count.
func TestAppThreadFailureCount(t *testing.T) {
	cases := []struct {
		name       string
		install    bool
		count      int
		measured   bool
		wantCount  int
		wantAbsent bool
	}{
		{name: "carries the live count", install: true, count: 6, measured: true, wantCount: 6},
		{name: "carries a measured zero", install: true, count: 0, measured: true, wantCount: 0},
		{name: "omits an unmeasured zero", install: true, count: 0, measured: false, wantAbsent: true},
		{name: "omits an unmeasured non-zero count", install: true, count: 3, measured: false, wantAbsent: true},
		{name: "omits the count on a daemon that never wired it", wantAbsent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			seedStatus(srv, StatusInfo{SessionID: "s1", State: "active"})
			if tc.install {
				setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
					e.failedToolCalls = tc.count
					e.failuresMeasured = tc.measured
				})
			}

			thread := srv.appThread()
			if tc.wantAbsent {
				if thread.Evener.FailedToolCalls != nil {
					t.Fatalf("appThread().Evener.FailedToolCalls = %d, want absent", *thread.Evener.FailedToolCalls)
				}
				return
			}
			if thread.Evener.FailedToolCalls == nil {
				t.Fatalf("appThread().Evener.FailedToolCalls = nil, want %d", tc.wantCount)
			}
			if got := *thread.Evener.FailedToolCalls; got != tc.wantCount {
				t.Fatalf("appThread().Evener.FailedToolCalls = %d, want %d", got, tc.wantCount)
			}
		})
	}
}
