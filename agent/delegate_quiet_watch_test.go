package agent

import (
	"context"
	"errors"
	"html"
	"strings"
	"testing"
	"time"
)

// A quiet attention witness identifies one delegate generation and stretch
// sequence.
func TestDelegateQuietAttentionID(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_123", generation: 2}
	got := delegateQuietAttentionID(lease)
	want := "quiet:dlg_123:2:1"
	if got != want {
		t.Fatalf("delegateQuietAttentionID = %q, want %q", got, want)
	}
}

func TestDelegateQuietAttentionIDForStretch(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_abc", generation: 5}
	tests := []struct {
		seq  uint64
		want string
	}{
		{0, "quiet:dlg_abc:5:0"},
		{1, "quiet:dlg_abc:5:1"},
		{99, "quiet:dlg_abc:5:99"},
	}
	for _, tc := range tests {
		if got := delegateQuietAttentionIDForStretch(lease, tc.seq); got != tc.want {
			t.Errorf("stretch(%d) = %q, want %q", tc.seq, got, tc.want)
		}
	}
}

func TestDelegateQuietAttentionContent(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_x<y>", generation: 1}
	at := time.Date(2026, 8, 23, 10, 0, 0, 0, time.UTC)
	got := delegateQuietAttentionContent(lease, delegateQuietWindow, at)
	if !strings.HasPrefix(got, "<delegate-notification") {
		t.Fatalf("expected delegate-notification wrapper, got %q", got)
	}
	// HTML-escaped delegate ID.
	if !strings.Contains(got, html.EscapeString("dlg_x<y>")) {
		t.Fatalf("expected escaped delegate ID in content, got %q", got)
	}
}

func TestDelegateQuietAttentionIDAndContent(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 3}
	id := delegateQuietAttentionID(lease)
	if id != "quiet:dlg_1:3:1" {
		t.Fatalf("quiet attention ID = %q, want quiet:dlg_1:3:1", id)
	}
	stretched := delegateQuietAttentionIDForStretch(lease, 5)
	if stretched != "quiet:dlg_1:3:5" {
		t.Fatalf("stretched ID = %q, want quiet:dlg_1:3:5", stretched)
	}
	content := delegateQuietAttentionContent(lease, delegateQuietWindow, time.Unix(1000, 0).UTC())
	if !strings.Contains(content, "dlg_1") {
		t.Fatalf("content = %q, missing delegate id", content)
	}
	if !strings.HasPrefix(content, "<delegate-notification") {
		t.Fatalf("content = %q, missing prefix", content)
	}
}

// TestCovRunDelegateQuietWatchdogTick_NilSession covers
// runDelegateQuietWatchdogTick nil guard.
func TestCovRunDelegateQuietWatchdogTick_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	err := s.runDelegateQuietWatchdogTick(delegateLease{}, time.Now())
	if !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
		t.Fatalf("nil session error = %v, want %v", err, errDelegateDeliveryReceiverUnavailable)
	}
}

// TestCovStartDelegateQuietWatchdog_NilCtx covers startDelegateQuietWatchdog
// with nil context.
func TestCovStartDelegateQuietWatchdog_NilCtx(t *testing.T) {
	t.Parallel()
	s := &Session{}
	var ctx context.Context
	cancel := s.startDelegateQuietWatchdog(ctx, delegateLease{})
	if cancel == nil {
		t.Fatal("cancel should not be nil")
	}
	cancel()
}

// TestCovReportActivity_NilController covers ReportActivity nil guard.
func TestCovReportActivity_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := c.ReportActivity(delegateLease{}, time.Now())
	if err == nil || !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("nil controller: %v", err)
	}
}

// TestCovBeginQuietAttention_NilReceiver covers BeginQuietAttention nil receiver.
func TestCovBeginQuietAttention_NilReceiver(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	_, err := c.BeginQuietAttention(nil, delegateLease{}, time.Now())
	if !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
		t.Fatalf("nil receiver error = %v, want %v", err, errDelegateDeliveryReceiverUnavailable)
	}
}

// TestCovCompleteQuietAttention_NilController covers CompleteQuietAttention nil guard.
func TestCovCompleteQuietAttention_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := c.CompleteQuietAttention(nil, false)
	if err == nil || !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("nil controller: %v", err)
	}
}
