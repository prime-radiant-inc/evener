package job

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/internal/testperm"
)

// TestContainsLegacyDelegateLifecycle covers all three legacy event kinds
// and the delegate-job-started path.
func TestContainsLegacyDelegateLifecycle(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		event jobstore.Event
		want  bool
	}{
		{"delegate_created", jobstore.Event{Kind: "delegate_created"}, true},
		{"delegate_stop_gate_closed", jobstore.Event{Kind: "delegate_stop_gate_closed"}, true},
		{"delegate_disposed", jobstore.Event{Kind: "delegate_disposed"}, true},
		{"delegate_job_started", jobstore.Event{Kind: jobstore.EventJobStarted, Type: "delegate"}, true},
		{"shell_job_started", jobstore.Event{Kind: jobstore.EventJobStarted, Type: jobstore.JobShell}, false},
		{"other_event", jobstore.Event{Kind: "other"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := containsLegacyDelegateLifecycle([]jobstore.Event{tc.event}); got != tc.want {
				t.Fatalf("containsLegacyDelegateLifecycle(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// TestLegacyDelegateJobIDs covers legacyDelegateJobIDs.
func TestLegacyDelegateJobIDs(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{Kind: jobstore.EventJobStarted, Type: "delegate", JobID: "job_d1"},
		{Kind: jobstore.EventJobStarted, Type: jobstore.JobShell, JobID: "job_s1"},
		{Kind: jobstore.EventJobStarted, Type: "delegate", JobID: "job_d2"},
	}
	ids := legacyDelegateJobIDs(events)
	if len(ids) != 2 {
		t.Fatalf("expected 2 legacy delegate job IDs, got %d", len(ids))
	}
	if _, ok := ids["job_d1"]; !ok {
		t.Error("expected job_d1 in legacy IDs")
	}
	if _, ok := ids["job_d2"]; !ok {
		t.Error("expected job_d2 in legacy IDs")
	}
	if _, ok := ids["job_s1"]; ok {
		t.Error("shell job should NOT be in legacy IDs")
	}
}

// TestFirstLegacyDelegateWatch_WatchSend covers the WatchSend path where
// the watchID comes from WatchSend.Key.WatchID.
func TestFirstLegacyDelegateWatch_WatchSend(t *testing.T) {
	t.Parallel()
	delegateJobIDs := map[string]struct{}{"job_d1": {}}
	events := []jobstore.Event{
		{
			WatchID: "",
			WatchSend: &jobstore.WatchSendState{
				Key: jobstore.WatchSendKey{
					WatchID:                 "watch_abc",
					WatchTarget:             "job_d1",
					ResolvedWatchedIdentity: "job_d1",
				},
			},
		},
	}
	watchID, ok := firstLegacyDelegateWatch(events, delegateJobIDs)
	if !ok {
		t.Fatal("expected ok=true for legacy watch via WatchSend")
	}
	if watchID != "watch_abc" {
		t.Fatalf("watchID = %q, want watch_abc", watchID)
	}
}

// TestFirstLegacyDelegateWatch_WatchTarget covers the Watch.Target path.
func TestFirstLegacyDelegateWatch_WatchTarget(t *testing.T) {
	t.Parallel()
	delegateJobIDs := map[string]struct{}{"job_d1": {}}
	events := []jobstore.Event{
		{
			WatchID: "watch_xyz",
			Watch: &jobstore.WatchEvent{
				Target: "job_d1",
				SendTo: "other",
			},
		},
	}
	watchID, ok := firstLegacyDelegateWatch(events, delegateJobIDs)
	if !ok {
		t.Fatal("expected ok=true for legacy watch via Watch.Target")
	}
	if watchID != "watch_xyz" {
		t.Fatalf("watchID = %q, want watch_xyz", watchID)
	}
}

// TestFirstLegacyDelegateWatch_NoLegacy covers the empty path.
func TestFirstLegacyDelegateWatch_NoLegacy(t *testing.T) {
	t.Parallel()
	delegateJobIDs := map[string]struct{}{"job_d1": {}}
	events := []jobstore.Event{
		{WatchID: "watch_ok", Watch: &jobstore.WatchEvent{Target: "job_shell1"}},
	}
	_, ok := firstLegacyDelegateWatch(events, delegateJobIDs)
	if ok {
		t.Fatal("expected ok=false for non-legacy watch")
	}
}

// TestFirstLegacyDelegateWatch_SortedMultiple covers the sort path.
func TestFirstLegacyDelegateWatch_SortedMultiple(t *testing.T) {
	t.Parallel()
	delegateJobIDs := map[string]struct{}{"job_d1": {}}
	events := []jobstore.Event{
		{WatchID: "watch_zzz", Watch: &jobstore.WatchEvent{Target: "job_d1"}},
		{WatchID: "watch_aaa", Watch: &jobstore.WatchEvent{Target: "job_d1"}},
	}
	watchID, ok := firstLegacyDelegateWatch(events, delegateJobIDs)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if watchID != "watch_aaa" {
		t.Fatalf("watchID = %q, want watch_aaa (sorted first)", watchID)
	}
}

func TestDelegateWatch_LegacyDelegateJobRowFailsClosed(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: "job_legacy", Type: jobstore.JobType(jobstore.DelegateResourceType)},
		{Kind: jobstore.EventWatchRegistered, WatchID: "watch_legacy", Watch: &jobstore.WatchEvent{Target: "job_legacy"}},
	}
	legacy := map[string]struct{}{"job_legacy": {}}
	watchID, found := firstLegacyDelegateWatch(events, legacy)
	if !found || watchID != "watch_legacy" {
		t.Fatalf("legacy delegate watch preflight = %q/%t", watchID, found)
	}
}

func writeJobJournal(t *testing.T, rows ...jobstore.Event) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendBatch(rows); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLegacyDelegateStateWarning(t *testing.T) {
	t.Parallel()
	started := time.Unix(10, 0).UTC()
	legacyJob := jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_legacy",
		Type: jobstore.JobType(jobstore.DelegateResourceType), StartedAt: &started,
	}
	stableJob := jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_shell",
		Type: jobstore.JobShell, StartedAt: &started,
	}
	tests := []struct {
		name      string
		rows      []jobstore.Event
		want      bool
		wantWatch string
	}{
		{
			name: "legacy lifecycle only",
			rows: []jobstore.Event{{Kind: "delegate_created"}, {Kind: "delegate_disposed"}},
			want: true,
		},
		{
			name: "legacy delegate job started only",
			rows: []jobstore.Event{legacyJob},
			want: true,
		},
		{
			name: "watch target",
			rows: []jobstore.Event{
				legacyJob,
				{Kind: "delegate_created"},
				{Kind: jobstore.EventWatchRegistered, WatchID: "watch_target", Watch: &jobstore.WatchEvent{Target: "job_legacy"}},
			},
			want:      true,
			wantWatch: "watch_target",
		},
		{
			name: "watch receiver",
			rows: []jobstore.Event{
				legacyJob,
				{Kind: jobstore.EventWatchRegistered, WatchID: "watch_receiver", Watch: &jobstore.WatchEvent{Target: "job_shell", SendTo: "job_legacy"}},
			},
			want:      true,
			wantWatch: "watch_receiver",
		},
		{
			name: "watch-send target",
			rows: []jobstore.Event{
				legacyJob,
				{Kind: jobstore.EventWatchSendPending, WatchID: "watch_send_target", WatchSend: &jobstore.WatchSendState{Key: jobstore.WatchSendKey{WatchTarget: "job_legacy"}}},
			},
			want:      true,
			wantWatch: "watch_send_target",
		},
		{
			name: "watch-send resolved watched identity",
			rows: []jobstore.Event{
				legacyJob,
				{Kind: jobstore.EventWatchSendPending, WatchSend: &jobstore.WatchSendState{Key: jobstore.WatchSendKey{WatchID: "watch_send_identity", ResolvedWatchedIdentity: "job_legacy"}}},
			},
			want:      true,
			wantWatch: "watch_send_identity",
		},
		{
			name: "watch-send resolved receiver",
			rows: []jobstore.Event{
				legacyJob,
				{Kind: jobstore.EventWatchSendPending, WatchSend: &jobstore.WatchSendState{Key: jobstore.WatchSendKey{WatchID: "watch_send_receiver", ResolvedSendTo: "job_legacy"}}},
			},
			want:      true,
			wantWatch: "watch_send_receiver",
		},
		{
			name: "stable shell records only",
			rows: []jobstore.Event{
				stableJob,
				{Kind: jobstore.EventWatchRegistered, WatchID: "watch_shell", Watch: &jobstore.WatchEvent{Target: "job_shell", SendTo: "session_receiver"}},
				{Kind: jobstore.EventWatchSendPending, WatchSend: &jobstore.WatchSendState{Key: jobstore.WatchSendKey{WatchID: "watch_shell", WatchTarget: "job_shell", ResolvedWatchedIdentity: "job_shell", ResolvedSendTo: "session_receiver"}}},
			},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			warning, ok := LegacyDelegateStateWarning(writeJobJournal(t, tc.rows...))
			if ok != tc.want {
				t.Fatalf("warning found = %t, want %t (%+v)", ok, tc.want, warning)
			}
			if !tc.want {
				if warning != (events.WarningData{}) {
					t.Fatalf("empty warning = %+v, want zero value", warning)
				}
				return
			}
			if warning.Code != events.WarningCodeLegacyDelegateState || warning.Source != "delegates" {
				t.Fatalf("warning = %+v, want legacy delegate state warning from delegates", warning)
			}
			if tc.wantWatch == "" {
				return
			}
			if !strings.Contains(warning.Message, tc.wantWatch) {
				t.Fatalf("warning message %q does not name legacy watch %q", warning.Message, tc.wantWatch)
			}
		})
	}
}

func TestLegacyDelegateStateWarningPicksFirstSortedLegacyWatch(t *testing.T) {
	t.Parallel()
	legacyJob := jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_legacy", Type: jobstore.JobType(jobstore.DelegateResourceType)}
	zzz := jobstore.Event{Kind: jobstore.EventWatchRegistered, WatchID: "watch_zzz", Watch: &jobstore.WatchEvent{Target: "job_legacy"}}
	aaa := jobstore.Event{Kind: jobstore.EventWatchRegistered, WatchID: "watch_aaa", Watch: &jobstore.WatchEvent{Target: "job_legacy"}}

	first, ok := LegacyDelegateStateWarning(writeJobJournal(t, legacyJob, zzz, aaa))
	if !ok {
		t.Fatal("expected a legacy delegate state warning")
	}
	second, ok := LegacyDelegateStateWarning(writeJobJournal(t, legacyJob, aaa, zzz))
	if !ok {
		t.Fatal("expected a legacy delegate state warning")
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("warning depends on journal row order: %+v vs %+v", first, second)
	}
	if !strings.Contains(first.Message, "watch_aaa") {
		t.Fatalf("warning message %q does not name first sorted legacy watch watch_aaa", first.Message)
	}
}

func TestLegacyDelegateStateWarningSkipsUnreadableJournal(t *testing.T) {
	t.Parallel()
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		if warning, ok := LegacyDelegateStateWarning(filepath.Join(t.TempDir(), "jobs.jsonl")); ok || warning != (events.WarningData{}) {
			t.Fatalf("missing journal reported %+v / %t", warning, ok)
		}
	})
	t.Run("corrupt", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "jobs.jsonl")
		if err := os.WriteFile(path, []byte("not-json\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if warning, ok := LegacyDelegateStateWarning(path); ok || warning != (events.WarningData{}) {
			t.Fatalf("corrupt journal reported %+v / %t", warning, ok)
		}
	})
	t.Run("permission denied", func(t *testing.T) {
		testperm.RequireUnreadablePathEnforced(t)
		path := writeJobJournal(t, jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_legacy", Type: jobstore.JobType(jobstore.DelegateResourceType)})
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		if warning, ok := LegacyDelegateStateWarning(path); ok || warning != (events.WarningData{}) {
			t.Fatalf("unreadable journal reported %+v / %t", warning, ok)
		}
	})
}

func TestRetiredDelegateJobIDs(t *testing.T) {
	t.Parallel()
	_, store := openJobStore(t)
	started := time.Unix(10, 0).UTC()
	if err := store.AppendBatch([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: "job_legacy", Type: jobstore.JobType(jobstore.DelegateResourceType), OwnerSessionID: owner, StartedAt: &started},
		{Kind: jobstore.EventJobStarted, TS: started, JobID: "job_shell", Type: jobstore.JobShell, OwnerSessionID: owner, StartedAt: &started},
	}); err != nil {
		t.Fatal(err)
	}
	retired, err := RetiredDelegateJobIDs(store)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct{}{"job_legacy": {}}
	if !reflect.DeepEqual(retired, want) {
		t.Fatalf("retired delegate job IDs = %v, want %v", retired, want)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := RetiredDelegateJobIDs(store); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("closed store error = %v, want %v", err, jobstore.ErrStoreClosed)
	}
}

func TestAddressedThroughRetiredDelegate(t *testing.T) {
	t.Parallel()
	retired := map[string]struct{}{"job_legacy": {}}
	for _, tc := range []struct {
		name string
		key  jobstore.WatchSendKey
		want bool
	}{
		{"watch target", jobstore.WatchSendKey{WatchTarget: "job_legacy"}, true},
		{"resolved watched identity", jobstore.WatchSendKey{ResolvedWatchedIdentity: "job_legacy"}, true},
		{"resolved receiver", jobstore.WatchSendKey{ResolvedSendTo: "job_legacy"}, true},
		{"stable frame", jobstore.WatchSendKey{WatchTarget: "job_shell", ResolvedWatchedIdentity: "job_shell", ResolvedSendTo: "session_receiver"}, false},
	} {
		if got := AddressedThroughRetiredDelegate(tc.key, retired); got != tc.want {
			t.Errorf("AddressedThroughRetiredDelegate(%s) = %t, want %t", tc.name, got, tc.want)
		}
	}
}
