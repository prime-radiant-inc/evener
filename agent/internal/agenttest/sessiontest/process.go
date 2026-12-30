// Package sessiontest isolates test binaries that run live local sessions.
package sessiontest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/loopbackguard"
)

// Main runs a session test binary without the agent package's shard or fixture setup.
func Main(m *testing.M) {
	PinGoPaths()
	p := IsolateHome()
	p.IsolateTools()
	p.IsolateCredentials()
	code := Run(m)
	p.RemoveHomeAndGitConfig()
	p.Exit(code)
}

// PinGoPaths keeps the caller's Go caches available after HOME moves.
func PinGoPaths() {
	for _, key := range []string{"GOCACHE", "GOPATH", "GOMODCACHE"} {
		// A child inherits the pinned paths. Probing again can start Go
		// telemetry in the caller's config directory before isolation.
		if os.Getenv(key) != "" {
			continue
		}
		if out, err := exec.CommandContext(context.Background(), "go", "env", key).Output(); err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				_ = os.Setenv(key, v)
			}
		}
	}
}

// Process owns the directories that must outlive all sessions in the binary.
type Process struct {
	hostTemp        *sandboxtest.HostTemp
	home            string
	removeGitConfig func()
}

// IsolateHome creates the test home under the redirected host temp root, which
// also collects scratch and temp directories the sessions retain at close.
func IsolateHome() *Process {
	hostTemp, err := sandboxtest.RedirectHostTemp("evener-agent-test-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "agent TestMain: %v\n", err)
		os.Exit(2)
	}
	home, err := os.MkdirTemp("", "evener-agent-home-*")
	p := &Process{hostTemp: hostTemp, home: home}
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "agent TestMain: %v\n", err)
		p.Exit(2)
	}
	_ = os.Setenv("HOME", home)
	_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	// XDG_CACHE_HOME outranks HOME for the tool artifact store.
	_ = os.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	return p
}

// IsolateTools keeps subprocesses and discovery off the developer's settings.
func (p *Process) IsolateTools() {
	// A launch snapshot forks `go env`. Keep background telemetry sidecars
	// from writing into the test home during teardown.
	if dir, err := os.UserConfigDir(); err == nil {
		telDir := filepath.Join(dir, "go", "telemetry")
		if os.MkdirAll(telDir, 0o700) == nil {
			_ = os.WriteFile(filepath.Join(telDir, "mode"), []byte("off\n"), 0o600)
		}
	}
	// Production code spawns git with the process environment, so fixture-only
	// settings would still allow host config and detached maintenance.
	removeGitConfig, err := gittest.IsolateProcess()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "agent TestMain: %v\n", err)
		os.Exit(2)
	}
	p.removeGitConfig = removeGitConfig
	// Tests that hide user-global commands, skills or MCP set this themselves.
	_ = os.Unsetenv(envvars.EVENERNoUserSkills.Name)
}

// IsolateCredentials prevents application-default credential discovery from
// consulting either the developer's files or the cloud host's metadata server.
func (p *Process) IsolateCredentials() {
	if p.home != "" && !loopbackguard.OptedIn(os.Environ()) {
		_ = os.Setenv(envvars.GoogleApplicationCredentials.Name, filepath.Join(p.home, "no-google-credentials.json"))
	}
}

// Run includes any loopback guard violation in the test exit status.
func Run(m *testing.M) int {
	report := loopbackguard.ForTests()
	return report(m.Run())
}

// RemoveHomeAndGitConfig releases process settings before package fixture cleanup.
func (p *Process) RemoveHomeAndGitConfig() {
	if p.home != "" {
		_ = os.RemoveAll(p.home)
	}
	p.removeGitConfig()
}

// Exit discards the outer temp root after all nested cleanup has finished.
func (p *Process) Exit(code int) {
	if err := p.hostTemp.Discard(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "agent TestMain: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
