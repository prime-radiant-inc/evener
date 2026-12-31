package daemonprocess

import (
	"strings"
	"testing"
)

func TestTranscriptCensusVisibility(t *testing.T) {
	const proc = "20 1 0:3 / /proc rw,nosuid - proc proc rw"
	for _, mounts := range []string{"", proc + ",hidepid=2", proc + ",hidepid=ptraceable", proc + "\n21 20 0:4 / /proc/123 ro - tmpfs tmpfs ro"} {
		if transcriptProcVisible(strings.NewReader(mounts)) {
			t.Fatal("trusted incomplete process view")
		}
	}
	if !transcriptProcVisible(strings.NewReader(proc + "\n22 20 0:4 / /proc/sys ro - proc proc ro\n")) {
		t.Fatal("rejected visible process table")
	}
	for _, tc := range []struct {
		status       string
		local, valid bool
	}{
		{"Name:\tother\nUid:\t10\t10\t10\t10\n", true, true},
		{"Uid:\t11\t11\t11\t11\n", false, true},
		{"Uid:\t10\t11\t11\t11\n", false, false},
		{"Uid:\t10\t10\n", false, false},
		{"", false, false},
	} {
		local, err := transcriptLinuxUser(strings.NewReader(tc.status), 10)
		if local != tc.local || (err == nil) != tc.valid {
			t.Fatalf("local=%v, err=%v", local, err)
		}
	}
}
