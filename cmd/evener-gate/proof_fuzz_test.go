//go:build evenerfuzz

package gate

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

// FuzzReadProofDocument reads artifacts another run could have uploaded. One
// that is accepted means the same when it is written and read again, and none
// can have a check reused or waited for on its own word: GitHub's record of
// the run it names must say so too.
func FuzzReadProofDocument(f *testing.F) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	for _, outcome := range []outcome{passed, failed, running} {
		p := proof{Check: catalog[0].id(), Key: digest([]byte("key")), Outcome: outcome, Attempt: 1, Job: 7, StartedAt: now.Add(-time.Hour)}
		if outcome != running {
			p.CompletedAt = now.Add(-time.Minute)
		}
		data, err := json.Marshal(proofDocument{
			Format: proofFormat, Engine: engineVersion(), Tree: "0123456789abcdef0123456789abcdef01234567", Proofs: []proof{p},
			Run: proofRun{ID: 1, Attempt: 1, Workflow: workflowFile, Event: "push", Repository: "owner/repo", HeadRepository: "owner/repo"},
		})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
		f.Add(data[:len(data)/2])
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		document, err := readProofDocument(data)
		if err != nil {
			return
		}
		written, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		again, err := readProofDocument(written)
		if err != nil || !reflect.DeepEqual(again, document) {
			t.Fatalf("read %+v, wrote it, and read %+v, %v", document, again, err)
		}
		keys := map[string]string{}
		for _, p := range document.Proofs {
			keys[p.Check] = p.Key
		}
		v, err := judge(document.Tree, keys, evidence{repository: document.Run.Repository, now: now, documents: []proofDocument{document}})
		if err != nil {
			return
		}
		for _, check := range v.Checks {
			if check.Decision == reused || check.Decision == waiting {
				t.Fatalf("%+v with no record of run %d", check, document.Run.ID)
			}
		}
	})
}
