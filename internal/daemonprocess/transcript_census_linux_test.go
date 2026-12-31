package daemonprocess

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTranscriptCensusMissingExecutable(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		flags string
		want  error
	}{
		{"2129984", errProtectedProcess}, // kthreadd: PF_KTHREAD plus other flags
		{"4194560", unix.ENOENT},         // userspace
		{"4194564", unix.ENOENT},         // PF_EXITING alone is insufficient
		{"?", unix.ENOENT},
	} {
		stat := "2 (kthreadd) S 0 0 0 0 -1 " + tc.flags + " 0 0 0 0 0 969 0 0 20 0 1 0 14\n"
		if err := os.WriteFile(root+"/stat", []byte(stat), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := transcriptLinuxImageID(root); !errors.Is(err, tc.want) {
			t.Errorf("flags=%s: got %v, want %v", tc.flags, err, tc.want)
		}
	}
}

func TestTranscriptCensusDeniedExecutable(t *testing.T) {
	uid := os.Geteuid()
	if uid == 0 {
		t.Skip("requires a non-root procfs observer")
	}
	root := t.TempDir()
	if err := os.Mkdir(root+"/private", 0000); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root+"/private/image", root+"/exe"); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(root+"/"+name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const host = "         0          0 4294967295\n"
	const privileged = "0000000800000000"
	for _, tc := range []struct {
		permitted, mapping, pages string
		want                      error
	}{
		{privileged, host, "5729", errProtectedProcess},
		{"0000000000000000", host, "5729", unix.EACCES},
		{"bad", host, "5729", unix.EACCES},
		{privileged, "0 1000 1\n", "5729", unix.EACCES},
		{privileged, host, "0", unix.EACCES},
	} {
		write("status", fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d\nCapPrm:\t%s\nCapBnd:\t000001ffffffffff\n", uid, uid, uid, uid, tc.permitted))
		write("uid_map", tc.mapping)
		write("statm", tc.pages+" 0 0 0 0 0 0\n")
		if _, err := transcriptLinuxImageID(root); !errors.Is(err, tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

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
	if _, err := transcriptRunningID(os.Getpid()); err != nil {
		t.Fatalf("observer executable: %v", err)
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
