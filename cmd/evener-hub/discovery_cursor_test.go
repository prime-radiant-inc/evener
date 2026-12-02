package hub

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/appwire"
)

// The discovery order is total: creation time descends, then the
// source-qualified ref ascends, so a tie on creation time never depends on the
// order a source happened to answer in.
func TestDiscoveryThreadOrderIsTotal(t *testing.T) {
	t.Parallel()
	rows := sortDiscoveryThreads([]appwire.Thread{
		discoveryRow("zulu", 2000, 1, nil),
		discoveryRow("alpha", 2000, 2, nil),
		discoveryRow("newest", 3000, 3, nil),
	})
	if got, want := discoveryRowRefs(rows), []string{"local:newest", "local:alpha", "local:zulu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("discovery order = %v, want %v", got, want)
	}
	cursor := encodeDiscoveryCursor(rows[0])
	rest := discoveryRowsAfter(rows, mustDecodeDiscoveryCursor(t, cursor))
	if got, want := discoveryRowRefs(rest), []string{"local:alpha", "local:zulu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rows after %s = %v, want %v", rows[0].Evener.Ref, got, want)
	}
}

// A cursor naming a row that has since left the roster resumes after that
// row's position instead of restarting at the top. The boundary row is absent
// from the rows the cursor is applied to, so an implementation that searched
// for it by exact match would skip or repeat rows.
func TestDiscoveryCursorSurvivesAStaleRow(t *testing.T) {
	t.Parallel()
	boundary := discoveryRow("gone", 2000, 2000, nil)
	cursor := encodeDiscoveryCursor(boundary)
	remaining := discoveryRowsAfter([]appwire.Thread{
		discoveryRow("newest", 3000, 3000, nil),
		discoveryRow("oldest", 1000, 1000, nil),
	}, mustDecodeDiscoveryCursor(t, cursor))
	if got, want := discoveryRowRefs(remaining), []string{"local:oldest"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rows after a stale cursor = %v, want %v", got, want)
	}
}

func mustDecodeDiscoveryCursor(t *testing.T, cursor string) discoveryCursor {
	t.Helper()
	key, err := decodeDiscoveryCursor(cursor)
	if err != nil {
		t.Fatalf("decode %q: %v", cursor, err)
	}
	return key
}
