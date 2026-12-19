//go:build linux

package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

const mcpSecretInterruptHelperEnv = "EVENER_TEST_MCP_SECRET_INTERRUPT_HELPER"

func TestMCPSecretInterruptHelperProcess(t *testing.T) {
	if os.Getenv(mcpSecretInterruptHelperEnv) != "1" {
		t.Skip("helper process; driven by TestMCPSecretInterruptRestoresTerminalEcho")
	}
	if _, err := newMCPStdin(os.Stdin).readSecret("", io.Discard); err != nil {
		t.Fatalf("readSecret returned before interrupt: %v", err)
	}
	t.Fatal("readSecret returned before interrupt")
}

func TestMCPSecretInterruptRestoresTerminalEcho(t *testing.T) {
	master, slave, ok := openMCPTestPTY(t)
	if !ok {
		t.Skip("pseudo terminal unavailable")
	}
	defer master.Close()
	defer slave.Close()

	enabled, err := mcpPTYEchoEnabled(slave)
	if err != nil {
		t.Fatalf("reading initial echo state: %v", err)
	}
	if !enabled {
		t.Fatal("test terminal started with echo disabled")
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestMCPSecretInterruptHelperProcess$")
	cmd.Env = append(os.Environ(), mcpSecretInterruptHelperEnv+"=1")
	cmd.Stdin = slave
	var childOutput bytes.Buffer
	cmd.Stdout = &childOutput
	cmd.Stderr = &childOutput
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting helper: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	waitForMCPEcho(t, slave, false)
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("sending SIGINT: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("helper did not exit after SIGINT output=%s", childOutput.String())
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != exitCodeForSignal(syscall.SIGINT) {
		t.Fatalf("helper exit = %v, want exit code %d output=%s", waitErr, exitCodeForSignal(syscall.SIGINT), childOutput.String())
	}

	waitForMCPEcho(t, slave, true)
}
