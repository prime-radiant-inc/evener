package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/internal/hubendpoint"
)

// hubLaunchEntrypoint is the path the process was started through, resolved
// once at startup. Restart uses it instead of resolving argv[0] again, so a
// changed PATH or working directory cannot redirect the exec.
var hubLaunchEntrypoint string
var hubLaunchResolvedPath string
var errHubLaunchEntrypoint error
var hubLaunchShareBinDir string
var hubLaunchBinarySHA256 string

// recordHubLaunchEntrypoint captures the hub's launch path, canonical startup
// backing executable, install layout, and binary digest once at startup so
// later PATH changes or repointed symlinks cannot masquerade as the running
// process's executable.
func recordHubLaunchEntrypoint(args []string, executable func() (string, error)) error {
	hubLaunchResolvedPath = ""
	hubLaunchShareBinDir = ""
	hubLaunchBinarySHA256 = ""
	hubLaunchEntrypoint, errHubLaunchEntrypoint = resolveLaunchEntrypoint(args, executable)
	if errHubLaunchEntrypoint != nil {
		return errHubLaunchEntrypoint
	}
	_, _, hubLaunchShareBinDir = hubInstallDirs()
	if resolved, err := filepath.EvalSymlinks(hubLaunchEntrypoint); err == nil {
		hubLaunchResolvedPath = resolved
	}
	if digest, err := launchBinaryDigest(hubLaunchEntrypoint); err == nil {
		hubLaunchBinarySHA256 = digest
	}
	return nil
}

var (
	launchDigestMu   sync.Mutex
	launchDigestInfo os.FileInfo
	launchDigest     string
)

type publishedHubEndpoint struct {
	configPath   string
	stateRoot    string
	configExists bool
}

var (
	publishedEndpointMu sync.Mutex
	publishedEndpoint   publishedHubEndpoint
)

func setHubPublishedEndpoint(configPath, stateRoot string, configExists bool) publishedHubEndpoint {
	publishedEndpointMu.Lock()
	defer publishedEndpointMu.Unlock()
	prev := publishedEndpoint
	publishedEndpoint = publishedHubEndpoint{
		configPath:   configPath,
		stateRoot:    stateRoot,
		configExists: configExists,
	}
	return prev
}

func restoreHubPublishedEndpoint(prev publishedHubEndpoint) {
	publishedEndpointMu.Lock()
	defer publishedEndpointMu.Unlock()
	publishedEndpoint = prev
}

func currentHubPublishedEndpoint() publishedHubEndpoint {
	publishedEndpointMu.Lock()
	defer publishedEndpointMu.Unlock()
	return publishedEndpoint
}

var errHubRestartLaunchPath = errors.New("hub launch path is unavailable")
var errHubProbeTimeout = errors.New("version probe timed out")

// hubProcessStartedAt is the process incarnation every client compares to
// confirm a restart. The health handler reports the same value.
var hubProcessStartedAt = time.Now().UTC()

// scheduleHubRestartOnly is the post-response exec seam. Tests replace it to
// observe the scheduled target without replacing the process.
var scheduleHubRestartOnly = scheduleHubRestartOnlyAfterResponse

// probeHubBinaryFn is the version-probe seam. Tests replace it to model a
// target changing between the pin and the probe.
var probeHubBinaryFn = probeHubBinary

// validateHubRestartConfigFn validates the staged binary against the config
// selector, working directory, and environment the in-place exec will inherit.
var validateHubRestartConfigFn = validateHubRestartConfig

func scheduleHubRestartOnlyAfterResponse(ctx context.Context, pin restartPin, binary string, args []string) {
	scheduleRestartAfterResponse(ctx, pin, binary, args, "restart", pin.shareBinDir != "")
}

// hubProbeTimeout bounds the version probe so a hanging target cannot hold a
// Settings read or a restart request.
var hubProbeTimeout = 2 * time.Second

const hubProbeOutputLimit = 4 << 10

// hubRestart answers evener/hub/restart: exec the binary at the hub's recorded
// launch path in place, after verifying it is a working Evener binary.
func hubRestart(ctx context.Context, _ appwire.HubRestartParams) (appwire.HubRestartResponse, error) {
	if !hubRestartSupported() {
		return appwire.HubRestartResponse{}, wireRefusal(appwire.InPlaceRestartUnsupported, errInPlaceRestartUnsupported)
	}
	if errHubLaunchEntrypoint != nil {
		return appwire.HubRestartResponse{}, wireRefusal(appwire.InPlaceRestartUnsupported, errHubLaunchEntrypoint)
	}
	if hubLaunchEntrypoint == "" {
		return appwire.HubRestartResponse{}, wireRefusal(appwire.InPlaceRestartUnsupported, errHubRestartLaunchPath)
	}
	if _, err := regularLaunchTarget(hubLaunchEntrypoint); err != nil {
		return appwire.HubRestartResponse{}, err
	}
	pin, err := pinInstalledBinary(hubLaunchEntrypoint)
	if err != nil {
		return appwire.HubRestartResponse{}, err
	}
	targetVersion, err := probeHubBinaryFn(hubLaunchEntrypoint)
	if err != nil {
		return appwire.HubRestartResponse{}, err
	}
	restartArgs := hubRestartArgsForOrigin(ctx, hubProcessArgs())
	if err := validateHubRestartConfigFn(ctx, hubLaunchEntrypoint, restartArgs); err != nil {
		return appwire.HubRestartResponse{}, wireRefusal(appwire.RestartConfigInvalid, err)
	}
	// The probe runs the file, so a concurrent build can replace it between
	// the pin and the probe. The response must name the bytes the scheduler
	// will later exec.
	if err := verifyPinnedBinary(hubLaunchEntrypoint, pin); err != nil {
		return appwire.HubRestartResponse{}, err
	}
	pin.shareBinDir = hubLaunchShareBinDir
	if err := tryLockHubUpdate(); err != nil {
		return appwire.HubRestartResponse{}, wireRefusal(appwire.UpdateInProgress, err)
	}
	scheduleHubRestartOnly(ctx, pin, hubLaunchEntrypoint, restartArgs)
	return appwire.HubRestartResponse{
		Restarting:     true,
		Incarnation:    hubProcessStartedAt,
		CurrentVersion: buildinfo.Version(),
		TargetVersion:  targetVersion,
	}, nil
}

// resolveLaunchEntrypoint records the path the process was started through and
// proves it names the running executable. The returned path preserves a
// symlinked entrypoint so a later restart still launches through it.
func resolveLaunchEntrypoint(args []string, executable func() (string, error)) (string, error) {
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return "", errors.New("empty argv[0]")
	}
	entry := canonicalInvocationPath(args[0])
	entryInfo, err := os.Stat(entry)
	if err != nil {
		return "", fmt.Errorf("launch path: %w", err)
	}
	if !entryInfo.Mode().IsRegular() {
		return "", errors.New("launch path is not a regular file")
	}
	if entryInfo.Mode().Perm()&0o111 == 0 {
		return "", errors.New("launch path is not executable")
	}
	exe, err := executable()
	if err != nil {
		return "", fmt.Errorf("running executable: %w", err)
	}
	if strings.TrimSpace(exe) == "" {
		return "", errors.New("running executable path is empty")
	}
	exeInfo, err := os.Stat(exe)
	if err != nil {
		return "", fmt.Errorf("running executable: %w", err)
	}
	if !os.SameFile(entryInfo, exeInfo) {
		return "", errors.New("launch path does not name the running executable")
	}
	return entry, nil
}

// regularLaunchTarget refuses a path that is no longer a regular executable
// before any read or exec. A FIFO or device swapped in after startup must not
// block a check or a restart.
func regularLaunchTarget(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("launch path: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("launch path is not a regular file")
	}
	if info.Mode().Perm()&0o111 == 0 {
		return nil, errors.New("launch path is not executable")
	}
	return info, nil
}

// launchBinaryDigest hashes the launch path once per unchanged file. The check
// runs on every Settings load; reading and hashing a large binary each time is
// avoidable when its size and mtime have not moved.
func launchBinaryDigest(path string) (string, error) {
	f, err := openInstalledRead(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	// Validate the opened descriptor, not an earlier path lookup: a target
	// swapped for a FIFO between the stat and the read must not block here
	// while launchDigestMu is held.
	if !info.Mode().IsRegular() {
		return "", errors.New("launch path is not a regular file")
	}
	launchDigestMu.Lock()
	defer launchDigestMu.Unlock()
	// Compare file identity as well as size and mtime: a replacement through a
	// new inode with the same size and preserved mtime must be rehashed.
	if launchDigestInfo != nil && os.SameFile(launchDigestInfo, info) &&
		launchDigestInfo.Size() == info.Size() && launchDigestInfo.ModTime().Equal(info.ModTime()) {
		return launchDigest, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	launchDigestInfo, launchDigest = info, hex.EncodeToString(sum[:])
	return launchDigest, nil
}

func hubEndpointCommandArgs(restartArgs []string) []string {
	var endpointArgs []string
	flagArgs := restartArgs
	if len(restartArgs) > 0 && restartArgs[0] == "hub" {
		endpointArgs = []string{"hub", "endpoint", "--json"}
		flagArgs = restartArgs[1:]
	} else {
		endpointArgs = []string{"endpoint", "--json"}
	}
	var configSelector, addrOverride string
	var configSet, addrSet bool
	for i := 0; i < len(flagArgs); i++ {
		arg := flagArgs[i]
		if arg == "--" {
			break
		}
		if val, consumed, ok := parseHubFlagValue(flagArgs, i, "config"); ok {
			configSelector, configSet = val, true
			i += consumed
			continue
		}
		if val, consumed, ok := parseHubFlagValue(flagArgs, i, "addr"); ok {
			addrOverride, addrSet = val, true
			i += consumed
			continue
		}
		if isOtherHubStringFlag(arg) && i+1 < len(flagArgs) {
			i++
		}
	}
	if configSet {
		endpointArgs = append(endpointArgs, "--config="+configSelector)
	}
	if addrSet {
		endpointArgs = append(endpointArgs, "--addr="+addrOverride)
	}
	return endpointArgs
}

func parseHubFlagValue(args []string, idx int, name string) (string, int, bool) {
	arg := args[idx]
	if arg == "-"+name || arg == "--"+name {
		if idx+1 < len(args) {
			return args[idx+1], 1, true
		}
		return "", 0, false
	}
	if v, ok := strings.CutPrefix(arg, "-"+name+"="); ok {
		return v, 0, true
	}
	if v, ok := strings.CutPrefix(arg, "--"+name+"="); ok {
		return v, 0, true
	}
	return "", 0, false
}

func isOtherHubStringFlag(arg string) bool {
	switch arg {
	case "-evener", "--evener",
		"-appwire-trace", "--appwire-trace",
		"-deploy-binary", "--deploy-binary",
		"-build-source", "--build-source":
		return true
	default:
		return false
	}
}

// validateHubRestartConfig invokes the staged binary's read-only `endpoint
// --json` subcommand in this process's own working directory and environment
// with the exact --config and --addr flags that syscall.Exec will inherit, so a
// malformed or repointed config refuses while the running hub stays attached.
func validateHubRestartConfig(ctx context.Context, binary string, restartArgs []string) error {
	probeCtx, cancel := context.WithTimeout(ctx, hubProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, binary, hubEndpointCommandArgs(restartArgs)...)
	cmd.Stdin = nil
	cmd.WaitDelay = 250 * time.Millisecond
	stdout := &cappedBuffer{limit: hubProbeOutputLimit}
	stderr := &cappedBuffer{limit: hubProbeOutputLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if probeCtx.Err() != nil && ctx.Err() == nil {
		return errHubProbeTimeout
	}
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return fmt.Errorf("restart config validation: %w: %s", err, detail)
		}
		return fmt.Errorf("restart config validation: %w", err)
	}
	report, err := hubendpoint.DecodeReport(strings.NewReader(stdout.String()))
	if err != nil {
		return fmt.Errorf("restart config validation: invalid endpoint report: %w", err)
	}
	if err := checkHubRestartEndpointIdentity(report); err != nil {
		return err
	}
	return nil
}

func checkHubRestartEndpointIdentity(report hubendpoint.Report) error {
	published := currentHubPublishedEndpoint()
	if published.stateRoot != "" && report.HubStateRoot != published.stateRoot {
		return fmt.Errorf("restart config validation: staged config selects hub_state_root %q, expected %q", report.HubStateRoot, published.stateRoot)
	}
	expectedConfig := published.configPath
	if expectedConfig != "" && !published.configExists && report.ConfigExists {
		if resolved, err := filepath.EvalSymlinks(expectedConfig); err == nil {
			expectedConfig = resolved
		}
	}
	if expectedConfig != "" && report.ConfigPath != expectedConfig {
		return fmt.Errorf("restart config validation: staged config selects %q, expected %q", report.ConfigPath, expectedConfig)
	}
	return nil
}

// probeHubBinary runs the target's --version with a deadline, a closed stdin,
// and a bounded combined output, and returns the short commit token. A target
// that does not identify itself as Evener is refused: the hub must not exec an
// arbitrary program that happens to answer --version.
func probeHubBinary(path string) (string, error) {
	version, _, err := probeHubBinaryInfo(path)
	return version, err
}

// probeHubBinaryInfo parses both the version token and optional parenthesized
// ISO8601 build timestamp from `evener --version` (buildinfo.VersionLong).
func probeHubBinaryInfo(path string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), hubProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Stdin = nil
	// A target that forks a child inheriting stdout keeps the copy pipe open
	// after the command is killed. WaitDelay closes it so the probe honors its
	// deadline instead of waiting for the child.
	cmd.WaitDelay = 250 * time.Millisecond
	stdout := &cappedBuffer{limit: hubProbeOutputLimit}
	stderr := &cappedBuffer{limit: hubProbeOutputLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", "", errHubProbeTimeout
	}
	if err != nil {
		return "", "", fmt.Errorf("version probe: %w", err)
	}
	line := versionLine(stdout.String())
	if line == "" {
		line = versionLine(stderr.String())
	}
	const prefix = "evener "
	if !strings.HasPrefix(line, prefix) {
		return "", "", errors.New("target did not identify itself as evener")
	}
	fields := strings.Fields(strings.TrimPrefix(line, prefix))
	if len(fields) == 0 {
		return "", "", errors.New("target reported no version")
	}
	token := fields[0]
	if token == "" {
		return "", "", errors.New("target reported an empty version")
	}
	var buildTime string
	if len(fields) >= 2 && strings.HasPrefix(fields[1], "(") && strings.HasSuffix(fields[1], ")") {
		candidate := strings.TrimSuffix(strings.TrimPrefix(fields[1], "("), ")")
		if _, err := time.Parse(time.RFC3339, candidate); err == nil {
			buildTime = candidate
		}
	}
	return token, buildTime, nil
}

// versionLine returns the first line when it is an Evener version banner, and
// the empty string otherwise. The probe reads stdout first, then stderr, so a
// target that writes diagnostics to stderr does not have to interleave safely
// with the banner.
func versionLine(out string) string {
	out = strings.TrimSpace(out)
	if i := strings.IndexByte(out, '\n'); i >= 0 {
		out = strings.TrimSpace(out[:i])
	}
	if !strings.HasPrefix(out, "evener ") {
		return ""
	}
	return out
}

// cappedBuffer keeps writes bounded while reporting success, so a target that
// floods stdout cannot grow the probe's memory.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	written := len(p)
	if remaining := b.limit - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.buf.Write(p)
	}
	return written, nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }
