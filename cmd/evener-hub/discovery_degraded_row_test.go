package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

// degradedDiscoveryFixture saves a healthy root session beside a delegate whose
// parent session has been deleted, with a live Manager roster beside them. The
// delegate's ancestry therefore cannot be resolved, which used to fail the
// whole discovery page.
func degradedDiscoveryFixture(t *testing.T) (owner *sessionOperations, caller appwire.ManagerView, healthyID, delegateID string) {
	t.Helper()
	const (
		parentID        = "02wMz5Txv1C3Hut0M8GCeB"
		delegateSession = "02wMz5Txv1C3Hut0M8GCeC"
		healthySession  = "02wMz5Txv1C3Hut0M8GCeD"
	)
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-degraded-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	seedPastJournal(t, stateDir, parentID, "", schema.SessionMeta{
		CreatedAt: base,
		UpdatedAt: base,
	})
	seedPastJournal(t, stateDir, delegateSession, "", schema.SessionMeta{
		IsSubagent:           true,
		ParentSessionID:      parentID,
		JobTreeRootSessionID: parentID,
		CreatedAt:            base.Add(time.Minute),
		UpdatedAt:            base.Add(time.Minute),
	})
	seedPastJournal(t, stateDir, healthySession, "", schema.SessionMeta{
		CreatedAt: base.Add(2 * time.Minute),
		UpdatedAt: base.Add(2 * time.Minute),
	})
	// Delete only the parent: the delegate row and its descriptor survive.
	if err := os.Remove(filepath.Join(stateDir, "sessions", parentID+schema.SessionMetaSuffix)); err != nil {
		t.Fatalf("delete parent metadata: %v", err)
	}
	cfg := testWebConfig(t, hubcore.WebConfig{
		Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")),
		// A live session keeps the roster from reporting absence, which is the
		// state the ancestry walk treats as verification impossible.
		Roster: hubcore.NewRosterWithEntries(
			liveActivityEntry(4242, "02wMz5Txv1C3Hut0M8GCeE", appwire.ThreadStatusActive, silentFor(time.Minute)),
		),
	})
	server := appserver.NewServer(appserver.ServerConfig{})
	sources := appsource.NewRegistry()
	owner = &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	return owner, appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, healthySession, delegateSession
}

// A saved list row whose delegate ancestry no longer resolves reads as a
// read-only row instead of failing the page: a live Manager daemon and a
// deleted parent used to lose every row, cursor included.
func TestManagerDiscoveryDegradesARowWithUnresolvedAncestry(t *testing.T) {
	t.Parallel()
	owner, caller, healthyID, delegateID := degradedDiscoveryFixture(t)
	first := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{
		Discover: &appwire.ThreadListParams{Limit: 1},
	})
	if got, want := len(first.Discover.Threads.Data), 1; got != want {
		t.Fatalf("first discovery page rows = %d, want %d", got, want)
	}
	if got := first.Discover.Threads.Data[0].ID; got != healthyID {
		t.Fatalf("first discovery page row = %q, want the healthy newer row %q", got, healthyID)
	}
	cursor := first.Discover.Threads.NextCursor
	if cursor == "" {
		t.Fatal("discovery returned a page with no continuation cursor")
	}

	second := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{
		Discover: &appwire.ThreadListParams{Limit: 1, Cursor: cursor},
	})
	if got, want := len(second.Discover.Threads.Data), 1; got != want {
		t.Fatalf("degraded discovery page rows = %d, want %d", got, want)
	}
	row := second.Discover.Threads.Data[0]
	if row.ID != delegateID {
		t.Fatalf("degraded discovery page row = %q, want %q", row.ID, delegateID)
	}
	if !reflect.DeepEqual(row.Evener.Capabilities, readablePastCapabilities()) {
		t.Fatalf("degraded row capabilities = %+v, want the read-only set %+v", row.Evener.Capabilities, readablePastCapabilities())
	}
}

// A canceled discovery read reports the cancellation rather than projecting a
// page of degraded rows.
func TestManagerDiscoveryReportsCancellationOverDegradedRows(t *testing.T) {
	t.Parallel()
	owner, _, _, _ := degradedDiscoveryFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := owner.discover(ctx, appwire.ManagerView{Manager: true}, appwire.ThreadListParams{Limit: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled discovery error = %v, want context.Canceled", err)
	}
}

// The single-thread read keeps the strict ownership answer: only the list
// projection degrades a row whose ancestry cannot be resolved.
func TestSingleThreadReadKeepsStrictOwnershipForUnresolvedAncestry(t *testing.T) {
	t.Parallel()
	owner, _, _, delegateID := degradedDiscoveryFixture(t)
	if _, found, err := pastThreadForRead(context.Background(), owner.cfg, appwire.ThreadReadParams{Ref: "local:" + delegateID}); err == nil {
		t.Fatalf("single-thread read of a delegate with a deleted parent = (found %v, err nil), want the ownership error", found)
	}
}
