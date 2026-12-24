//go:build evenerfuzz

package jobstore

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/fuzz/aliascheck"
)

// FuzzStoreClonesShareNoMutableState drives the store's hand-written deep copies
// against the bug such a copy actually has: a forgotten field.
//
// JobRecord.Clone and cloneWatchSend name their reference fields and copy the rest
// by assignment. Add a pointer or slice field, forget the corresponding line, and
// everything still compiles and still passes an equality test, while the clone
// shares the store's memory. Callers write into what a load returned, so the
// symptom is one reader's edit appearing in another's record.
//
// See fuzz/aliascheck for why the oracle is structural and the values are
// reflected rather than hand-built.
func FuzzStoreClonesShareNoMutableState(f *testing.F) {
	f.Add(uint8(0))
	f.Add(uint8(1))
	f.Add(uint8(7))

	f.Fuzz(func(t *testing.T, variant uint8) {
		size := int(variant%4) + 2
		var record JobRecord
		aliascheck.Populate(reflect.ValueOf(&record).Elem(), size)
		requireIndependentClone(t, &record, record.Clone(), "JobRecord")

		var send WatchSendState
		aliascheck.Populate(reflect.ValueOf(&send).Elem(), size)
		requireIndependentClone(t, &send, cloneWatchSend(&send), "WatchSendState")
	})
}

func requireIndependentClone[T any](t *testing.T, original, clone *T, name string) {
	t.Helper()
	if !reflect.DeepEqual(original, clone) {
		t.Fatalf("%s clone is not equal to its input", name)
	}
	if shared := aliascheck.FindSharedStorage(reflect.ValueOf(*original), reflect.ValueOf(*clone), name); shared != "" {
		t.Fatal(shared)
	}
}
