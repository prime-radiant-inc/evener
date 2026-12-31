package daemonprocess

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTranscriptCensusProtectedProcess(t *testing.T) {
	if os.Getenv("EVENER_TEST_PROTECTED_PROCESS") == "1" {
		if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		_, _ = os.Stdout.Write([]byte{1})
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	if os.Geteuid() == 0 {
		t.Skip("requires a non-root procfs observer")
	}
	if transcriptProtectedProcess(os.Getpid()) {
		t.Fatal("ordinary observer classified as protected")
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTranscriptCensusProtectedProcess$")
	cmd.Env = append(os.Environ(), "EVENER_TEST_PROTECTED_PROCESS=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	var ready [1]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || ready[0] != 1 {
		t.Fatalf("protected child readiness: %v, %v", ready, err)
	}
	pid := cmd.Process.Pid
	if _, err := os.Stat(transcriptProc(pid) + "/exe"); err == nil {
		t.Skip("observer can inspect a protected child")
	} else if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
		t.Fatalf("expected procfs denial, got %v", err)
	}
	got, err := transcriptCensus(t.Context(), []int{os.Getpid(), pid}, os.Getpid())
	for _, p := range got {
		_ = p.Close()
	}
	if err != nil || len(got) != 0 {
		t.Fatalf("protected non-writer: %d candidates, %v", len(got), err)
	}
}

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
		{"Uid:\t10\t0\t0\t0\n", false, true},
		{"Uid:\t10\t10\t0\t0\n", false, false},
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
