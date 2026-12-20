//go:build unix

package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpprofile"
)

func TestHarnessProbePeer(t *testing.T) {
	if os.Args[len(os.Args)-1] != "harness-probe-peer" {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		os.Exit(2)
	}
	trace, err := os.Create(os.Getenv("PROBE_TRACE"))
	if err != nil {
		os.Exit(2)
	}
	fmt.Fprintln(trace, os.Getpid(), cwd)
	if os.Getenv("EVENER_PROBE_SECRET") != "" {
		os.Exit(3)
	}
	for scanner := bufio.NewScanner(os.Stdin); scanner.Scan(); {
		var r struct {
			ID     int
			Method string
			Params struct {
				Cwd        string
				McpServers []json.RawMessage
			}
		}
		if json.Unmarshal(scanner.Bytes(), &r) != nil {
			os.Exit(3)
		}
		fmt.Fprintln(trace, r.Method)
		var result string
		switch r.Method {
		case "initialize":
			result = `"result":{"protocolVersion":1,"agentCapabilities":{}}`
		case "session/new":
			if r.Params.Cwd != cwd || len(r.Params.McpServers) != 0 {
				os.Exit(4)
			}
			mode := os.Getenv("PROBE_MODE")
			if mode == "" {
				// A managed connector's environment is filtered, so a test steers
				// the peer through a file beside its trace.
				if steered, err := os.ReadFile(filepath.Join(filepath.Dir(os.Getenv("PROBE_TRACE")), "probe-mode")); err == nil {
					mode = string(steered)
				}
			}
			switch mode {
			case "login":
				result = `"error":{"code":-32000,"message":"private vendor data"}`
			case "noisylogin":
				// An unreadable line after session/new leaves doubt that a session
				// exists, yet the harness still asked for sign-in.
				fmt.Println("not a json-rpc frame")
				result = `"error":{"code":-32000,"message":"private vendor data"}`
			case "broken":
				result = `"error":{"code":-32603,"message":"private vendor data"}`
			case "hang":
				time.Sleep(time.Minute)
				os.Exit(6)
			default:
				if os.Getenv("PROBE_ADVERTISE") == "1" {
					result = `"result":{"sessionId":"fixture","configOptions":[{"type":"select","id":"model","name":"Model","category":"model","currentValue":"default","options":[{"value":"default","name":"Default"},{"value":"opus","name":"Opus"}]}]}`
				} else {
					result = `"result":{"sessionId":"fixture"}`
				}
			}
		default:
			os.Exit(5)
		}
		fmt.Printf(`{"jsonrpc":"2.0","id":%d,%s}`+"\n", r.ID, result)
	}
	os.Exit(0)
}

func TestHarnessProbe(t *testing.T) {
	for _, tc := range []struct {
		mode, want string
		// probeMode is the peer script's mode; launchSandbox, when set, is
		// written to launch.toml verbatim.
		probeMode     string
		launchSandbox string
	}{
		{"opened", "opened", "opened", ""},
		{"login", "loginRequired", "login", ""},
		{"noisylogin", "loginRequired", "noisylogin", ""},
		{"broken", "failed", "broken", ""},
		{"hang", "failed", "hang", ""},
		{"restricted", "failed", "restricted", "restricted"},
		// The launch-config parser accepts case- and whitespace-variant Off
		// the way evener's --sandbox does; admission must not read that as
		// a confinement requirement.
		{"offcase", "opened", "opened", "Off"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := acpTestHost(t)
			if tc.probeMode == "opened" {
				alias := filepath.Join(dir, "temp")
				if err := os.Symlink(t.TempDir(), alias); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMPDIR", alias)
			}
			root, err := userdirs.DefaultStateRoot()
			if err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			config := fmt.Sprintf("[[harness]]\nid='probe'\ncommand=%q\nargs=['-test.run=^TestHarnessProbePeer$','--','harness-probe-peer']\nenv=['PROBE_TRACE','PROBE_MODE']\n", exe)
			if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			trace := filepath.Join(dir, "trace")
			t.Setenv("PROBE_TRACE", trace)
			t.Setenv("PROBE_MODE", tc.probeMode)
			t.Setenv("EVENER_PROBE_SECRET", "local")
			cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir()}
			profile, err := lookupACPProfile("probe")
			if err != nil {
				t.Fatal(err)
			}
			observation := profile.TurnObservation(root)
			observation.RecordLoginRequired(true)
			if tc.launchSandbox != "" {
				if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "launch.toml"), []byte(fmt.Sprintf("sandbox='%s'\n", tc.launchSandbox)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			if tc.mode == "hang" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
			}
			start := time.Now()
			if got, _, _ := probeResolvedHarness(ctx, cfg, profile); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
			if !observation.LoginRequired() {
				t.Fatal("probe cleared ordinary-turn refusal")
			}
			if tc.mode == "hang" && time.Since(start) > 8*time.Second {
				t.Fatal("child outlived deadline and teardown allowance")
			}
			b, err := os.ReadFile(trace)
			if tc.mode == "restricted" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refused process trace: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			fields := strings.Fields(string(b))
			if len(fields) != 4 || !slices.Equal(fields[2:], []string{"initialize", "session/new"}) {
				t.Fatal(fields)
			}
			pid, err := strconv.Atoi(fields[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("probe process still present: %v", err)
			}
			if _, err := os.Stat(fields[1]); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("probe directory remains: %v", err)
			}
		})
	}
}

// A successful connection check also refreshes the config options the
// installation advertises, so New Session selectors appear without first
// launching a session.
func TestHarnessProbeRefreshesAdvertisedOptions(t *testing.T) {
	dir := acpTestHost(t)
	alias := filepath.Join(dir, "temp")
	if err := os.Symlink(t.TempDir(), alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", alias)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("[[harness]]\nid='probe'\ncommand=%q\nargs=['-test.run=^TestHarnessProbePeer$','--','harness-probe-peer']\nenv=['PROBE_TRACE','PROBE_MODE','PROBE_ADVERTISE']\n", exe)
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROBE_TRACE", filepath.Join(dir, "trace"))
	t.Setenv("PROBE_MODE", "opened")
	t.Setenv("PROBE_ADVERTISE", "1")
	cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir()}
	profile, err := lookupACPProfile("probe")
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := probeResolvedHarness(t.Context(), cfg, profile); got != "opened" {
		t.Fatal(got)
	}
	cached := acpprofile.AdvertisedOptionsFor(root, "probe", profile.Fingerprint())
	if len(cached) != 1 || cached[0].ID != "model" || cached[0].Category != "model" ||
		len(cached[0].Values) != 2 || cached[0].Values[1].Value != "opus" {
		t.Fatalf("refreshed options: %+v", cached)
	}
}
