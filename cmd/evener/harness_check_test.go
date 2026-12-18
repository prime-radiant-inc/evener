package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
)

const harnessCheckStderrMarker = "harness-check-stderr-marker-7f3a"

// TestHarnessCheckPeer is the scripted harness the checks launch: it answers
// initialize and session/new, or exits with a marker on stderr when
// HARNESS_CHECK_MODE is "fail".
func TestHarnessCheckPeer(t *testing.T) {
	if os.Args[len(os.Args)-1] != "harness-check-peer" {
		return
	}
	switch os.Getenv("HARNESS_CHECK_MODE") {
	case "fail":
		fmt.Fprintln(os.Stderr, harnessCheckStderrMarker)
		os.Exit(1)
	case "hang":
		time.Sleep(time.Minute)
		os.Exit(1)
	}
	for scanner := bufio.NewScanner(os.Stdin); scanner.Scan(); {
		var r struct {
			ID     int
			Method string
		}
		if json.Unmarshal(scanner.Bytes(), &r) != nil {
			os.Exit(3)
		}
		var result string
		switch r.Method {
		case "initialize":
			result = `{"protocolVersion":1,"agentCapabilities":{}}`
		case "session/new":
			result = `{"sessionId":"fixture"}`
		default:
			os.Exit(5)
		}
		fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":%s}`+"\n", r.ID, result)
	}
	os.Exit(0)
}

// harnessCheckHost points the state root at a temp directory holding a manual
// registry whose "probe" harness runs the scripted peer in the given mode.
func harnessCheckHost(t *testing.T, mode string) (root string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("[[harness]]\nid='probe'\ncommand=%q\nargs=['-test.run=^TestHarnessCheckPeer$','--','harness-check-peer']\nenv=['HARNESS_CHECK_MODE']\n", exe)
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_CHECK_MODE", mode)
	return root
}

func TestHarnessCheckOpens(t *testing.T) {
	harnessCheckHost(t, "ok")
	var stdout, stderr bytes.Buffer
	if code := runHarnessCheck([]string{"probe", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	var got struct{ Opened bool }
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || !got.Opened {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
}

func TestHarnessCheckReportsFailure(t *testing.T) {
	harnessCheckHost(t, "fail")
	var stdout, stderr bytes.Buffer
	if code := runHarnessCheck([]string{"probe", "--json"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	var d acpdiag.Diagnostic
	if err := json.Unmarshal(stdout.Bytes(), &d); err != nil {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
	if d.ID != "probe" || !bytes.Contains([]byte(d.Stderr), []byte(harnessCheckStderrMarker)) {
		t.Fatalf("diagnostic %+v lacks the harness stderr", d)
	}
}

func TestHarnessCheckTextReportsFailure(t *testing.T) {
	harnessCheckHost(t, "fail")
	var stdout, stderr bytes.Buffer
	if code := runHarnessCheck([]string{"probe"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if !bytes.Contains(stdout.Bytes(), []byte(harnessCheckStderrMarker)) {
		t.Fatalf("detail output lacks the harness stderr: %q", stdout.String())
	}
}

func TestHarnessCheckWritesNothing(t *testing.T) {
	root := harnessCheckHost(t, "fail")
	var stdout, stderr bytes.Buffer
	if code := runHarnessCheck([]string{"probe", "--json"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if _, found, err := acpdiag.Load(root, "probe"); err != nil || found {
		t.Fatalf("Load found=%v err=%v", found, err)
	}
	if _, err := os.Stat(filepath.Join(root, "harness-diagnostics")); !os.IsNotExist(err) {
		t.Fatalf("harness-diagnostics directory exists: %v", err)
	}
}

func TestHarnessCheckRemovesTempDir(t *testing.T) {
	for _, mode := range []string{"ok", "fail"} {
		t.Run(mode, func(t *testing.T) {
			harnessCheckHost(t, mode)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			var stdout, stderr bytes.Buffer
			runHarnessCheck([]string{"probe", "--json"}, &stdout, &stderr)
			left, err := filepath.Glob(filepath.Join(tmp, "evener-acp-probe-*"))
			if err != nil || len(left) != 0 {
				t.Fatalf("temp dirs remain: %v %v", left, err)
			}
		})
	}
}

func TestHarnessCheckManualCommandThatDoesNotResolve(t *testing.T) {
	root := harnessCheckHost(t, "ok")
	const missing = "/absent/harness-command"
	config := fmt.Sprintf("[[harness]]\nid='gone'\ncommand=%q\n", missing)
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runHarnessCheck([]string{"gone", "--json"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	var d acpdiag.Diagnostic
	if err := json.Unmarshal(stdout.Bytes(), &d); err != nil {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
	if d.Class != acpdiag.ClassSpawnFailed || d.Resolution.Command != missing || d.NextStep == "" {
		t.Fatalf("diagnostic %+v does not name the missing command", d)
	}
}

// Ctrl-C ends the check through its normal teardown, so the disposable
// directory is removed and the harness does not keep the terminal waiting.
func TestHarnessCheckStopsOnInterrupt(t *testing.T) {
	harnessCheckHost(t, "hang")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	// Hold SIGINT here so the test process survives a signal that lands before
	// the check installs its own handler.
	held := make(chan os.Signal, 16)
	signal.Notify(held, os.Interrupt)
	defer signal.Stop(held)

	done := make(chan int, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		done <- runHarnessCheck([]string{"probe", "--json"}, &stdout, &stderr)
	}()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case code := <-done:
			if code == 0 {
				t.Fatal("an interrupted check reported success")
			}
			left, err := filepath.Glob(filepath.Join(tmp, "evener-acp-probe-*"))
			if err != nil || len(left) != 0 {
				t.Fatalf("temp dirs remain: %v %v", left, err)
			}
			return
		case <-ticker.C:
			if self, err := os.FindProcess(os.Getpid()); err == nil {
				_ = self.Signal(os.Interrupt)
			}
		case <-timeout:
			t.Fatal("the check kept running after interrupts")
		}
	}
}

func TestHarnessCheckUnknownProfile(t *testing.T) {
	harnessCheckHost(t, "ok")
	var stdout, stderr bytes.Buffer
	if code := runHarnessCheck([]string{"missing", "--json"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	var d acpdiag.Diagnostic
	if err := json.Unmarshal(stdout.Bytes(), &d); err != nil {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
	if d.Class != acpdiag.ClassNotEnabled {
		t.Fatalf("class %q", d.Class)
	}
}

func TestHarnessCheckUsageErrors(t *testing.T) {
	for _, args := range [][]string{{}, {"--json"}, {"a", "b"}, {"probe", "--bogus"}} {
		var stdout, stderr bytes.Buffer
		if code := runHarnessCheck(args, &stdout, &stderr); code != 2 {
			t.Fatalf("args %q: exit %d", args, code)
		}
	}
}
