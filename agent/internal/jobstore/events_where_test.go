package jobstore

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// The filtered readers return the matching events of a full read, and still
// refuse a journal with a damaged line the filter would have dropped.
func TestFilteredReadsReturnTheMatchingEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for i := range 24 {
		if err := s.Append(incrementalTestEvent(i)); err != nil {
			t.Fatal(err)
		}
	}
	keep := func(event *Event) bool { return event.WatchSend != nil }
	all, err := ReadEvents(path)
	if err != nil {
		t.Fatal(err)
	}
	var want []Event
	for i := range all {
		if keep(&all[i]) {
			want = append(want, all[i])
		}
	}

	fromStore, err := s.LoadEventsWhere(keep)
	if err != nil {
		t.Fatal(err)
	}
	fromPath, _, err := ReadEventsWhere(path, keep)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) == 0 || !reflect.DeepEqual(fromStore, want) || !reflect.DeepEqual(fromPath, want) {
		t.Fatalf("filtered reads returned %d and %d events, want the %d a full read matches", len(fromStore), len(fromPath), len(want))
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"kind\":17}\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadEventsWhere(keep); err == nil {
		t.Error("the store's filtered read accepted a damaged journal")
	}
	if _, _, err := ReadEventsWhere(path, keep); err == nil {
		t.Error("the path's filtered read accepted a damaged journal")
	}
}
