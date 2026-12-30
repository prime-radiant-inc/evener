package agent

import (
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// ---------------------------------------------------------------------------
// formatQuietWindow
// ---------------------------------------------------------------------------

func TestFormatQuietWindow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		window time.Duration
		want   string
	}{
		{time.Minute, "1m"},
		{10 * time.Minute, "10m"},
		{30 * time.Second, "30s"},
		{90 * time.Second, "1m30s"},
		{50 * time.Millisecond, "50ms"},
		{0, "0s"},
	}
	for _, tc := range tests {
		if got := formatQuietWindow(tc.window); got != tc.want {
			t.Errorf("formatQuietWindow(%v) = %q, want %q", tc.window, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// watchEndedUnfiredMessage
// ---------------------------------------------------------------------------

func TestWatchEndedUnfiredMessage(t *testing.T) {
	t.Parallel()
	msg := watchEndedUnfiredMessage("job_123", "completed", "exit 0", 5000)
	if !strings.Contains(msg, "job_123") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "completed") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "exit 0") {
		t.Fatalf("expected reason in message: %q", msg)
	}
	if !strings.Contains(msg, "5000") {
		t.Fatalf("expected output_bytes in message: %q", msg)
	}
	if !strings.Contains(msg, "never matched") {
		t.Fatalf("expected 'never matched' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartMessage("job_456", "running")
	if !strings.Contains(msg, "job_456") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "running") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartSessionMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartSessionMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartSessionMessage()
	if !strings.Contains(msg, "session restarted") {
		t.Fatalf("expected 'session restarted' in message: %q", msg)
	}
	if !strings.Contains(msg, "re-arm") {
		t.Fatalf("expected 're-arm' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartDelegateMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartDelegateMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartDelegateMessage("dlg_abc")
	if !strings.Contains(msg, "dlg_abc") {
		t.Fatalf("expected source in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchSendStateLess
// ---------------------------------------------------------------------------

func TestWatchSendStateLess(t *testing.T) {
	t.Parallel()
	t1 := time.Now()
	t2 := t1.Add(time.Second)
	a := &jobstore.WatchSendState{CreatedAt: t1, UpdatedAt: t1, UpdateSeq: 1, Key: jobstore.WatchSendKey{VisibleSessionID: "a"}}
	b := &jobstore.WatchSendState{CreatedAt: t2, UpdatedAt: t2, UpdateSeq: 2, Key: jobstore.WatchSendKey{VisibleSessionID: "b"}}
	if !watchSendStateLess(a, b) {
		t.Fatalf("expected a < b")
	}
	if watchSendStateLess(b, a) {
		t.Fatalf("expected b >= a")
	}
}
