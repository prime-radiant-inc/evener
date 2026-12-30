package naming

import (
	"errors"
	"testing"
	"time"
)

// A session that already has a title only accepts a compaction-derived name, and
// only when the title it holds was itself derived from the prompt or from a
// compaction; a user-chosen title is never replaced.
func TestShouldApplySessionNameLockedPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		value, source string
		incoming      string
		want          bool
	}{
		{"untitled accepts a prompt name", "", "", SourcePrompt, true},
		{"untitled accepts a compaction name", "", "", SourceCompaction, true},
		{"prompt title accepts a compaction name", "named", SourcePrompt, SourceCompaction, true},
		{"compaction title accepts a compaction name", "named", SourceCompaction, SourceCompaction, true},
		{"prompt title keeps against a prompt name", "named", SourcePrompt, SourcePrompt, false},
		{"user title keeps against a prompt name", "named", SourceUser, SourcePrompt, false},
		{"user title keeps against a compaction name", "named", SourceUser, SourceCompaction, false},
		{"user title keeps against an unknown source", "named", SourceUser, "unknown", false},
	} {
		n := Restore(tc.value, tc.source, time.Time{})
		if got := n.AcceptsSource(tc.incoming); got != tc.want {
			t.Errorf("%s: AcceptsSource = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSessionNameOwnerKeepsUserRenameBeforeGeneratedResults pins precedence on
// the naming state: once a user rename has landed, a pending prompt or
// compaction result offered afterward is refused and the user title remains.
func TestSessionNameOwnerKeepsUserRenameBeforeGeneratedResults(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 7, 0, 0, 0, time.UTC)
	var n State
	if !n.AcceptsSource(SourcePrompt) || !n.AcceptsSource(SourceCompaction) {
		t.Fatal("untitled naming state must accept both generated sources")
	}
	n.ApplyUser("User Chosen Title", now)
	for _, source := range []string{SourcePrompt, SourceCompaction} {
		if n.AcceptsSource(source) {
			t.Fatalf("user rename must refuse a later %s result", source)
		}
	}
	if n.status.Name != "User Chosen Title" || n.status.Source != SourceUser || !n.status.Assigned || !n.status.UpdatedAt.Equal(now) {
		t.Fatalf("naming state = %q from %q set=%v updated=%v, want the user rename", n.status.Name, n.status.Source, n.status.Assigned, n.status.UpdatedAt)
	}
}

// TestSessionNameOwnerDropsGeneratedResultForNewerCompaction pins the complete
// generated-name acceptance decision: source precedence and the fold
// publication staleness gate apply together at completion.
func TestSessionNameOwnerDropsGeneratedResultForNewerCompaction(t *testing.T) {
	t.Parallel()
	var n State
	now := time.Date(2026, 12, 29, 7, 0, 0, 0, time.UTC)
	n.ApplyGenerated(Result{Name: "Prompt Title", Source: SourcePrompt}, now)
	if !n.AcceptsGeneratedName(SourceCompaction, 5, 5) {
		t.Fatal("current prompt title must accept the newest compaction refresh")
	}
	if n.AcceptsGeneratedName(SourceCompaction, 4, 5) {
		t.Fatal("result from an older fold must be dropped after a newer compaction published")
	}
	if n.AcceptsGeneratedName(SourcePrompt, UngatedFoldRevision, 5) {
		t.Fatal("ungated result must still obey prompt-over-prompt precedence")
	}
	if !n.AcceptsGeneratedName(SourceCompaction, UngatedFoldRevision, 5) {
		t.Fatal("ungated compaction refresh must pass the revision check when precedence allows it")
	}
	n.ApplyUser("User Chosen Title", now)
	if n.AcceptsGeneratedName(SourceCompaction, 5, 5) {
		t.Fatal("user rename must reject even the newest compaction refresh")
	}
	if n.AcceptsGeneratedName(SourcePrompt, UngatedFoldRevision, 5) {
		t.Fatal("user rename must reject an ungated prompt result")
	}
}

// TestSessionNameOwnerTracksPendingAttemptsAndQuota pins the pending-attempt
// bookkeeping and quota-exhaustion latch the Session consults at launch and
// failure-completion points.
func TestSessionNameOwnerTracksPendingAttemptsAndQuota(t *testing.T) {
	t.Parallel()
	var n State
	if !n.BeginPromptAttempt() {
		t.Fatal("untitled naming state must accept an initial prompt attempt")
	}
	if n.BeginPromptAttempt() {
		t.Fatal("in-flight prompt attempt must refuse another")
	}
	if n.status.Pending != 1 || !n.status.PromptPending {
		t.Fatalf("pending state = %d promptPending=%v, want one in-flight attempt", n.status.Pending, n.status.PromptPending)
	}
	n.EndAttempt()
	if n.status.Pending != 0 {
		t.Fatalf("pending = %d after finish, want none registered", n.status.Pending)
	}
	n.ClearPromptPendingAfterAttempt(errors.New("naming failed"))
	if n.status.PromptPending {
		t.Fatal("failed prompt attempt left promptPending set")
	}
	if !n.QuotaAllowsAttempt() || !n.SuppressQuotaExhausted() || n.SuppressQuotaExhausted() || n.QuotaAllowsAttempt() {
		t.Fatal("quota latch did not suppress once and stay latched")
	}
	n.ClearQuotaSuppression()
	if !n.QuotaAllowsAttempt() {
		t.Fatal("cleared quota latch still refused attempts")
	}
}
