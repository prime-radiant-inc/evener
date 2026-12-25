//go:build evenerfuzz

package gate

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

// FuzzReadIndex reads files that are cut short, or that another version of the
// gate wrote. One that is accepted means the same when it is written and read
// again, and holds only runs that have ended, each with jobs of its own or the
// reason it has none.
func FuzzReadIndex(f *testing.F) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	for _, seed := range []struct {
		conclusion string
		steps      []apiStep
	}{{"success", nil}, {"failure", nil}, {"cancelled", nil}, {"cancelled", []apiStep{{Conclusion: "failure"}}}, {"cancelled", []apiStep{}}} {
		data, err := json.Marshal(index{Format: indexFormat, To: now, Runs: []observed{{
			Run: apiRun{ID: 1, RunAttempt: 1, Status: "completed", Conclusion: seed.conclusion, Path: workflowFile, Event: "push", HeadBranch: "main"},
			Jobs: []apiJob{{
				ID: 2, RunID: 1, RunAttempt: 1, Name: "native", Status: "completed", Conclusion: seed.conclusion, StartedAt: now, CompletedAt: now, Steps: seed.steps,
			}},
			Commit: "0123456789abcdef0123456789abcdef01234567",
		}}})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
		f.Add(data[:len(data)/2])
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		x, err := readIndex(data)
		if err != nil {
			return
		}
		written, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		again, err := readIndex(written)
		if err != nil || !reflect.DeepEqual(again, x) {
			t.Fatalf("read %+v, wrote it, and read %+v, %v", x, again, err)
		}
		for _, o := range x.Runs {
			if o.Run.Status != "completed" || len(o.Jobs) == 0 && o.Unread == "" {
				t.Fatalf("%+v", o)
			}
		}
	})
}
