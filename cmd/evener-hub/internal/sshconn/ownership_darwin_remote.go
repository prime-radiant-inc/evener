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

// launchctl print is filtered on the remote host. In particular its environment
// block is never returned wholesale across SSH. Arguments remain one per line.
func launchdDefinitionRemote(uid, label string) string {
	return "launchctl print " + shellquote.RemoteWord("gui/"+uid+"/"+label) + " | awk '/^[ \t]*(pid|program|working directory) =/ { print; next } /^[ \t]*arguments = \\{/ { a=1; print; next } a { print; if ($0 ~ /^[ \t]*}/) a=0; next } /^[ \t]*(inherited environment|environment) = \\{/ { e=1; next } e && /^[ \t]*}/ { e=0; next } e && /^[ \t]*(HOME|XDG_CONFIG_HOME|XDG_STATE_HOME|EVENER_HUB_LISTEN_ADDR) =>/ { print }'"
}

type launchdDefinition struct {
	pid, program, cwd string
	argv, env         []string
}

func parseLaunchdDefinition(out []byte) (launchdDefinition, error) {
	var def launchdDefinition
	args := false
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimLeft(line, " \t")
		if line == "" {
			continue
		}
		if line == "arguments = {" {
			if args || def.argv != nil {
				return def, errOwnerEvidence
			}
			args = true
			continue
		}
		if args {
			if line == "}" {
				args = false
			} else {
				def.argv = append(def.argv, line)
			}
			continue
		}
		key, value, ok := strings.Cut(line, " = ")
		if ok {
			switch key {
			case "pid":
				def.pid = value
			case "program":
				def.program = value
			case "working directory":
				def.cwd = value
			default:
				return def, errOwnerEvidence
			}
			continue
		}
		key, value, ok = strings.Cut(line, " => ")
		if !ok {
			return def, errOwnerEvidence
		}
		switch key {
		case "HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "EVENER_HUB_LISTEN_ADDR":
			for i, prior := range def.env {
				if strings.HasPrefix(prior, key+"=") {
					def.env = append(def.env[:i], def.env[i+1:]...)
					break
				}
			}
			def.env = append(def.env, key+"="+value)
		default:
			return def, errOwnerEvidence
		}
	}
	if def.pid == "" {
		def.pid = "0"
	}
	if args || !path.IsAbs(def.program) || len(def.argv) < 2 || def.argv[0] != def.program || validateHubArgv(def.argv) != nil {
		return def, errOwnerEvidence
	}
	if def.cwd == "" {
		def.cwd = "/"
	}
	slices.Sort(def.env)
	return def, nil
}

func (m *Manager) launchdOwners(ctx context.Context, host hostreg.Host, facts Preflight, selectedPID ...string) (map[supervisor]launchdDefinition, error) {
	defs, _, err := m.launchdOwnersWithPIDs(ctx, host, facts, false, selectedPID...)
	return defs, err
}

func parseLaunchdPIDs(out []byte) map[string]struct{} {
	pids := map[string]struct{}{}
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if _, err := numericPID(fields[0]); err == nil && fields[0] != "0" {
			pids[fields[0]] = struct{}{}
		}
	}
	return pids
}

func (m *Manager) launchdOwnersWithPIDs(ctx context.Context, host hostreg.Host, facts Preflight, collectPIDs bool, selectedPID ...string) (map[supervisor]launchdDefinition, map[string]struct{}, error) {
	if !isNumericUID(facts.UID) {
		return nil, nil, fmt.Errorf("%w: launchd UID unavailable", errOwnerEvidence)
	}
	out, err := m.ownerRead(ctx, host, "launchctl list")
	if err != nil {
		return nil, nil, err
	}
	var launchdPIDs map[string]struct{}
	if collectPIDs {
		launchdPIDs = parseLaunchdPIDs(out)
	}
	live, dormant := parseLaunchdHubs(out)
	listing := string(out)
	defs := map[supervisor]launchdDefinition{}
	for _, label := range append(live, dormant...) {
		if !isBareSafeLabel(label) {
			unrelated := false
			for line := range strings.SplitSeq(listing, "\n") {
				fields := strings.Fields(line)
				if len(fields) == 3 && fields[2] == label && len(selectedPID) == 1 && fields[0] != selectedPID[0] {
					unrelated = true
				}
			}
			if unrelated {
				continue
			}
			return nil, nil, errOwnerEvidence
		}
		out, err := m.ownerRead(ctx, host, launchdDefinitionRemote(facts.UID, label))
		if err != nil {
			return nil, nil, err
		}
		def, err := parseLaunchdDefinition(out)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: launchd definition unavailable", errOwnerEvidence)
		}
		defs[supervisor{kind: supervisorLaunchd, label: label}] = def
	}
	return defs, launchdPIDs, nil
}

func (m *Manager) darwinGeneration(ctx context.Context, host hostreg.Host, pid string) (string, error) {
	out, err := m.ownerRead(ctx, host, "ps -p "+pid+" -o lstart=")
	if err != nil {
		return "", err
	}
	generation := strings.TrimSpace(string(out))
	if generation == "" {
		return "", errOwnerEvidence
	}
	return generation, nil
}

func (m *Manager) resolveDarwinOwner(ctx context.Context, host hostreg.Host, facts Preflight, report hubendpoint.Report) (selectedOwner, error) {
	return m.resolveDarwinOwnerWithMode(ctx, host, facts, report, false)
}

func (m *Manager) resolveDarwinOwnerWithMode(ctx context.Context, host hostreg.Host, facts Preflight, report hubendpoint.Report, allowLegacyPredecessor bool) (selectedOwner, error) {
	var selectedPID []string
	if report.Running != nil {
		selectedPID = []string{strconv.Itoa(report.Running.PID)}
	}
	defs, launchdPIDs, err := m.launchdOwnersWithPIDs(ctx, host, facts, allowLegacyPredecessor, selectedPID...)
	if err != nil {
		return selectedOwner{}, err
	}
	var sup supervisor
	var def launchdDefinition
	// A running report supplies a locator only. A damaged report can still select
	// an unambiguous independently configured launchd service, without HTTP.
	for candidate, d := range defs {
		if d.pid == "0" {
			continue
		}
		if report.Running != nil && strconv.Itoa(report.Running.PID) != d.pid {
			continue
		}
		if err := m.hubExecutableMatches(ctx, host, d.program); err != nil {
			if report.Running != nil {
				// Keep the typed mismatch (and ErrRestart) reachable: a client
				// heals evener_path drift from it, so wrapping must not
				// replace the cause with the bare owner-evidence sentinel.
				return selectedOwner{}, fmt.Errorf("%w: selected launchd executable disagrees: %w", errOwnerEvidence, err)
			}
			continue
		}
		if err := m.checkOwnerConfig(ctx, host, d.argv, d.cwd, d.env, report); err != nil {
			if report.Running != nil {
				return selectedOwner{}, err
			}
			continue
		}
		if sup.kind != supervisorNone {
			return selectedOwner{}, fmt.Errorf("%w: multiple selected launchd services", errOwnerEvidence)
		}
		sup, def = candidate, d
	}
	pid := def.pid
	if sup.kind == supervisorNone {
		if report.Running == nil {
			// A prior selected ad-hoc PID is only a locator. Re-establish its user,
			// argv, executable, cwd, environment, root and birth below before use.
			m.mu.Lock()
			prior, ok := m.ownerWitnesses[host.Name]
			m.mu.Unlock()
			if !ok || prior.supervisor.kind != supervisorNone || !hostreg.SameRegistrationAndPresence(host, prior.host) || report.ConfigPath != prior.report.ConfigPath || report.HubStateRoot != prior.report.HubStateRoot {
				if allowLegacyPredecessor {
					return m.resolveAdHocLegacyDarwinOwner(ctx, host, facts, report, launchdPIDs)
				}
				return selectedOwner{}, errNoDarwinOwner
			}
			if allowLegacyPredecessor && report.State == "stopped" {
				aliveOut, err := m.ownerRead(ctx, host, processAliveRemote(prior.pid))
				if err != nil {
					return selectedOwner{}, err
				}
				if strings.TrimSpace(string(aliveOut)) == pidGoneMarker {
					return m.resolveAdHocLegacyDarwinOwner(ctx, host, facts, report, launchdPIDs)
				}
			}
			pid = prior.pid
		} else {
			pid = strconv.Itoa(report.Running.PID)
		}
	} else if pid == "0" && allowLegacyPredecessor && report.State == "stopped" {
		return selectedOwner{}, errNoDarwinOwner
	}
	owner, err := m.verifyDarwinOwnerPID(ctx, host, facts, report, sup, def, pid, allowLegacyPredecessor, true)
	if err != nil {
		return selectedOwner{}, err
	}
	m.rememberOwner(owner)
	return owner.clone(), nil
}

// resolveAdHocLegacyDarwinOwner locates an ad-hoc running pre-endpoint Darwin
// hub (not supervised by launchd and with no prior owner witness) during an
// explicitly confirmed legacy upgrade. Every candidate PID from process
// discovery must pass the full user, executable, config, root-lock vnode, and
// process-birth checks, must not belong to an unresolved launchd job, and
// exactly one candidate may match.
func (m *Manager) resolveAdHocLegacyDarwinOwner(ctx context.Context, host hostreg.Host, facts Preflight, report hubendpoint.Report, launchdPIDs map[string]struct{}) (selectedOwner, error) {
	candidates := m.processHubPIDs(ctx, host, facts.OS)
	if ctx.Err() != nil {
		return selectedOwner{}, ctx.Err()
	}
	var matched *selectedOwner
	for _, pid := range candidates {
		owner, err := m.verifyDarwinOwnerPID(ctx, host, facts, report, supervisor{}, launchdDefinition{}, pid, true, false)
		if err != nil {
			if ctx.Err() != nil {
				return selectedOwner{}, ctx.Err()
			}
			continue
		}
		if _, supervised := launchdPIDs[owner.pid]; supervised {
			return selectedOwner{}, fmt.Errorf("%w: selected process %s belongs to an unresolved launchd service", errOwnerEvidence, owner.pid)
		}
		if matched != nil && matched.pid != owner.pid {
			return selectedOwner{}, fmt.Errorf("%w: multiple selected ad-hoc Darwin owners", errOwnerEvidence)
		}
		copyOwner := owner
		matched = &copyOwner
	}
	if matched == nil {
		return selectedOwner{}, errNoDarwinOwner
	}
	m.rememberOwner(*matched)
	return matched.clone(), nil
}

func (m *Manager) verifyDarwinOwnerPID(ctx context.Context, host hostreg.Host, facts Preflight, report hubendpoint.Report, sup supervisor, def launchdDefinition, pid string, allowLegacyPredecessor, diagnoseMismatch bool) (selectedOwner, error) {
	if _, err := numericPID(pid); err != nil || pid == "0" {
		return selectedOwner{}, errOwnerEvidence
	}
	generation, err := m.darwinGeneration(ctx, host, pid)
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
	out, err := m.ownerRead(ctx, host, "lsof -a -p "+pid+" -d cwd -Fn")
	if err != nil {
		return selectedOwner{}, err
	}
	actualCwd, err := parseDarwinLsofCwd(out)
	if err != nil {
		return selectedOwner{}, fmt.Errorf("%w: Darwin process cwd disagrees", errOwnerEvidence)
	}
	var verifiedBareLaunchArgv []string
	if !path.IsAbs(argv[0]) && !strings.Contains(argv[0], "/") {
		verifiedExe, procErr := m.verifyDarwinBareExecutable(ctx, host, pid, argv[0], diagnoseMismatch)
		switch {
		case procErr == nil:
			verifiedBareLaunchArgv = slices.Clone(argv)
			verifiedBareLaunchArgv[0] = verifiedExe
		case allowLegacyPredecessor || errors.Is(procErr, errOwnerSelectionMismatch) || errors.Is(procErr, ErrRestart):
			// An authoritative mismatch or restart refusal from mapped-txt
			// inspection must never fall back to SSH's login PATH.
			return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, procErr)
		default:
			if err := m.checkOwnerExecutable(ctx, host, argv[0], actualCwd); err != nil {
				return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, err)
			}
		}
	} else if exeErr := m.checkOwnerExecutable(ctx, host, argv[0], actualCwd); exeErr != nil {
		if sup.kind == supervisorNone && driftedLauncherCandidate(argv[0], actualCwd, host, exeErr) {
			if verifiedExe, procErr := m.verifyDarwinBareExecutable(ctx, host, pid, path.Base(argv[0]), diagnoseMismatch); procErr == nil {
				verifiedBareLaunchArgv = slices.Clone(argv)
				verifiedBareLaunchArgv[0] = verifiedExe
			} else {
				return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, exeErr)
			}
		} else {
			return selectedOwner{}, fmt.Errorf("%w: %w", errOwnerEvidence, exeErr)
		}
	}
	configArgv := argv
	if verifiedBareLaunchArgv != nil {
		configArgv = verifiedBareLaunchArgv
		if allowLegacyPredecessor {
			argv = verifiedBareLaunchArgv
		}
	}
	if sup.kind != supervisorNone {
		matches, err := m.sameDirectory(ctx, host, actualCwd, def.cwd)
		if err != nil {
			return selectedOwner{}, err
		}
		if !matches {
			return selectedOwner{}, fmt.Errorf("%w: Darwin process cwd disagrees", errOwnerEvidence)
		}
	}
	if sup.kind == supervisorNone {
		def.cwd = actualCwd
		out, err = m.ownerRead(ctx, host, darwinEnvironmentRemote(pid))
		if err != nil {
			return selectedOwner{}, err
		}
		def.env, err = decodeOwnerEnvironment(out)
		if err != nil {
			return selectedOwner{}, err
		}
		if err := m.checkOwnerConfig(ctx, host, configArgv, def.cwd, def.env, report); err != nil {
			return selectedOwner{}, err
		}
	} else if !m.supervisorArgvMatches(ctx, host, pid, configArgv, def.argv, report, def.env, true) {
		return selectedOwner{}, errOwnerEvidence
	}
	owner := selectedOwner{host: host, pid: pid, supervisor: sup, generation: generation, argv: argv, cwd: def.cwd, cwdIdentity: actualCwd, env: def.env, report: report, legacyPredecessor: allowLegacyPredecessor}
	// Ad-hoc launch identity is argv, cwd and environment, just as for a fresh
	// start. Domain and service definition identify launchd ownership only.
	if sup.kind != supervisorNone {
		owner.launchArgv = slices.Clone(def.argv)
		owner.definition, owner.domainUID = launchdIntent(def), facts.UID
		if report.Running == nil && !slices.Equal(argv, def.argv) && !m.hasOwnerWitness(owner) {
			return selectedOwner{}, errOwnerEvidence
		}
	} else if verifiedBareLaunchArgv != nil {
		owner.launchArgv = verifiedBareLaunchArgv
	}
	// A witness is scoped to birth plus the entire independently selected launch,
	// never a PID alone. Without continuity, re-establish root-lock vnode
	// ownership and (outside an explicitly confirmed legacy predecessor restart,
	// whose atomic install already replaced the on-disk inode) mapped-image
	// capability.
	if report.Running == nil && !m.hasOwnerWitness(owner) {
		if err := m.checkDarwinRootVnode(ctx, host, pid, report.HubStateRoot); err != nil {
			return selectedOwner{}, err
		}
		if !allowLegacyPredecessor {
			if err := m.probeDarwinImage(ctx, host, pid, facts); err != nil {
				return selectedOwner{}, err
			}
		}
	}
	after, err := m.darwinGeneration(ctx, host, pid)
	if err != nil || after != generation {
		return selectedOwner{}, errOwnerEvidence
	}
	return owner.clone(), nil
}

// Darwin lsof cannot report flock ownership. Its vnode inventory can still
// independently corroborate that this process opened the selected root's lock,
// rather than infer that root from mutable TOML or executable capability.
func (m *Manager) checkDarwinRootVnode(ctx context.Context, host hostreg.Host, pid, root string) error {
	if !path.IsAbs(root) || strings.ContainsAny(root, "\r\n") {
		return errOwnerEvidence
	}
	lock := shellquote.RemoteWord(path.Join(root, "hub.lock"))
	command := "test ! -L " + lock + " && test -f " + lock + " && stat -f '%d %i' " + lock
	before, err := m.ownerRead(ctx, host, command)
	if err != nil {
		return err
	}
	fields := strings.Fields(string(before))
	if len(fields) != 2 {
		return errOwnerEvidence
	}
	dev, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || !isNumericUID(fields[1]) {
		return errOwnerEvidence
	}
	out, err := m.ownerRead(ctx, host, "lsof -a -p "+pid+" -F pftDi")
	if err != nil {
		return err
	}
	if !darwinOpenVnode(out, pid, dev, fields[1]) {
		return fmt.Errorf("%w: selected Darwin root lacks process vnode evidence", errOwnerEvidence)
	}
	after, err := m.ownerRead(ctx, host, command)
	if err != nil || !bytes.Equal(before, after) {
		return errOwnerEvidence
	}
	return nil
}

func darwinOpenVnode(out []byte, pid string, device uint64, inode string) bool {
	var process, fd, kind, dev, ino string
	found, bad := false, false
	finish := func() {
		if !isNumericUID(fd) {
			return // cwd and mapped executable vnodes are not open lock descriptors.
		}
		if kind != "" && kind != "REG" {
			return
		}
		d, err := strconv.ParseUint(strings.TrimPrefix(dev, "0x"), 16, 64)
		if err != nil || !isNumericUID(ino) || kind == "" {
			bad = true
		} else if kind == "REG" && d == device && ino == inode {
			found = true
		}
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		if len(line) < 2 {
			return false
		}
		switch line[0] {
		case 'p':
			if process != "" || line[1:] != pid {
				return false
			}
			process = line[1:]
		case 'f':
			if process == "" {
				return false
			}
			finish()
			fd, kind, dev, ino = line[1:], "", "", ""
		case 't', 'D', 'i':
			if fd == "" {
				return false
			}
			field := &kind
			switch line[0] {
			case 'D':
				field = &dev
			case 'i':
				field = &ino
			}
			if *field != "" {
				return false
			}
			*field = line[1:]
		default:
			return false
		}
	}
	finish()
	return found && !bad && process == pid
}

func (m *Manager) darwinMappedExecutablePaths(ctx context.Context, host hostreg.Host, pid string) ([]string, error) {
	out, err := m.ownerRead(ctx, host, "lsof -a -p "+pid+" -d txt -F pftn")
	if err != nil {
		return nil, err
	}
	mapped, ok := darwinMappedExecutables(out, pid)
	if !ok {
		return nil, fmt.Errorf("darwin mapped executable unavailable for pid %s", pid)
	}
	return mapped, nil
}

// verifyDarwinBareExecutable verifies a macOS hub process launched with a bare
// PATH name (such as `evener hub` from an interactive shell whose PATH included
// ~/.local/bin, omitted by non-interactive SSH). On Darwin, `ps -o comm=`
// prints bare argv[0], whereas `lsof -a -p <pid> -d txt -F pftn` reports the
// mapped executable vnode path even after atomic replacement. Prove a mapped
// executable matches the confirmed install target and return the verified
// absolute path for config inspection and relaunch.
func (m *Manager) verifyDarwinBareExecutable(ctx context.Context, host hostreg.Host, pid, argv0 string, diagnoseMismatch bool) (string, error) {
	mapped, err := m.darwinMappedExecutablePaths(ctx, host, pid)
	if err != nil {
		return "", err
	}
	expected, err := m.expectedHubExecutable(ctx, host)
	if err != nil {
		return "", err
	}
	matched := false
	expectedBase := path.Base(expected)
	argvBase := path.Base(argv0)
	var uniqueCand, uniqueResolved string
	var uniqueResolveAttempted, ambiguous bool
	for _, cand := range mapped {
		if cand == expected {
			matched = true
			break
		}
		var candResolved string
		var candResolveAttempted bool
		if path.Base(cand) == expectedBase {
			candResolveAttempted = true
			if actual, resolveErr := m.resolveRemotePath(ctx, host, cand); resolveErr == nil {
				if actual == expected {
					matched = true
					break
				}
				candResolved = actual
			}
		}
		if path.Base(cand) == argvBase && cand != "/usr/lib/dyld" {
			if uniqueCand != "" && uniqueCand != cand {
				ambiguous = true
			} else {
				uniqueCand = cand
				uniqueResolved = candResolved
				uniqueResolveAttempted = candResolveAttempted
			}
		}
	}
	if !matched {
		if diagnoseMismatch && uniqueCand != "" && !ambiguous {
			actual := uniqueResolved
			if actual == "" && !uniqueResolveAttempted {
				if resolved, resolveErr := m.resolveRemotePath(ctx, host, uniqueCand); resolveErr == nil && path.IsAbs(resolved) {
					actual = resolved
				}
			}
			if !path.IsAbs(actual) {
				actual = uniqueCand
			}
			runningPath := m.discoverLaunchSymlinkForCanonical(ctx, host, argv0, actual)
			if !path.IsAbs(runningPath) {
				runningPath = actual
			}
			configuredPath := host.EvenerPath
			if configuredPath == "" {
				configuredPath = expected
			}
			return "", fmt.Errorf("%w: %w", ErrRestart, &ExecutableMismatchError{
				Host:                   host.Name,
				RunningPath:            runningPath,
				ResolvedRunningPath:    actual,
				ConfiguredPath:         configuredPath,
				ResolvedConfiguredPath: expected,
			})
		}
		return "", fmt.Errorf("%w: host %q running Darwin executable does not match configured target %q; refusing to restart it",
			errOwnerSelectionMismatch, host.Name, expected)
	}
	return m.verifiedLaunchExecutablePath(host, expected), nil
}

func darwinMappedExecutables(out []byte, pid string) ([]string, bool) {
	var process, fd, kind, name string
	var paths []string
	finish := func() {
		if fd == "txt" && kind == "REG" && path.IsAbs(name) {
			paths = append(paths, name)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		if len(line) < 2 {
			return nil, false
		}
		switch line[0] {
		case 'p':
			if process != "" || line[1:] != pid {
				return nil, false
			}
			process = line[1:]
		case 'f':
			if process == "" {
				return nil, false
			}
			finish()
			fd, kind, name = line[1:], "", ""
		case 't':
			if fd == "" || kind != "" {
				return nil, false
			}
			kind = line[1:]
		case 'n':
			if fd == "" || name != "" {
				return nil, false
			}
			name = line[1:]
		default:
			return nil, false
		}
	}
	finish()
	return paths, process == pid && len(paths) > 0
}

// Darwin ps exposes process environment only through its wide command output.
// Filter on-host before returning anything. Whitespace-containing relevant values
// are ambiguous in ps serialization and refused, never truncated into new intent.
func darwinEnvironmentRemote(pid string) string {
	return "ps eww -p " + pid + " -o command= | awk '{ for (i=1; i<=NF; i++) if ($i ~ /^(HOME|XDG_CONFIG_HOME|XDG_STATE_HOME|EVENER_HUB_LISTEN_ADDR)=/) { if (i < NF && $(i+1) !~ /^[A-Za-z_][A-Za-z_0-9]*=/) exit 1; printf \"%s%c\", $i, 0 } }'"
}

func equalStrings(a, b []string) bool { return strings.Join(a, "\x00") == strings.Join(b, "\x00") }
func launchdIntent(def launchdDefinition) string {
	return def.program + "\x00" + def.cwd + "\x00" + strings.Join(def.argv, "\x00") + "\x00" + strings.Join(def.env, "\x00")
}

func (m *Manager) probeDarwinImage(ctx context.Context, host hostreg.Host, pid string, facts Preflight) error {
	return m.probeDarwinImageBuild(ctx, host, pid, facts, "")
}

func (m *Manager) probeDarwinImageBuild(ctx context.Context, host hostreg.Host, pid string, facts Preflight, version string) error {
	exe, err := m.expectedHubExecutable(ctx, host)
	if err != nil {
		return err
	}
	out, err := m.ownerRead(ctx, host, "stat -f '%d %i' "+shellquote.RemoteWord(exe))
	if err != nil {
		return err
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		return errOwnerEvidence
	}
	dev, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return errOwnerEvidence
	}
	// lsof D is a hexadecimal vnode device, i is decimal inode.
	mapped, err := m.ownerRead(ctx, host, "lsof -a -p "+pid+" -d txt -F Di")
	if err != nil {
		return err
	}
	found := false
	var currentDev uint64
	for line := range strings.SplitSeq(string(mapped), "\n") {
		if device, ok := strings.CutPrefix(line, "D"); ok {
			currentDev, _ = strconv.ParseUint(strings.TrimPrefix(device, "0x"), 16, 64)
		}
		if strings.HasPrefix(line, "i") && currentDev == dev && strings.TrimPrefix(line, "i") == fields[1] {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("%w: running Darwin image differs from inspected disk", errOwnerEvidence)
	}
	// Re-read capability only after image association and recheck the vnode after.
	out, err = m.runner.Run(ctx, evenerCommandArgv(m.opts, host, "launch-check", "--json"), nil)
	if err != nil {
		return fmt.Errorf("%w: running image contract unavailable", errOwnerEvidence)
	}
	contract, err := parseLaunchCheck(out)
	if err != nil {
		return errOwnerEvidence
	}
	again, err := m.ownerRead(ctx, host, "stat -f '%d %i' "+shellquote.RemoteWord(exe))
	if err != nil || !bytes.Equal(again, []byte(strings.Join(fields, " ")+"\n")) {
		return errOwnerEvidence
	}
	if contract.HubEndpointSchema != hubendpoint.SchemaVersion {
		return endpointMigration(host)
	}
	if version != "" && contract.Version != version {
		return fmt.Errorf("%w: running image build differs from pending replacement", errOwnerEvidence)
	}
	return ctx.Err()
}

func (m *Manager) revalidateStoppedLaunchd(ctx context.Context, host hostreg.Host, facts Preflight, owner selectedOwner) error {
	if facts.UID != owner.domainUID {
		return fmt.Errorf("%w: selected launchd domain changed", errOwnerEvidence)
	}
	defs, err := m.launchdOwners(ctx, host, facts)
	if err != nil {
		return err
	}
	def, ok := defs[owner.supervisor]
	if !ok || def.pid != "0" || launchdIntent(def) != owner.definition {
		return fmt.Errorf("%w: stopped launchd selection changed", errOwnerEvidence)
	}
	return nil
}

func parseDarwinLsofCwd(out []byte) (string, error) {
	var cwd string
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.HasPrefix(line, "n/") {
			cwd = strings.TrimPrefix(line, "n")
		}
	}
	if !path.IsAbs(cwd) || strings.ContainsAny(cwd, "\r\n") {
		return "", errors.New("process working directory unavailable")
	}
	return cwd, nil
}
