package hubcore

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// structElem returns the struct type a field's value is made of, looking
// through pointers, slices and map values.
func structElem(t reflect.Type) (reflect.Type, bool) {
	for {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Map:
			t = t.Elem()
		case reflect.Struct:
			return t, true
		default:
			return nil, false
		}
	}
}

// Every field of LiveEntry, and of the structs under a field that is only
// partly shown, is classified as shown or not shown, so the next field added
// to LiveEntry or to an appwire type it carries cannot slip past the roster
// fingerprint unconsidered.
func TestRosterFingerprintCoversLiveEntry(t *testing.T) {
	listed := func(path string, paths []string) bool { return slices.Contains(paths, path) }
	hasListedBeneath := func(path string) bool {
		for _, p := range slices.Concat(rosterShownFields, rosterNotShownFields) {
			if strings.HasPrefix(p, path+".") {
				return true
			}
		}
		return false
	}
	var walk func(typ reflect.Type, prefix string)
	walk = func(typ reflect.Type, prefix string) {
		for field := range typ.Fields() {
			path := prefix + field.Name
			shown, notShown := listed(path, rosterShownFields), listed(path, rosterNotShownFields)
			switch {
			case shown && notShown:
				t.Errorf("%s is listed as both shown and not shown", path)
			case shown || notShown:
			case hasListedBeneath(path):
				elem, ok := structElem(field.Type)
				if !ok {
					t.Errorf("%s has listed fields beneath it but is not a struct", path)
					continue
				}
				walk(elem, path+".")
			default:
				t.Errorf("%s is in neither rosterShownFields nor rosterNotShownFields", path)
			}
		}
	}
	walk(reflect.TypeFor[LiveEntry](), "")
}

// A listed path that names no field is a leftover from a rename or removal.
func TestRosterFingerprintFieldListsNameRealFields(t *testing.T) {
	for _, path := range slices.Concat(rosterShownFields, rosterNotShownFields) {
		typ := reflect.TypeFor[LiveEntry]()
		for name := range strings.SplitSeq(path, ".") {
			elem, ok := structElem(typ)
			if !ok {
				elem = typ
			}
			field, found := elem.FieldByName(name)
			if !found {
				t.Fatalf("%s names no field", path)
			}
			typ = field.Type
		}
	}
}

func TestRosterRefreshPendingAskPairInvalidatesOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeRendezvous(t, dir, rendezvous.Entry{PID: 1001, Address: "127.0.0.1:50001"})
	prober := &runningSubagentProber{result: ProbeResult{SessionID: "session-token", Status: appwire.ThreadStatusAwaiting, PendingAsk: true, OK: true,
		PendingQuestion: &appwire.PendingQuestion{Question: "question-token", Count: 2},
		PendingAskState: &appwire.PendingAskState{Version: 1, BootGeneration: "boot-one", Revision: 2}}}
	roster := NewRoster(dir, prober)
	roster.Refresh()
	changes := 0
	roster.SetOnChange(func() { changes++ })
	for i, pair := range []struct {
		boot     string
		revision uint64
		changes  int
	}{{"boot-one", 2, 0}, {"boot-one", 3, 1}, {"boot-one", 3, 1}, {"boot-two", 3, 2}, {"boot-two", 3, 2}} {
		prober.result.PendingAskState.BootGeneration, prober.result.PendingAskState.Revision = pair.boot, pair.revision
		roster.Refresh()
		if changes != pair.changes {
			t.Fatalf("refresh %d pair=(%s,%d) invalidations=%d want=%d", i, pair.boot, pair.revision, changes, pair.changes)
		}
		live, ok := roster.Find("session-token")
		if !ok || live.PendingAskState == nil || live.PendingAskState.BootGeneration != pair.boot || live.PendingAskState.Revision != pair.revision {
			t.Fatalf("refresh %d lost the probe pair: %+v", i, live.PendingAskState)
		}
	}
}
