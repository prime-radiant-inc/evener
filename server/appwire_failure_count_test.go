package server

import "testing"

// A running session is exactly the reader the failure count was built for — the
// person watching a long run, who cannot tell whether anything has gone wrong
// without scrolling all of it. Before this, the figure only arrived once the
// session was cold and the hub could scan the finished transcript (kata 12rq).
func TestAppThreadCarriesTheLiveFailureCount(t *testing.T) {
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "active"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.failedToolCalls = 6; e.failuresMeasured = true })

	thread := srv.appThread()
	if thread.Evener.FailedToolCalls == nil {
		t.Fatal("appThread().Evener.FailedToolCalls = nil, want the running session's count")
	}
	if got := *thread.Evener.FailedToolCalls; got != 6 {
		t.Fatalf("appThread().Evener.FailedToolCalls = %d, want 6", got)
	}
}

func TestAppThreadCarriesAMeasuredZero(t *testing.T) {
	// Zero renders nothing, but it is a claim the daemon is entitled to make:
	// the session was counted and nothing failed. It has to reach the wire as 0
	// rather than as absent, so the two cases stay distinguishable downstream.
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "active"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.failedToolCalls = 0; e.failuresMeasured = true })

	thread := srv.appThread()
	if thread.Evener.FailedToolCalls == nil {
		t.Fatal("appThread().Evener.FailedToolCalls = nil, want a measured 0")
	}
	if got := *thread.Evener.FailedToolCalls; got != 0 {
		t.Fatalf("appThread().Evener.FailedToolCalls = %d, want 0", got)
	}
}

func TestAppThreadOmitsAnUnmeasuredFailureCount(t *testing.T) {
	// The load-bearing case. A session nobody counted must arrive absent, not
	// as a comforting zero: a partial or fabricated figure wears session-level
	// authority while under-reporting, which is worse than saying nothing.
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "active"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.failedToolCalls = 0; e.failuresMeasured = false })

	thread := srv.appThread()
	if thread.Evener.FailedToolCalls != nil {
		t.Fatalf("appThread().Evener.FailedToolCalls = %d, want absent when nobody counted", *thread.Evener.FailedToolCalls)
	}
}

func TestAppThreadOmitsTheFailureCountOnADaemonThatNeverWiredIt(t *testing.T) {
	// An old daemon (or a source-backed thread that omits the field) never
	// installs the callback. Absence is the honest report; the client renders
	// nothing.
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "active"})

	thread := srv.appThread()
	if thread.Evener.FailedToolCalls != nil {
		t.Fatalf("appThread().Evener.FailedToolCalls = %d, want absent with no callback", *thread.Evener.FailedToolCalls)
	}
}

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
