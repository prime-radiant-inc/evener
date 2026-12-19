//go:build linux

package main

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// openMCPTestPTY opens a real pseudo-terminal pair so the secret prompt test can
// exercise golang.org/x/term.ReadPassword's no-echo behavior against a terminal
// descriptor.
func openMCPTestPTY(t *testing.T) (master, slave *os.File, ok bool) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, false
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		_ = master.Close()
		return nil, nil, false
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = master.Close()
		return nil, nil, false
	}
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, false
	}
	return master, slave, true
}

// mcpPTYEchoEnabled reports whether the terminal has echo enabled.
func mcpPTYEchoEnabled(terminal *os.File) (bool, error) {
	termios, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
	if err != nil {
		return false, err
	}
	return termios.Lflag&unix.ECHO != 0, nil
}
