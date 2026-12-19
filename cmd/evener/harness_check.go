package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
)

// harnessCheckTimeout bounds one `evener harness check`, so a hung harness
// cannot hold the terminal.
const harnessCheckTimeout = 45 * time.Second

const harnessCheckUsage = "usage: evener harness check <id> [--json]"

// harnessCheckEnvironmentNote tells the reader what the check did not
// reproduce: the hub launches harnesses with its own environment and behind
// sandbox admission.
const harnessCheckEnvironmentNote = "ran with this shell's environment and without the hub's sandbox admission"

// runHarness dispatches `evener harness`.
func runHarness(args []string, _ io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "check" {
		_, _ = fmt.Fprintln(stderr, harnessCheckUsage)
		return subcommandExitError(2)
	}
	if code := runHarnessCheck(args[1:], stdout, stderr); code != 0 {
		return subcommandExitError(code)
	}
	return nil
}

// runHarnessCheck opens one ACP session with the named harness in a disposable
// directory and reports the diagnostic when it cannot. It returns the exit
// code: 0 when a session opened, 1 when it did not, 2 for a usage error. It
// writes nothing under the state root.
func runHarnessCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("harness check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the diagnostic as JSON")
	id, err := parseNamedCommand(fs, args, harnessCheckUsage)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(stderr, err)
		}
		return 2
	}

	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	tempDir, err := os.MkdirTemp("", "evener-acp-probe-")
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	dir, err := filepath.EvalSymlinks(tempDir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	// Ctrl-C cancels the check, so the harness is torn down and the deferred
	// removal of the disposable directory runs.
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(interrupted, harnessCheckTimeout)
	defer cancel()

	profile, err := acpprofile.Lookup(root, id)
	resolved := err == nil
	env := os.Environ()
	if resolved {
		cmd := profile.NewCommand(ctx, dir)
		env = cmd.Env
		var child *acpclient.Session
		child, err = acpclient.Open(ctx, cmd, dir, "", nil, nil, profile.Secrets(cmd))
		if err != nil && child != nil {
			// Open kept the handle because its close could not confirm exit.
			_ = child.Close()
		}
		if err == nil {
			err = child.Close()
		}
	}
	if err == nil {
		if *asJSON {
			_, _ = fmt.Fprintln(stdout, `{"opened": true}`)
			_, _ = fmt.Fprintln(stderr, harnessCheckEnvironmentNote)
		} else {
			_, _ = fmt.Fprintf(stdout, "%s opened a session; %s\n", id, harnessCheckEnvironmentNote)
		}
		return 0
	}

	// The check's deadline may be spent; the diagnostic's version probe has
	// its own bound.
	d, ok := acplaunch.Diagnose(context.WithoutCancel(ctx), acplaunch.Input{
		Root: root, ID: id, Profile: profile, Resolved: resolved,
		Env: env, Launcher: acpdiag.LauncherCheck, WorkingDir: dir, Err: err, Now: time.Now(),
	})
	if !ok {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if *asJSON {
		out, marshalErr := json.MarshalIndent(d, "", "  ")
		if marshalErr != nil {
			_, _ = fmt.Fprintln(stderr, marshalErr)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, string(out))
		_, _ = fmt.Fprintln(stderr, harnessCheckEnvironmentNote)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, acpdiag.Render(d))
	_, _ = fmt.Fprintln(stdout, harnessCheckEnvironmentNote)
	return 1
}
