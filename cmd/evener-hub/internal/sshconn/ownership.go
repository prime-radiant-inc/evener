package sshconn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/hubendpoint"
)

// Missing ownership/provenance is not positive evidence of a legacy image.
// Keep this separate from the terminal, positively unsupported capability.
var errOwnerEvidence = errors.New("sshconn: selected owner evidence missing")

// errNoUniqueLockOwner is the narrower failure of a global /proc/locks probe
// that ran to completion but produced no single usable owner. A transport
// failure or a lock identity that changed during the probe is not this error:
// the per-process candidate proof below must not paper over either.
var errNoUniqueLockOwner = fmt.Errorf("%w: hub lock has no unique visible owner", errOwnerEvidence)

// errNoDarwinOwner is the typed sentinel resolveDarwinOwner returns when no
// launchd service or witnessed ad-hoc PID owns the selected root, so
// resolveStartingOwner can fall back to stopped-owner resolution without
// matching prose.
var errNoDarwinOwner = fmt.Errorf("%w: no selected Darwin owner", errOwnerEvidence)

var errOwnerSelectionMismatch = fmt.Errorf("%w: different selected owner", errOwnerEvidence)

// A service selecting this config under a different root is not unrelated.
// In particular, a cwd-relative root must never permit a second fresh launch.
var errOwnerRootMismatch = fmt.Errorf("%w: same config selects a different state root", errOwnerSelectionMismatch)

// selectedOwner is a read-only live-owner snapshot, not a restart command or
// durable operation record. It grants no authority after any field changes.
// Call revalidateOwnedEndpointUsing immediately before consuming it for mutation.
// Stopped pending replacements require a separate retained launch/service intent.
type selectedOwner struct {
	host        hostreg.Host
	pid         string
	supervisor  supervisor
	generation  string
	argv        []string
	launchArgv  []string
	cwd         string
	cwdIdentity string
	report      hubendpoint.Report
	env         []string
	definition  string
	logPath     string
	domainUID   string
	// legacyPredecessor marks an owner resolved under an explicitly confirmed
	// legacy-ssh-upgrade restart, whose running predecessor predates the
	// endpoint schema and is proven through lock/service, user, executable, and
	// config checks without requiring probeOwnerImageCapability.
	legacyPredecessor bool
}

func (o selectedOwner) clone() selectedOwner {
	o.host.Roots = slices.Clone(o.host.Roots)
	o.argv = slices.Clone(o.argv)
	o.launchArgv = slices.Clone(o.launchArgv)
	o.env = slices.Clone(o.env)
	if o.report.Running != nil {
		running := *o.report.Running
		o.report.Running = &running
	}
	return o
}

func (o selectedOwner) launchArguments() []string {
	if o.launchArgv != nil {
		return o.launchArgv
	}
	return o.argv
}

// resolveOwnedEndpoint associates the selected root with independent process and
// service evidence. An endpoint PID alone is never kill authority. Default and
// explicit config selectors are resolved in the owner's cwd and narrow environment.
// No mutation, listener-port query, authentication or daemon launch occurs here.
func (m *Manager) resolveOwnedEndpoint(ctx context.Context, host hostreg.Host, facts Preflight) (selectedOwner, error) {
	return m.resolveOwnedEndpointUsing(ctx, host, facts, m.resolveHostEndpoint)
}

func (m *Manager) resolveOwnedEndpointLegacy(ctx context.Context, host hostreg.Host, facts Preflight) (selectedOwner, error) {
	return m.resolveOwnedEndpointWithMode(ctx, host, facts, m.resolveHostEndpoint, true)
}

// selectedLockCandidate is the running endpoint's own process, the only one
// that can hold the selected root's exclusive flock. It is a candidate for the
// independent per-process proof, never authority by itself.
func selectedLockCandidate(report hubendpoint.Report) string {
	if report.Running == nil || report.Running.PID <= 0 {
		return ""
	}
	return strconv.Itoa(report.Running.PID)
}

func (m *Manager) resolveOwnedEndpointUsing(ctx context.Context, host hostreg.Host, facts Preflight, read func(context.Context, hostreg.Host, Preflight) (hubendpoint.Report, error)) (selectedOwner, error) {
	return m.resolveOwnedEndpointWithMode(ctx, host, facts, read, false)
}

func (m *Manager) resolveOwnedEndpointWithMode(ctx context.Context, host hostreg.Host, facts Preflight, read func(context.Context, hostreg.Host, Preflight) (hubendpoint.Report, error), allowLegacyPredecessor bool) (selectedOwner, error) {
	// Capture the same effective executable that revalidation and replay compare,
	// including for Darwin and cold stopped services.
	m.applyResolvedTarget(&host)
	report, err := read(ctx, host, facts)
	if err != nil {
		return selectedOwner{}, err
	}
	if (report.State == "stopped" || report.State == "starting") && allowLegacyPredecessor {
		// During an explicitly confirmed legacy upgrade, a running pre-endpoint
		// hub holds only flock(2) (invisible to F_GETLK on Linux/Darwin) with no
		// hub-endpoint.json, so the newly installed binary's endpoint --json
		// reports "stopped" or "starting". Establish live lock/service/ad-hoc
		// ownership first (without requiring the old mapped image to speak the
		// new endpoint schema), falling back to stopped resolution only when no
		// live owner is present. Ordinary restarts keep their strict routing.
		return m.resolveStartingOwner(ctx, host, facts, report)
	}
	if report.State == "stopped" {
		return m.resolveStoppedOwner(ctx, host, facts, report)
	}
	return m.resolveLiveOwner(ctx, host, facts, report, allowLegacyPredecessor)
}

func (m *Manager) resolveStartingOwner(ctx context.Context, host hostreg.Host, facts Preflight, report hubendpoint.Report) (selectedOwner, error) {
	owner, found, err := m.resolveLiveLegacyOwner(ctx, host, facts, report)
	if err != nil {
		return selectedOwner{}, err
	}
	if found {
		return owner, nil
	}
	return m.resolveStoppedOwner(ctx, host, facts, report)
}

// resolveLiveLegacyOwner checks whether a running pre-endpoint hub still owns
// the selected root despite report.State == "stopped" or "starting". It
// returns (owner, true, nil) when a live owner is independently proven,
// (zero, false, nil) when absence is confirmed, and an error on probe failure
// or ambiguous live ownership.
func (m *Manager) resolveLiveLegacyOwner(ctx context.Context, host hostreg.Host, facts Preflight, report hubendpoint.Report) (selectedOwner, bool, error) {
	if facts.OS == "darwin" {
		owner, err := m.resolveDarwinOwnerWithMode(ctx, host, facts, report, true)
		if err == nil {
			return owner, true, nil
		}
		if ctx.Err() != nil {
			return selectedOwner{}, false, ctx.Err()
		}
		if errors.Is(err, errNoDarwinOwner) {
			return selectedOwner{}, false, nil
		}
		return selectedOwner{}, false, err
	}
	if facts.OS == "linux" {
		pid, lockErr := m.selectedLockPIDPreferring(ctx, host, report.HubStateRoot, "")
		if lockErr == nil {
			owner, err := m.resolveLinuxOwnerWithMode(ctx, host, report, pid, true, true)
			return owner, err == nil, err
		}
		if ctx.Err() != nil {
			return selectedOwner{}, false, ctx.Err()
		}
		pid, svcErr := m.selectedServicePID(ctx, host, report)
		if svcErr == nil {
			owner, err := m.resolveLinuxOwnerWithMode(ctx, host, report, pid, false, true)
			return owner, err == nil, err
		}
		if ctx.Err() != nil {
			return selectedOwner{}, false, ctx.Err()
		}
	}
	return selectedOwner{}, false, nil
}

func (m *Manager) resolveLiveOwner(ctx context.Context, host hostreg.Host, facts Preflight, report hubendpoint.Report, allowLegacyPredecessor bool) (selectedOwner, error) {
	if facts.OS == "darwin" {
		return m.resolveDarwinOwnerWithMode(ctx, host, facts, report, allowLegacyPredecessor)
	}
	if facts.OS != "linux" {
		return selectedOwner{}, fmt.Errorf("%w: host %q requires a live selected owner", errOwnerEvidence, host.Name)
	}
	pid, lockErr := m.selectedLockPIDPreferring(ctx, host, report.HubStateRoot, selectedLockCandidate(report))
	if lockErr == nil {
		return m.resolveLinuxOwnerWithMode(ctx, host, report, pid, true, allowLegacyPredecessor)
	}
	if ctx.Err() != nil {
		return selectedOwner{}, ctx.Err()
	}
	pid, err := m.selectedServicePID(ctx, host, report)
	if err != nil {
		return selectedOwner{}, err
	}
	return m.resolveLinuxOwnerWithMode(ctx, host, report, pid, false, allowLegacyPredecessor)
}

func (m *Manager) resolveLinuxOwner(ctx context.Context, host hostreg.Host, report hubendpoint.Report, pid string, fromLock bool) (selectedOwner, error) {
	return m.resolveLinuxOwnerWithMode(ctx, host, report, pid, fromLock, false)
}

func (m *Manager) resolveLinuxOwnerWithMode(ctx context.Context, host hostreg.Host, report hubendpoint.Report, pid string, fromLock, allowLegacyPredecessor bool) (selectedOwner, error) {
	if report.Running != nil && strconv.Itoa(report.Running.PID) != pid {
		return selectedOwner{}, fmt.Errorf("%w: selected record PID differs from independent lock owner", errOwnerEvidence)
	}
	before, err := m.ownerGeneration(ctx, host, pid)
	if err != nil {
		return selectedOwner{}, err
	}
	if err := m.checkHubOwner(ctx, host, pid); err != nil {
		return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, err)
	}
	argv, err := m.recoverHubArgvRaw(ctx, host, pid)
	if err != nil {
		return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, err)
	}
	cwdOut, err := m.ownerRead(ctx, host, "readlink /proc/"+pid+"/cwd")
	if err != nil {
		return selectedOwner{}, err
	}
	cwd, err := ownerPathOutput(cwdOut)
	if err != nil {
		return selectedOwner{}, fmt.Errorf("%w: process working directory unavailable", errOwnerEvidence)
	}
	var verifiedLaunchArgv []string
	var driftedAbsoluteExeErr error
	if !path.IsAbs(argv[0]) && !strings.Contains(argv[0], "/") {
		verifiedExe, procErr := m.verifyLinuxBareExecutable(ctx, host, pid, argv[0])
		switch {
		case procErr == nil:
			verifiedLaunchArgv = slices.Clone(argv)
			verifiedLaunchArgv[0] = verifiedExe
		case allowLegacyPredecessor || errors.Is(procErr, errOwnerSelectionMismatch) || errors.Is(procErr, ErrRestart):
			// An authoritative mismatch or restart error from /proc/<pid>/exe
			// must never fall back to SSH's login PATH.
			return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, procErr)
		default:
			if err := m.checkOwnerExecutable(ctx, host, argv[0], cwd); err != nil {
				return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, err)
			}
		}
	} else if exeErr := m.checkOwnerExecutable(ctx, host, argv[0], cwd); exeErr != nil {
		// An ad hoc Linux hub whose explicit (absolute or slash-relative)
		// launch symlink was repointed or removed (for example after adopting
		// its surviving companion launcher) still proves ownership via
		// /proc/<pid>/exe and relaunches through the verified configured
		// launcher. Supervised units keep strict argv checks.
		if driftedLauncherCandidate(argv[0], cwd, host, exeErr) {
			if verifiedExe, procErr := m.verifyLinuxBareExecutable(ctx, host, pid, path.Base(argv[0])); procErr == nil {
				verifiedLaunchArgv = slices.Clone(argv)
				verifiedLaunchArgv[0] = verifiedExe
				driftedAbsoluteExeErr = exeErr
			} else {
				return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, exeErr)
			}
		} else {
			return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, exeErr)
		}
	}
	configArgv := argv
	if verifiedLaunchArgv != nil {
		configArgv = verifiedLaunchArgv
		if allowLegacyPredecessor {
			argv = verifiedLaunchArgv
		}
	}
	env, err := m.ownerEnvironment(ctx, host, pid)
	if err != nil {
		return selectedOwner{}, err
	}
	if err := m.checkOwnerConfig(ctx, host, configArgv, cwd, env, report); err != nil {
		return selectedOwner{}, err
	}
	sup, launchArgv, err := m.supervisorForOwner(ctx, host, pid, configArgv, cwd, env, report)
	if err != nil {
		return selectedOwner{}, err
	}
	if driftedAbsoluteExeErr != nil && sup.kind != supervisorNone {
		return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, driftedAbsoluteExeErr)
	}
	if sup.kind == supervisorNone && launchArgv == nil && verifiedLaunchArgv != nil {
		launchArgv = verifiedLaunchArgv
	}
	owner := selectedOwner{host: host, pid: pid, supervisor: sup, generation: before, argv: argv, launchArgv: launchArgv, cwd: cwd, cwdIdentity: cwd, env: env, report: report, legacyPredecessor: allowLegacyPredecessor}
	if sup.kind != supervisorNone {
		owner.definition, err = m.serviceDefinition(ctx, host, sup)
		if err != nil {
			return selectedOwner{}, err
		}
		if report.Running == nil && !slices.Equal(argv, launchArgv) && !m.hasOwnerWitness(owner) {
			return selectedOwner{}, errOwnerEvidence
		}
	} else {
		out, err := m.ownerRead(ctx, host, "cat /proc/"+pid+"/cgroup")
		if err != nil {
			return selectedOwner{}, err
		}
		if cgroupHasEvenerHubService(out) {
			return selectedOwner{}, fmt.Errorf("%w: selected process belongs to an unresolved service", errOwnerEvidence)
		}
	}
	if report.Running == nil && !allowLegacyPredecessor && !m.hasOwnerWitness(owner) {
		if err := m.probeOwnerImageCapability(ctx, host, pid); err != nil {
			return selectedOwner{}, err
		}
	}
	after, err := m.ownerGeneration(ctx, host, pid)
	if err != nil {
		return selectedOwner{}, err
	}
	currentPID := pid
	if fromLock {
		currentPID, err = m.selectedLockPIDPreferring(ctx, host, report.HubStateRoot, selectedLockCandidate(report))
		if err != nil {
			return selectedOwner{}, err
		}
	} else {
		currentSupervisor, _, err := m.supervisorForOwner(ctx, host, pid, configArgv, cwd, env, report)
		if err != nil || currentSupervisor != sup || sup.kind == supervisorNone {
			return selectedOwner{}, errOwnerEvidence
		}
	}
	if before != after || currentPID != pid {
		return selectedOwner{}, fmt.Errorf("%w: selected generation changed during inspection", errOwnerEvidence)
	}
	m.rememberOwner(owner)
	return owner.clone(), nil
}

func (m *Manager) procExePath(ctx context.Context, host hostreg.Host, pid string) (string, error) {
	out, err := m.ownerRead(ctx, host, "readlink /proc/"+pid+"/exe")
	if err != nil {
		return "", err
	}
	rawExe, err := ownerPathOutput(out)
	if err != nil {
		return "", fmt.Errorf("process executable unavailable: %w", err)
	}
	exe := strings.TrimSuffix(rawExe, " (deleted)")
	if !path.IsAbs(exe) {
		return "", fmt.Errorf("process executable %q is not absolute", rawExe)
	}
	return exe, nil
}

func (m *Manager) verifiedLaunchExecutablePath(host hostreg.Host, fallback string) string {
	if p := strings.TrimSpace(host.EvenerPath); path.IsAbs(p) {
		return p
	}
	if p := strings.TrimSpace(m.resolvedTarget(host.Name)); path.IsAbs(p) {
		return p
	}
	return fallback
}

// verifyLinuxBareExecutable verifies a Linux hub process launched with a bare
// PATH name (such as `evener hub` from an interactive shell whose PATH included
// ~/.local/bin, omitted by non-interactive SSH). It reads /proc/<pid>/exe,
// strips Linux's post-rename " (deleted)" suffix, proves the backing executable
// matches the confirmed install target, and returns the verified absolute path
// for config inspection and relaunch.
func (m *Manager) verifyLinuxBareExecutable(ctx context.Context, host hostreg.Host, pid, argv0 string) (string, error) {
	exe, err := m.procExePath(ctx, host, pid)
	if err != nil {
		return "", err
	}
	if err := m.hubExecutableMatches(ctx, host, exe); err != nil {
		if mismatch, ok := errors.AsType[*ExecutableMismatchError](err); ok {
			actual := mismatch.ResolvedRunningPath
			if !path.IsAbs(actual) {
				actual = exe
			}
			if launcher := m.discoverLaunchSymlinkForCanonical(ctx, host, argv0, actual); path.IsAbs(launcher) {
				mismatch.RunningPath = launcher
			}
		}
		return "", err
	}
	return m.verifiedLaunchExecutablePath(host, exe), nil
}

// ownerExecutablePath anchors a slash-relative argv[0] to the process cwd
// without cleaning so symlink/.. segments keep filesystem meaning, leaving
// absolute paths and bare PATH names unchanged.
func ownerExecutablePath(executable, cwd string) string {
	if !path.IsAbs(executable) && strings.Contains(executable, "/") {
		return cwd + "/" + executable
	}
	return executable
}

func driftedLauncherCandidate(argv0, cwd string, host hostreg.Host, exeErr error) bool {
	if !path.IsAbs(argv0) && !strings.Contains(argv0, "/") {
		return false
	}
	resolvedArgv := ownerExecutablePath(argv0, cwd)
	hasParent := hasParentPathSegment(argv0)
	if mismatch, ok := errors.AsType[*ExecutableMismatchError](exeErr); ok {
		return hasParent || path.Clean(mismatch.RunningPath) != path.Clean(mismatch.ConfiguredPath)
	}
	if errors.Is(exeErr, ErrRemotePathMissing) {
		configured := strings.TrimSpace(host.EvenerPath)
		return configured == "" || hasParent || path.Clean(resolvedArgv) != path.Clean(configured)
	}
	return false
}

// A slash-relative argv[0] is relative to the process, not the SSH login cwd.
// Do not clean the concatenation: symlink/.. segments have filesystem meaning.
// Keep argv itself unchanged as frozen launch intent, and keep bare PATH names
// on the existing executable-name lookup path.
func (m *Manager) checkOwnerExecutable(ctx context.Context, host hostreg.Host, executable, cwd string) error {
	return m.hubExecutableMatches(ctx, host, ownerExecutablePath(executable, cwd))
}

func (m *Manager) revalidateOwnedEndpointUsing(ctx context.Context, host hostreg.Host, facts Preflight, prior selectedOwner, read func(context.Context, hostreg.Host, Preflight) (hubendpoint.Report, error)) (selectedOwner, error) {
	m.applyResolvedTarget(&host)
	if !hostreg.SameRegistrationAndPresence(host, prior.host) {
		return selectedOwner{}, fmt.Errorf("%w: host registration changed", errOwnerEvidence)
	}
	now, err := m.resolveOwnedEndpointWithMode(ctx, host, facts, read, prior.legacyPredecessor)
	if err != nil {
		return selectedOwner{}, err
	}
	if !sameOwner(now, prior) || (prior.report.Running != nil && now.report.Running != nil && prior.report.Running.BootID != now.report.Running.BootID) {
		return selectedOwner{}, fmt.Errorf("%w: selected owner changed", errOwnerEvidence)
	}
	return now, nil
}

func sameOwner(now, prior selectedOwner) bool {
	return hostreg.SameRegistrationAndPresence(now.host, prior.host) && sameProcess(now, prior) && sameLaunch(now, prior)
}

func sameProcess(now, prior selectedOwner) bool {
	// Birth evidence can have second or tick precision, so it is not unique
	// without the independently associated PID.
	return now.pid == prior.pid && now.generation == prior.generation
}

func sameLaunch(now, prior selectedOwner) bool {
	return sameLaunchWithEnv(now, prior, prior.env)
}

func sameLaunchWithEnv(now, prior selectedOwner, env []string) bool {
	argvMatches := slices.Equal(now.argv, prior.argv)
	if !sameProcess(now, prior) && prior.launchArgv != nil {
		if now.supervisor.kind != supervisorNone && now.launchArgv != nil {
			// Each live argv has independently matched this supervisor definition.
			// A new process starts its original intent, not an in-place bound-port argv.
			argvMatches = slices.Equal(now.launchArgv, prior.launchArgv)
		} else if now.supervisor.kind == supervisorNone && prior.supervisor.kind == supervisorNone &&
			len(prior.argv) > 0 && len(prior.argv) == len(prior.launchArgv) &&
			path.IsAbs(prior.launchArgv[0]) &&
			slices.Equal(prior.argv[1:], prior.launchArgv[1:]) {
			// An ad-hoc predecessor relaunched via its verified absolute launch
			// path (bare argv[0] or drifted absolute launcher) keeps every
			// argument identical except argv[0].
			argvMatches = slices.Equal(now.launchArguments(), prior.launchArgv)
		}
	}
	return now.supervisor == prior.supervisor && now.domainUID == prior.domainUID && now.cwdIdentity == prior.cwdIdentity && argvMatches && slices.Equal(now.env, env) && now.definition == prior.definition && now.report.ConfigPath == prior.report.ConfigPath && now.report.HubStateRoot == prior.report.HubStateRoot
}

func (m *Manager) hasOwnerWitness(owner selectedOwner) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	prior, ok := m.ownerWitnesses[owner.host.Name]
	return ok && sameOwner(owner, prior)
}

func (m *Manager) rememberOwner(owner selectedOwner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if prior, ok := m.ownerWitnesses[owner.host.Name]; ok && owner.report.Running == nil && sameOwner(owner, prior) {
		return // Preserve previously verified listener evidence through health loss.
	}
	if m.ownerWitnesses == nil {
		m.ownerWitnesses = make(map[string]selectedOwner)
	}
	m.ownerWitnesses[owner.host.Name] = owner.clone()
}

// Filter on the owning host before stdout crosses SSH. No unrelated environment
// value reaches the controller. NUL boundaries preserve both presence and value.
func ownerEnvironmentRemote(pid string) string {
	// Decimal byte tokens avoid optional grep -z and awk NUL-RS support. END
	// cannot be forged by encoded input and is emitted only after a successful
	// read, so the final parser propagates upstream failure without pipefail.
	// Stream values, retaining only a possible selected key, never data in argv.
	return "(exec 3< /proc/" + pid + "/environ || exit\n" + `
    { LC_ALL=C od -An -v -tu1 <&3 && printf 'END\n'; } |
    LC_ALL=C awk '
        $0 == "END" {
            if (done || active) { bad = 1; exit 1 }
            done = 1
            next
        }
        {
            if (done) { bad = 1; exit 1 }
            for (i = 1; i <= NF; i++) {
                if ($i !~ /^[0-9]+$/ || $i + 0 > 255) {
                    bad = 1
                    exit 1
                }
                b = $i + 0
                if (b == 0) {
                    if (mode == 1) printf "%c", 0 | "cat"
                    key = ""
                    mode = 0
                    active = 0
                } else {
                    active = 1
                    if (mode == 1) {
                        printf "%c", b | "cat"
                    } else if (mode == 0) {
                        if (b == 61) {
                            if (key == "HOME" || key == "XDG_CONFIG_HOME" ||
                                key == "XDG_STATE_HOME" || key == "EVENER_HUB_LISTEN_ADDR") {
                                printf "%s=", key | "cat"
                                emitted = 1
                                mode = 1
                            } else mode = 2
                        } else if (length(key) < length("EVENER_HUB_LISTEN_ADDR")) {
                            key = key sprintf("%c", b)
                        } else mode = 2
                    }
                }
            }
        }
        END {
            # BusyBox awk does not reliably report direct stdout write errors.
            # cat has constant argv, receives only selected bytes, and checks writes.
            if (emitted && close("cat") != 0) exit 1
            if (bad || !done || active) exit 1
        }
    '
)`
}

func (m *Manager) ownerEnvironment(ctx context.Context, host hostreg.Host, pid string) ([]string, error) {
	out, err := m.ownerRead(ctx, host, ownerEnvironmentRemote(pid))
	if err != nil {
		return nil, err
	}
	return decodeOwnerEnvironment(out)
}

func decodeOwnerEnvironment(out []byte) ([]string, error) {
	var env []string
	seen := map[string]bool{}
	for value := range bytes.SplitSeq(bytes.TrimSuffix(out, []byte{0}), []byte{0}) {
		if len(value) == 0 {
			continue
		}
		key, _, ok := strings.Cut(string(value), "=")
		if !ok || seen[key] || !slices.Contains(ownerEnvKeys, key) {
			return nil, fmt.Errorf("%w: ambiguous process environment", errOwnerEvidence)
		}
		seen[key] = true
		env = append(env, string(value))
	}
	slices.Sort(env)
	return env, nil
}

var ownerEnvKeys = []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "EVENER_HUB_LISTEN_ADDR"}

func ownerContext(cwd string, env []string) string {
	var remote strings.Builder
	remote.WriteString("CDPATH='' cd -P -- " + shellquote.RemoteWord(cwd) + " || exit; unset " + strings.Join(ownerEnvKeys, " ") + "; ")
	for _, value := range env {
		remote.WriteString("export " + shellquote.RemoteWord(value) + "; ")
	}
	return remote.String()
}

// Reuse the remote resolver in the process's cwd and narrow relevant environment,
// not the SSH login defaults. It rereads current TOML, including intentional edits.
func (m *Manager) checkOwnerConfig(ctx context.Context, host hostreg.Host, argv []string, cwd string, env []string, selected hubendpoint.Report) error {
	return m.checkOwnerConfigUsing(ctx, host, argv, cwd, env, selected, argv[0])
}

func (m *Manager) checkOwnerConfigUsing(ctx context.Context, host hostreg.Host, argv []string, cwd string, env []string, selected hubendpoint.Report, executable string, checks ...func(hubendpoint.Report) error) error {
	args := []string{executable, "hub", "endpoint", "--json"}
	if config, supplied := ownerConfigFlag(argv); supplied {
		if path.IsAbs(config) && config != selected.ConfigPath {
			// Retain the argv sanity check even if the process resolver reports
			// the selection. Compare actual files, not absolute path spellings.
			matches, err := m.configPathMatches(ctx, host, config, selected.ConfigPath, ownerContext(cwd, env))
			if err != nil {
				return err
			}
			if !matches {
				return fmt.Errorf("%w: process config disagrees with selection", errOwnerSelectionMismatch)
			}
		}
		args = append(args, "--config", config)
	} else if hasConfigFlag(argv) {
		return fmt.Errorf("%w: ambiguous config selector", errOwnerEvidence)
	}
	if addr, present := hubAddrFlag(argv); present {
		args = append(args, "--addr", addr)
	}
	words := make([]string, len(args))
	for i, arg := range args {
		words[i] = shellquote.RemoteWord(arg)
	}
	out, err := m.ownerRead(ctx, host, ownerContext(cwd, env)+strings.Join(words, " "))
	if err != nil {
		return err
	}
	report, err := hubendpoint.DecodeReport(bytes.NewReader(out))
	if err != nil {
		return fmt.Errorf("%w: process selection report is invalid", errOwnerEvidence)
	}
	matches, err := m.configPathMatches(ctx, host, report.ConfigPath, selected.ConfigPath, ownerContext(cwd, env))
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%w: process config/root disagrees with selection", errOwnerSelectionMismatch)
	}
	if report.HubStateRoot != selected.HubStateRoot {
		return errOwnerRootMismatch
	}
	for _, check := range checks {
		if err := check(report); err != nil {
			return err
		}
	}
	return nil
}

func hasConfigFlag(argv []string) bool {
	for _, arg := range argv[2:] {
		if arg == "--config" || arg == "-config" || strings.HasPrefix(arg, "--config=") || strings.HasPrefix(arg, "-config=") {
			return true
		}
	}
	return false
}

// A definition checksum avoids exporting arbitrary supervisor environment values.
// MainPID and other runtime properties are deliberately excluded. Changes to a
// unit's launch settings invalidate a pending replacement, not listener TOML edits.
func (m *Manager) serviceDefinition(ctx context.Context, host hostreg.Host, sup supervisor) (string, error) {
	out, err := m.ownerRead(ctx, host, serviceDefinitionRemote(sup))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 || len(fields)%2 != 0 {
		return "", fmt.Errorf("%w: service definition unavailable", errOwnerEvidence)
	}
	for _, field := range fields {
		if !isNumericUID(field) {
			return "", fmt.Errorf("%w: service definition unavailable", errOwnerEvidence)
		}
	}
	return strings.Join(fields, " "), nil
}

func serviceDefinitionRemote(sup supervisor) string {
	remote := "systemctl"
	if sup.kind == supervisorSystemdUser {
		remote += " --user"
	}
	manager := remote
	remote += " show --property=User,ExecStart,WorkingDirectory,Environment,EnvironmentFiles,PassEnvironment,UnsetEnvironment,SetLoginEnvironment -- " + shellquote.RemoteWord(sup.label)
	// ExecStart's runtime suffix contains changing PID/timestamps. Its path and
	// argv, not that suffix, are definition context. Freeze environment-file
	// contents too, since changing XDG_STATE_HOME can select a different owner.
	return "definition=$(" + remote + ") || exit; printf '%s\\n' \"$definition\" | sed 's/ ; start_time=.*$/ ; }/' | cksum; " +
		"manager_env=$(" + manager + " show-environment) || exit; printf '%s\\n' \"$manager_env\" | grep -E '^(HOME|XDG_CONFIG_HOME|XDG_STATE_HOME|EVENER_HUB_LISTEN_ADDR)=' | LC_ALL=C sort | cksum; " +
		"files=$(printf '%s\\n' \"$definition\" | sed -n 's/^EnvironmentFiles=//p'); set -f; set -- $files; " +
		"while [ \"$#\" -gt 0 ]; do [ \"$#\" -ge 2 ] || exit 1; file=$1; mode=$2; shift 2; " +
		"case \"$file\" in /*) ;; *) exit 1 ;; esac; " +
		"case \"$mode\" in '(ignore_errors=yes)'|'(ignore_errors=no)') ;; *) exit 1 ;; esac; " +
		"if [ -f \"$file\" ]; then cksum < \"$file\" || exit; " +
		"elif [ \"$mode\" = '(ignore_errors=yes)' ]; then printf '0 0\\n'; else exit 1; fi; done"
}

func (m *Manager) ownerRead(ctx context.Context, host hostreg.Host, remote string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := m.runner.Run(ctx, rawCommandArgv(m.opts, host, remote), nil)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return out, fmt.Errorf("%w: host %q owner probe: %w", errOwnerEvidence, host.Name, err)
	}
	return out, nil
}

// lockIdentityRemote pins the selected lock path and captures its decimal
// st_dev/st_ino identity. It never opens the lock; lockPinRemote rechecks the
// identity after every read that could be accepted.
func lockIdentityRemote(root string) string {
	return "lock=" + shellquote.RemoteWord(path.Join(root, "hub.lock")) + "; identity=$(test ! -L \"$lock\" && test -f \"$lock\" && stat -Lc '%d %i' \"$lock\") || exit; "
}

// lockKeyRemote derives the /proc locks device:inode key from $identity using
// Linux dev_t's major/minor encoding.
func lockKeyRemote() string {
	return "set -- $identity; [ \"$#\" -eq 2 ] || exit 1; " +
		"dev=$1; ino=$2; major=$(( ((dev >> 8) & 4095) | ((dev >> 32) & 4294963200) )); minor=$(( (dev & 255) | ((dev >> 12) & 4294967040) )); " +
		"key=$(printf '%02x:%02x:%s' \"$major\" \"$minor\" \"$ino\"); "
}

// lockPinRemote rechecks the selected inode identity after a read.
func lockPinRemote() string {
	return "current=$(test ! -L \"$lock\" && test -f \"$lock\" && stat -Lc '%d %i' \"$lock\") || exit; [ \"$current\" = \"$identity\" ] || exit 1; "
}

// Linux /proc/locks identifies the process holding this existing inode, not any
// listener on a guessed port. Unrelated lock churn can hide a held lock in a
// successful global-list read. Retry only byte-empty results, at most three
// reads in this one SSH command; this mitigates availability, not snapshot
// completeness. Never create, unlink, replace or acquire hub.lock in an
// observer, and pin the original identity immediately before acceptance.
func selectedLockRemote(root string) string {
	return lockIdentityRemote(root) + lockKeyRemote() +
		"for attempt in 1 2 3; do " +
		lockPinRemote() +
		// The sentinel preserves trailing newlines so malformed nonempty output
		// cannot become empty through command substitution and trigger a retry.
		"owners=$(awk -v key=\"$key\" '$2 == \"FLOCK\" && $3 == \"ADVISORY\" && $4 == \"WRITE\" && $6 == key { print $5 }' /proc/locks && printf '.') || exit; owners=${owners%.}; " +
		lockPinRemote() +
		"if [ -n \"$owners\" ]; then printf '%s' \"$owners\"; exit; fi; done"
}

// uniqueOwnerPID parses a completed probe that must name exactly one numeric
// PID. An empty result is errNoUniqueLockOwner so the caller may supplement it;
// a malformed or ambiguous result keeps the caller's existing refusal.
func uniqueOwnerPID(out []byte, ambiguous, invalid string) (string, error) {
	var owners []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			owners = append(owners, line)
		}
	}
	if len(owners) == 0 {
		return "", errNoUniqueLockOwner
	}
	pid, err := numericPID(owners[0])
	if err != nil || pid == "0" {
		return "", fmt.Errorf("%w: %s", errOwnerEvidence, invalid)
	}
	// A global-list read can repeat the same held row under churn; repeated
	// identical lines are one owner, while any distinct line is a real
	// conflict. A line holding several words is malformed, not a duplicate.
	for _, line := range owners[1:] {
		if line != pid {
			return "", fmt.Errorf("%w: %s", errOwnerEvidence, ambiguous)
		}
	}
	return pid, nil
}

func (m *Manager) selectedLockPID(ctx context.Context, host hostreg.Host, root string) (string, error) {
	if !path.IsAbs(root) {
		return "", fmt.Errorf("%w: state root is not absolute", errOwnerEvidence)
	}
	out, err := m.ownerRead(ctx, host, selectedLockRemote(root))
	if err != nil {
		return "", err
	}
	return uniqueOwnerPID(out, "multiple visible lock owners", "invalid lock owner")
}

// selectedLockPIDPreferring returns the unique /proc/locks owner. A successful
// global read can omit a continuously held row under unrelated lock churn even
// after its bounded retries, so when it yields no owner at all and a candidate
// PID is known, the candidate is proven independently from only its own fdinfo.
// A global probe that failed (transport, changed identity) or returned
// malformed/ambiguous owners keeps its existing refusal: the candidate proof
// supplements a completed empty read, it does not paper over any other failure.
func (m *Manager) selectedLockPIDPreferring(ctx context.Context, host hostreg.Host, root, candidate string) (string, error) {
	pid, err := m.selectedLockPID(ctx, host, root)
	if err == nil || !errors.Is(err, errNoUniqueLockOwner) || candidate == "" {
		return pid, err
	}
	verified, verifyErr := m.selectedLockCandidatePID(ctx, host, root, candidate)
	if verifyErr != nil {
		return "", fmt.Errorf("%w: candidate proof: %w", err, verifyErr)
	}
	return verified, nil
}

// selectedLockCandidatePID proves that the candidate itself holds the
// exclusive flock on the selected root's existing hub.lock, reading only that
// process's fdinfo. The kernel writes the lock row into fdinfo from the open
// file description, so unrelated global lock-list churn cannot hide it. The
// probe never opens, creates, unlinks, replaces or acquires the lock, and it
// pins the selected inode before and after the read; a stale or unrelated
// candidate (including a reused PID) is rejected because its fdinfo carries no
// FLOCK WRITE row with this inode's key.
func (m *Manager) selectedLockCandidatePID(ctx context.Context, host hostreg.Host, root, candidate string) (string, error) {
	if !path.IsAbs(root) {
		return "", fmt.Errorf("%w: state root is not absolute", errOwnerEvidence)
	}
	pid, err := numericPID(candidate)
	if err != nil || pid == "0" {
		return "", fmt.Errorf("%w: invalid lock candidate", errOwnerEvidence)
	}
	out, err := m.ownerRead(ctx, host, selectedLockCandidateRemote(root, pid))
	if err != nil {
		return "", err
	}
	return uniqueOwnerPID(out, "candidate has no unique lock owner", "invalid candidate lock owner")
}

// selectedLockCandidateRemote is the per-process companion to
// selectedLockRemote. It pins the selected inode, then reads the candidate's
// own fdinfo entries for a FLOCK ADVISORY WRITE row whose device/inode key
// matches. It never touches the lock beyond stat, and it refuses a candidate
// whose process, fdinfo, or selected inode is unavailable.
func selectedLockCandidateRemote(root, pid string) string {
	return lockIdentityRemote(root) + lockKeyRemote() + lockPinRemote() +
		// grep tolerates a descriptor that closes between the glob and the read;
		// awk exits nonzero if any file in its argument list is unreadable.
		"owners=$( { grep -h -s \"$key\" \"/proc/" + pid + "/fdinfo/\"* 2>/dev/null || true; } | awk -v key=\"$key\" -v pid=" + pid + " '$1 == \"lock:\" && $3 == \"FLOCK\" && $4 == \"ADVISORY\" && $5 == \"WRITE\" && $6 == pid && $7 == key && !seen[$6]++ { print $6 }' && printf '.') || exit; owners=${owners%.}; " +
		lockPinRemote() +
		"printf '%s' \"$owners\""
}

func ownerGenerationRemote(pid string) string {
	return "cat /proc/sys/kernel/random/boot_id && s=$(cat /proc/" + pid + "/stat) && s=${s##*) } && set -- $s && [ \"$#\" -ge 20 ] && shift 19 && printf '%s\\n' \"$1\""
}

func (m *Manager) ownerGeneration(ctx context.Context, host hostreg.Host, pid string) (string, error) {
	if _, err := numericPID(pid); err != nil {
		return "", err
	}
	out, err := m.ownerRead(ctx, host, ownerGenerationRemote(pid))
	if err != nil {
		return "", err
	}
	lines := strings.Fields(string(out))
	if len(lines) != 2 || !isBareSafeLabel(lines[0]) || !isNumericUID(lines[1]) {
		return "", fmt.Errorf("%w: process generation unavailable", errOwnerEvidence)
	}
	return lines[0] + ":" + lines[1], nil
}

// This executes the mapped original Linux image, not argv[0]'s current pathname.
// A completed valid unsupported contract is migration. Denied proc access,
// transport failure or malformed output is missing evidence, never absence or
// proof that the image is old. Callers must bracket this with owner/generation
// checks, as resolveOwnedEndpoint does.
func (m *Manager) probeOwnerImageCapability(ctx context.Context, host hostreg.Host, pid string) error {
	return m.probeOwnerImageBuild(ctx, host, pid, "")
}

func (m *Manager) probeOwnerImageBuild(ctx context.Context, host hostreg.Host, pid, version string) error {
	if _, err := numericPID(pid); err != nil {
		return err
	}
	out, err := m.ownerRead(ctx, host, "/proc/"+pid+"/exe launch-check --json")
	if err != nil {
		return err
	}
	if len(out) > 65536 {
		return fmt.Errorf("%w: running image contract unavailable", errOwnerEvidence)
	}
	contract, err := parseLaunchCheck(out)
	if err != nil {
		// The disk preflight taxonomy must not make missing running-image
		// evidence a terminal claim about that image's capability.
		return fmt.Errorf("%w: running image contract unavailable", errOwnerEvidence)
	}
	if contract.HubEndpointSchema != hubendpoint.SchemaVersion {
		return endpointMigration(host)
	}
	if version != "" && contract.Version != version {
		return fmt.Errorf("%w: running image build differs from pending replacement", errOwnerEvidence)
	}
	return nil
}

// Absolute config flags have unambiguous interpretation independent of service
// HOME, XDG defaults and cwd. Duplicate or absent selectors need more evidence.
func ownerConfigFlag(argv []string) (string, bool) {
	var config string
	count := 0
	for i := 2; i < len(argv); i++ {
		a := argv[i]
		for _, flag := range []string{"--config", "-config"} {
			if a == flag && i+1 < len(argv) {
				config = argv[i+1]
				count++
				i++
				break
			}
			if v, ok := strings.CutPrefix(a, flag+"="); ok {
				config = v
				count++
				break
			}
		}
	}
	return config, count == 1 && config != ""
}

func supervisorShowRemote(s supervisor) string {
	prefix := "systemctl"
	if s.kind == supervisorSystemdUser {
		prefix += " --user"
	}
	return prefix + " show --property=Id,MainPID,User,ExecStart,WorkingDirectory -- " + shellquote.RemoteWord(s.label)
}

// Candidate listings are not authority. Resolve every visible candidate before
// associating the selected lock owner, including the user scope when a system
// service is live. An unresolved listing/definition never means ad-hoc fallback.
func (m *Manager) supervisorForOwner(ctx context.Context, host hostreg.Host, pid string, argv []string, cwd string, env []string, report hubendpoint.Report, only ...supervisor) (supervisor, []string, error) {
	var candidates []supervisor
	for _, scope := range []struct {
		kind   supervisorKind
		remote string
	}{{supervisorSystemd, systemctlListUnits}, {supervisorSystemdUser, systemctlListUnitsUser}} {
		out, err := m.ownerRead(ctx, host, scope.remote)
		if err != nil {
			if !supervisorListingAbsent(out) && (scope.kind != supervisorSystemdUser || !systemdUserBusAbsent(out)) {
				return supervisor{}, nil, err
			}
			continue
		}
		live, dormant := parseSystemdHubs(out)
		for _, label := range append(live, dormant...) {
			candidate := supervisor{kind: scope.kind, label: label}
			if len(only) == 0 || candidate == only[0] {
				candidates = append(candidates, candidate)
			}
		}
	}
	var chosen supervisor
	var chosenArgv []string
	for _, candidate := range candidates {
		out, err := m.ownerRead(ctx, host, supervisorShowRemote(candidate))
		if err != nil {
			return supervisor{}, nil, err
		}
		fields := map[string]string{}
		for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				return supervisor{}, nil, fmt.Errorf("%w: malformed service definition", errOwnerEvidence)
			}
			if _, exists := fields[key]; exists {
				return supervisor{}, nil, fmt.Errorf("%w: duplicate service property", errOwnerEvidence)
			}
			fields[key] = value
		}
		for _, key := range []string{"Id", "MainPID", "User", "ExecStart", "WorkingDirectory"} {
			if _, ok := fields[key]; !ok {
				return supervisor{}, nil, fmt.Errorf("%w: incomplete service definition", errOwnerEvidence)
			}
		}
		if fields["Id"] != candidate.label || !isNumericUID(fields["MainPID"]) {
			return supervisor{}, nil, fmt.Errorf("%w: service identity unavailable", errOwnerEvidence)
		}
		if fields["MainPID"] != pid {
			continue
		}
		definitionArgv, err := corroborateSystemdExecStart(out, fields, argv)
		if err != nil {
			return supervisor{}, nil, err
		}
		argvMatches := m.supervisorArgvMatches(ctx, host, pid, argv, definitionArgv, report, env, false)
		if pid == "0" && !argvMatches {
			continue
		}
		user, ok := effectiveUserName(host)
		if !ok {
			userOut, err := m.ownerRead(ctx, host, "id -un")
			if err != nil {
				return supervisor{}, nil, err
			}
			user = strings.TrimSpace(string(userOut))
		}
		definitionUser := fields["User"]
		if definitionUser == "" {
			definitionUser = "root"
			if candidate.kind == supervisorSystemdUser {
				definitionUser = user
			}
		}
		workingDirectory := fields["WorkingDirectory"]
		if workingDirectory == "" {
			workingDirectory = "/"
			if candidate.kind == supervisorSystemdUser {
				out, err := m.ownerRead(ctx, host, "getent passwd "+shellquote.RemoteWord(user)+" | cut -d: -f6")
				if err != nil {
					return supervisor{}, nil, fmt.Errorf("%w: user-service home unavailable", errOwnerEvidence)
				}
				workingDirectory, err = ownerPathOutput(out)
				if err != nil {
					return supervisor{}, nil, err
				}
			}
		}
		userMatches, err := m.sameUser(ctx, host, definitionUser, user)
		if err != nil {
			return supervisor{}, nil, err
		}
		directoryMatches, err := m.sameDirectory(ctx, host, workingDirectory, cwd)
		if err != nil {
			return supervisor{}, nil, err
		}
		if !userMatches || !directoryMatches || !argvMatches || !strings.HasSuffix(fields["ExecStart"], " }") {
			return supervisor{}, nil, fmt.Errorf("%w: service definition disagrees with selected process", errOwnerEvidence)
		}
		if chosen.kind != supervisorNone {
			return supervisor{}, nil, fmt.Errorf("%w: multiple services associate with selected process", errOwnerEvidence)
		}
		chosen, chosenArgv = candidate, definitionArgv
	}
	return chosen, chosenArgv, nil
}
