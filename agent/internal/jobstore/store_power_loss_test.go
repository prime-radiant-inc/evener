package jobstore

import (
	"testing"

	"primeradiant.com/evener/fuzz/fault"
)

func TestFirstJobRecordOutlivesAPowerCut(t *testing.T) {
	const dir = "/state/sessions/one"
	fs, err := fault.NewPowerLossFs(dir)
	if err != nil {
		t.Fatal(err)
	}
	const path = dir + "/jobs.jsonl"
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"}); err != nil {
		t.Fatal(err)
	}
	restored, err := openFs(fs.AfterPowerLoss()["names lost"], path)
	if err != nil {
		t.Fatal(err)
	}
	if restored.seq != s.seq {
		t.Fatalf("records after the cut = %d, want %d", restored.seq, s.seq)
	}
}
