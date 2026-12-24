package acpprofile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PiFullModeMinVersion is the minimum Pi CLI version that exposes
// pi.registerMcpServer and the builtin:mcp / --tools mcp__evener__* flags
// required for ACP mode="full".
const PiFullModeMinVersion = "1.10.0"

const (
	piFullModeMinMajor = 1
	piFullModeMinMinor = 10
)

var semverPattern = regexp.MustCompile(`(?:^|[^0-9.])v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:[^0-9.]|$)`)

// PiVersionUnsupportedError reports that the resolved pi binary is older than
// PiFullModeMinVersion and cannot run ACP mode="full".
type PiVersionUnsupportedError struct {
	Detected string
	Minimum  string
}

func (e *PiVersionUnsupportedError) Error() string {
	return fmt.Sprintf("pi full-tools mode requires pi >= %s (found %s); upgrade pi or switch [mcp.pi] mode to \"traditional\"", e.Minimum, e.Detected)
}

// PiVersionSupportsFullMode parses a semantic version from raw (for example
// "1.10.0", "pi v1.10.2", or "0.85.1") and reports whether it satisfies
// PiFullModeMinVersion. When no semantic version can be parsed, parsed is
// false and supported is true so custom or non-standard builds are not blocked
// by a silent probe.
func PiVersionSupportsFullMode(raw string) (supported, parsed bool) {
	m := semverPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 4 {
		return true, false
	}
	major, err1 := strconv.Atoi(m[1])
	minor, err2 := strconv.Atoi(m[2])
	_, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return true, false
	}
	return major > piFullModeMinMajor || (major == piFullModeMinMajor && minor >= piFullModeMinMinor), true
}

// ResolvePiExecutable resolves the actual `pi` CLI binary using the exact
// precedence used by pi-acp in full mode: PI_ACP_PI_BIN from env, then
// profile.AgentPath(), then `pi` on env's absolute PATH entries (or ambient
// exec.LookPath when env carries no PATH). When excludePath is non-empty,
// pointing at excludePath is refused to prevent recursive shim invocation.
func ResolvePiExecutable(env []string, profile Profile, excludePath string) (string, error) {
	cleanExclude := ""
	if strings.TrimSpace(excludePath) != "" {
		cleanExclude = filepath.Clean(excludePath)
	}
	validate := func(candidate, label string) (string, error) {
		candidate = strings.TrimSpace(candidate)
		if !filepath.IsAbs(candidate) {
			return "", fmt.Errorf("pi full-mode launch requires an absolute %s path, got %q", label, candidate)
		}
		if cleanExclude != "" && filepath.Clean(candidate) == cleanExclude {
			return "", fmt.Errorf("pi full-mode launch refuses recursive %s pointing at its own shim", label)
		}
		resolved, err := exec.LookPath(candidate)
		if err != nil {
			return "", fmt.Errorf("pi full-mode launch %s is not executable: %w", label, err)
		}
		return resolved, nil
	}
	if raw, ok := lookupEnvValue(env, "PI_ACP_PI_BIN"); ok && strings.TrimSpace(raw) != "" {
		return validate(raw, "PI_ACP_PI_BIN")
	}
	if agentPath := strings.TrimSpace(profile.AgentPath()); agentPath != "" {
		return validate(agentPath, "pi executable")
	}
	if pathEnv, hasPath := lookupEnvValue(env, "PATH"); hasPath {
		for _, dir := range filepath.SplitList(pathEnv) {
			if !filepath.IsAbs(dir) {
				continue
			}
			candidate := filepath.Join(dir, "pi")
			if resolved, err := validate(candidate, "pi executable"); err == nil {
				return resolved, nil
			}
		}
		return "", errors.New("pi full-mode launch could not resolve the pi executable on command PATH")
	}
	if resolved, err := exec.LookPath("pi"); err == nil {
		return validate(resolved, "pi executable")
	}
	return "", errors.New("pi full-mode launch could not resolve the pi executable")
}

func lookupEnvValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range slices.Backward(env) {
		if strings.HasPrefix(entry, prefix) {
			return entry[len(prefix):], true
		}
	}
	return "", false
}

// CheckPiFullModeVersion probes piBin --version under env and returns
// *PiVersionUnsupportedError when the reported version parses below
// PiFullModeMinVersion.
func CheckPiFullModeVersion(ctx context.Context, piBin string, env []string) error {
	version := ProbeExecutableVersion(ctx, piBin, env)
	if supported, parsed := PiVersionSupportsFullMode(version); parsed && !supported {
		return &PiVersionUnsupportedError{
			Detected: version,
			Minimum:  PiFullModeMinVersion,
		}
	}
	return nil
}

// versionProbeTimeout bounds an agent's --version run so a hung agent degrades
// to no reported version rather than holding the caller.
const versionProbeTimeout = 2 * time.Second

// versionProbeOutput bounds the bytes kept from an agent's stdout: a version
// line is short, and a chatty agent must not make the probe hold its flood.
const versionProbeOutput = 4096

// Version runs the profile's standard --version probe and returns the first
// output line. The probe is a vendor invocation like any other: it runs in the
// profile's filtered environment and never inherits Evener's bearer or
// configuration, it runs in a disposable directory rather than the hub's own,
// and its diagnostics on stderr never become a version. A profile probes only
// an identified underlying agent; one that identifies no agent reports no
// version. A failed, silent, or slow probe degrades to no version: an agent
// without a working --version still launches.
func (p Profile) Version(ctx context.Context) string {
	return ProbeExecutableVersion(ctx, p.agentPath, p.Environment(os.Environ()))
}

// ProbeExecutableVersion runs path --version in a disposable directory under
// env with a bounded timeout and stdout cap, returning the first trimmed line
// or "" on failure.
func ProbeExecutableVersion(ctx context.Context, path string, env []string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "evener-acp-version-")
	if err != nil {
		return ""
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Dir = dir
	cmd.Env = env
	// A killed shell can leave a pipe-holding child alive; bound the wait so a
	// slow probe never outlives its timeout.
	cmd.WaitDelay = 250 * time.Millisecond
	var out boundedBuffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return ""
	}
	line, _, _ := strings.Cut(out.String(), "\n")
	return strings.TrimSpace(line)
}

// boundedBuffer keeps at most versionProbeOutput bytes and reports every write
// as consumed, so the child is never blocked by the cap. The buffer is a field
// rather than an embedding: an embedded bytes.Buffer's ReadFrom would bypass
// Write and take the whole flood.
type boundedBuffer struct{ buf bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := max(versionProbeOutput-b.buf.Len(), 0)
	_, _ = b.buf.Write(p[:min(len(p), remaining)])
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }
