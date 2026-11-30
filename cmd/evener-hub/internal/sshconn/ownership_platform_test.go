package sshconn

import (
	"errors"
	"strings"
	"testing"
)

func TestRemoteRestartDarwinStoppedAdHocRejectsNewService(t *testing.T) {
	host, linux := ownerCommands(t)
	stopped := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-one")
	stopped.State, stopped.Running = "stopped", nil
	raw := mustOwnerJSON(t, stopped)
	darwin := darwinOwnerCommands(t, false, false)
	commands := []ownerCommand{{linux[0].command, raw}, {linux[9].command, raw}, darwin[1], darwin[2], darwin[3], darwin[4], {linux[9].command, raw}}
	fr, index := ownerRunner(t, commands)
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	prior := selectedOwner{host: host, pid: "4242", generation: "prior-birth", argv: []string{"/opt/evener", "hub", "--config=/srv/selected.toml", "--addr=[::]:0"}, cwd: "/srv", cwdIdentity: "/srv", env: []string{"HOME=/home/dev"}, report: stopped, domainUID: "1000"}
	m.setSelectedRestart(host, prior, selectedRelaunch(prior), "release-selected", "")
	facts := selectedRestartFacts()
	facts.OS, facts.UID = "darwin", "1000"
	if _, err := m.RestartForOperation(t.Context(), host, facts, nil); !errors.Is(err, errOwnerEvidence) {
		t.Fatalf("changed stopped authority=%v", err)
	}
	if *index != len(commands) || m.pendingRestart(host.Name).selected == nil || len(fr.recordedStarts()) != 0 {
		t.Fatal("changed stopped authority mutated or lost pending intent")
	}
}

// These are source-derived launchctl/ps/lsof command boundaries, not Darwin
// execution. The separate Linux fixture covers services sharing an executable.
func darwinOwnerCommands(t *testing.T, damaged, successor bool) []ownerCommand {
	t.Helper()
	host, linux := ownerCommands(t)
	pid, boot, start := "4242", "boot-one", "Fri Oct 16 10:00:00 2026\n"
	if successor {
		pid, boot, start = "4343", "boot-two", "Fri Oct 16 10:00:01 2026\n"
	}
	report := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", boot)
	if successor {
		report.Running.PID = 4343
		report.Running.Version = "release-selected"
		report.Running.BoundAddr = "127.0.0.1:24519"
		report.Running.LocalURL = "http://127.0.0.1:24519"
		report.Running.LoopbackURL = report.Running.LocalURL
	}
	if damaged {
		report.State, report.Reason, report.Running = "unavailable", "unreachable", nil
	}
	definition := "pid = " + pid + "\nprogram = /opt/evener\nworking directory = /srv\narguments = {\n/opt/evener\nhub\n--config=/srv/selected.toml\n--addr=[::]:0\n}\nHOME => /home/dev\n"
	// The unavailable case must independently inspect the service definition
	// rather than trust a report PID.
	listing := pid + "\t0\tcom.example.evener-hub\n"
	commands := []ownerCommand{{linux[0].command, mustOwnerJSON(t, report)}, {"launchctl list", listing}, {launchdDefinitionRemote("1000", "com.example.evener-hub"), definition}, {"canonical", "/opt/evener\n"}, {"canonical", "/opt/evener\n"}, {linux[9].command, mustOwnerJSON(t, report)}, {"ps -p " + pid + " -o lstart=", start}, {"ps -o user= -p " + pid, "dev\n"}, {hubArgvRemote(pid), ""}, {"ps -p " + pid + " -ww -o command=", "/opt/evener hub --config=/srv/selected.toml --addr=[::]:0\n"}, {"lsof -a -p " + pid + " -d cwd -Fn", "p" + pid + "\nfcwd\nn/srv\n"}, {"canonical", "/opt/evener\n"}, {"canonical", "/opt/evener\n"}, {"ps -p " + pid + " -o lstart=", start}}
	return commands
}

func TestRemoteRestartDarwinRetainedWitness(t *testing.T) {
	host, _ := ownerCommands(t)
	commands := darwinOwnerCommands(t, false, false)
	// Learn capability from a validated healthy generation before metadata damage.
	commands = append(commands, darwinOwnerCommands(t, true, false)...)
	commands = append(commands, darwinOwnerCommands(t, true, false)...)
	commands = append(commands, replacementGateCommands(t, darwinOwnerCommands(t, true, false), true)...)
	commands = append(commands, identityRestartCommand("darwin"))
	commands = append(commands, darwinOwnerCommands(t, false, true)...)
	// No predecessor time exists, so return a freshly verified successor time.
	commands = append(commands, darwinOwnerCommands(t, false, true)...)
	fr, index := ownerRunner(t, commands)
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	facts := selectedRestartFacts()
	facts.OS, facts.UID = "darwin", "1000"
	if _, err := m.resolveOwnedEndpoint(t.Context(), host, facts); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RestartForOperation(t.Context(), host, facts, nil); err != nil {
		t.Fatal(err)
	}
	if *index != len(commands) || m.pendingRestart(host.Name).active() || len(fr.recordedStarts()) != 0 {
		t.Fatal("Darwin no-report restart skipped evidence, retained pending intent or attached")
	}
}

func TestRemoteOwnerDarwinImageAssociation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		capability string
		capable    bool
	}{
		{name: "capable", capability: goodLaunchCheck, capable: true},
		{name: "old", capability: `{"protocol":"old","version":"old"}`},
		{name: "unsupported schema", capability: `{"protocol":"old","version":"old","hub_endpoint_schema":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, _ := ownerCommands(t)
			commands := darwinOwnerCommands(t, true, false)
			last := commands[len(commands)-1]
			commands = commands[:len(commands)-1]
			rootStat := "test ! -L /srv/state/hub.lock && test -f /srv/state/hub.lock && stat -f '%d %i' /srv/state/hub.lock"
			commands = append(commands, ownerCommand{rootStat, "16777234 777\n"}, ownerCommand{"lsof -a -p 4242 -F pftDi", "p4242\nf3\ntREG\nD0x1000012\ni777\n"}, ownerCommand{rootStat, "16777234 777\n"},
				ownerCommand{"canonical", "/opt/evener\n"}, ownerCommand{"stat -f '%d %i' /opt/evener", "16777234 12345\n"}, ownerCommand{"lsof -a -p 4242 -d txt -F Di", "p4242\nftxt\nD0x1000012\ni12345\n"}, ownerCommand{"/opt/evener launch-check --json", tc.capability}, ownerCommand{"stat -f '%d %i' /opt/evener", "16777234 12345\n"})
			if tc.capable {
				commands = append(commands, last)
			}
			fr, index := ownerRunner(t, commands)
			m := newTestManager(t, testRegistry(t, host), fr, Options{})
			facts := selectedRestartFacts()
			facts.OS, facts.UID = "darwin", "1000"
			_, err := m.resolveOwnedEndpoint(t.Context(), host, facts)
			if tc.capable && err != nil || !tc.capable && !errors.Is(err, ErrEndpointMigration) {
				t.Fatalf("image evidence=%v", err)
			}
			if *index != len(commands) || m.pendingRestart(host.Name).selected != nil {
				t.Fatal("image check mutated or skipped evidence")
			}
		})
	}
}

// TestRemoteOwnerDarwinStartingLegacyPredecessorResolvesAndRevalidates pins
// that an explicitly confirmed Darwin legacy upgrade proves the running launchd
// predecessor via launchd definition, birth, user, executable path, config,
// and root-lock vnode without requiring the old mapped inode to match the
// newly installed disk executable.
func TestRemoteOwnerDarwinStartingLegacyPredecessorResolvesAndRevalidates(t *testing.T) {
	host, _ := ownerCommands(t)
	buildPass := func(withRootVnode bool) []ownerCommand {
		commands := darwinOwnerCommands(t, true, false)
		report := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-one")
		report.HubStateRoot = "/srv/state"
		report.State, report.Reason, report.Running = "starting", "lock_held_without_record", nil
		commands[0].output = mustOwnerJSON(t, report)
		commands[5].output = mustOwnerJSON(t, report)
		if !withRootVnode {
			return commands
		}
		last := commands[len(commands)-1]
		commands = commands[:len(commands)-1]
		rootStat := "test ! -L /srv/state/hub.lock && test -f /srv/state/hub.lock && stat -f '%d %i' /srv/state/hub.lock"
		commands = append(commands,
			ownerCommand{rootStat, "16777234 777\n"},
			ownerCommand{"lsof -a -p 4242 -F pftDi", "p4242\nf3\ntREG\nD0x1000012\ni777\n"},
			ownerCommand{rootStat, "16777234 777\n"},
			last,
		)
		return commands
	}
	commands := append(buildPass(true), buildPass(false)...)
	fr, index := ownerRunner(t, commands)
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	facts := selectedRestartFacts()
	facts.OS, facts.UID = "darwin", "1000"
	got, err := m.resolveOwnedEndpointLegacy(t.Context(), host, facts)
	if err != nil || got.pid != "4242" || !got.legacyPredecessor {
		t.Fatalf("resolveOwnedEndpointLegacy = %+v err=%v", got, err)
	}
	reval, err := m.revalidateOwnedEndpointUsing(t.Context(), host, facts, got, m.resolveHostEndpoint)
	if err != nil || reval.pid != "4242" {
		t.Fatalf("revalidateOwnedEndpointUsing = %+v err=%v", reval, err)
	}
	if *index != len(commands) {
		t.Fatalf("consumed %d/%d commands", *index, len(commands))
	}
}

func TestRemoteOwnerDarwinAdHocLegacyPredecessorDiscoversAndVerifiesCandidate(t *testing.T) {
	host, linux := ownerCommands(t)
	report := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-one")
	report.HubStateRoot = "/srv/state"
	report.State, report.Reason, report.Running = "starting", "lock_held_without_record", nil
	rootStat := "test ! -L /srv/state/hub.lock && test -f /srv/state/hub.lock && stat -f '%d %i' /srv/state/hub.lock"
	commands := []ownerCommand{
		{linux[0].command, mustOwnerJSON(t, report)},
		{"launchctl list", ""},
		{"ps -A -o pid=,user=,command=", "4242 dev /opt/evener hub --config=/srv/selected.toml --addr=[::]:0\n"},
		{"ps -p 4242 -o lstart=", "Fri Oct 16 10:00:00 2026\n"},
		{"ps -o user= -p 4242", "dev\n"},
		{hubArgvRemote("4242"), ""},
		{"ps -p 4242 -ww -o command=", "/opt/evener hub --config=/srv/selected.toml --addr=[::]:0\n"},
		{"lsof -a -p 4242 -d cwd -Fn", "p4242\nfcwd\nn/srv\n"},
		{"canonical", "/opt/evener\n"},
		{"canonical", "/opt/evener\n"},
		{darwinEnvironmentRemote("4242"), "HOME=/home/dev\x00"},
		{linux[9].command, mustOwnerJSON(t, report)},
		{rootStat, "16777234 777\n"},
		{"lsof -a -p 4242 -F pftDi", "p4242\nf3\ntREG\nD0x1000012\ni777\n"},
		{rootStat, "16777234 777\n"},
		{"ps -p 4242 -o lstart=", "Fri Oct 16 10:00:00 2026\n"},
	}
	fr, index := ownerRunner(t, commands)
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	facts := selectedRestartFacts()
	facts.OS, facts.UID = "darwin", "1000"
	got, err := m.resolveOwnedEndpointLegacy(t.Context(), host, facts)
	if err != nil || got.pid != "4242" || got.supervisor.kind != supervisorNone || !got.legacyPredecessor {
		t.Fatalf("resolveOwnedEndpointLegacy ad-hoc darwin = %+v err=%v", got, err)
	}
	if *index != len(commands) {
		t.Fatalf("consumed %d/%d commands", *index, len(commands))
	}

	t.Run("refuses matching candidate owned by an unresolved custom-label launchd job", func(t *testing.T) {
		customCmds := append([]ownerCommand(nil), commands...)
		customCmds[1] = ownerCommand{"launchctl list", "PID\tStatus\tLabel\n4242\t0\tcom.ops.custom-daemon\n"}
		frCustom, _ := ownerRunner(t, customCmds)
		mCustom := newTestManager(t, testRegistry(t, host), frCustom, Options{})
		if got, err := mCustom.resolveOwnedEndpointLegacy(t.Context(), host, facts); !errors.Is(err, errOwnerEvidence) {
			t.Fatalf("custom-label launchd candidate = (%+v, %v), want errOwnerEvidence refusal", got, err)
		}
	})

	t.Run("verifies bare argv[0] via Darwin lsof txt mapping when SSH PATH omits ~/.local/bin", func(t *testing.T) {
		const (
			installedLink = "/Users/dev/.local/bin/evener"
			sharedBacking = "/Users/dev/.local/share/evener/bin/evener"
		)
		bareHost := host
		bareHost.EvenerPath = installedLink
		bareReport := report
		bareReport.State, bareReport.Reason, bareReport.Running = "stopped", "", nil
		buildCmds := func(txtPath string) []ownerCommand {
			lsofOut := "p4242\nftxt\ntREG\nn" + txtPath + "\nftxt\ntREG\nn/usr/lib/dyld\n"
			cmds := []ownerCommand{
				{installedLink + " hub endpoint --json --config /srv/selected.toml", mustOwnerJSON(t, bareReport)},
				{"launchctl list", ""},
				{"ps -A -o pid=,user=,command=", "4242 dev evener hub --config=/srv/selected.toml --addr=[::]:0\n"},
				{"ps -p 4242 -o lstart=", "Fri Oct 16 10:00:00 2026\n"},
				{"ps -o user= -p 4242", "dev\n"},
				{hubArgvRemote("4242"), ""},
				{"ps -p 4242 -ww -o command=", "evener hub --config=/srv/selected.toml --addr=[::]:0\n"},
				{"lsof -a -p 4242 -d cwd -Fn", "p4242\nfcwd\nn/srv\n"},
				{"lsof -a -p 4242 -d txt -F pftn", lsofOut},
				{resolveDeployCommand(installedLink), sharedBacking + "\n"},
			}
			if txtPath != sharedBacking {
				cmds = append(cmds, ownerCommand{resolveDeployCommand(txtPath), txtPath + "\n"})
			}
			cmds = append(cmds,
				ownerCommand{darwinEnvironmentRemote("4242"), "HOME=/home/dev\x00"},
				ownerCommand{ownerContext("/srv", []string{"HOME=/home/dev"}) + installedLink + " hub endpoint --json --config /srv/selected.toml --addr '[::]:0'", mustOwnerJSON(t, bareReport)},
				ownerCommand{rootStat, "16777234 777\n"},
				ownerCommand{"lsof -a -p 4242 -F pftDi", "p4242\nf3\ntREG\nD0x1000012\ni777\n"},
				ownerCommand{rootStat, "16777234 777\n"},
				ownerCommand{"ps -p 4242 -o lstart=", "Fri Oct 16 10:00:00 2026\n"},
			)
			return cmds
		}

		pass := buildCmds(sharedBacking)
		// Revalidation locates pid 4242 from the recorded witness (no ps -A scan)
		// and verifies generation, user, argv, cwd, lsof txt mapping, env, config,
		// and final generation (witness skips redundant root-lock vnode probe).
		revalPass := append([]ownerCommand{}, pass[0:2]...)
		revalPass = append(revalPass, ownerCommand{processAliveRemote("4242"), pidAliveMarker + "\n"})
		revalPass = append(revalPass, pass[3:12]...)
		revalPass = append(revalPass, pass[15])
		both := append(append([]ownerCommand{}, pass...), revalPass...)
		frBare, idxBare := ownerRunner(t, both)
		mBare := newTestManager(t, testRegistry(t, bareHost), frBare, Options{})
		got, err := mBare.resolveOwnedEndpointLegacy(t.Context(), bareHost, facts)
		if err != nil || got.pid != "4242" || !got.legacyPredecessor {
			t.Fatalf("Darwin bare argv[0] legacy owner = (%+v, %v), want live pid 4242", got, err)
		}
		if len(got.argv) != 4 || got.argv[0] != installedLink || got.argv[1] != "hub" || got.argv[2] != "--config=/srv/selected.toml" {
			t.Fatalf("Darwin bare got.argv = %q, want verified %q with flags preserved", got.argv, installedLink)
		}
		reval, err := mBare.revalidateOwnedEndpointUsing(t.Context(), bareHost, facts, got, mBare.resolveHostEndpoint)
		if err != nil || reval.pid != "4242" || *idxBare != len(both) {
			t.Fatalf("Darwin bare revalidate = (%+v, %v, cmds=%d/%d), want pid 4242", reval, err, *idxBare, len(both))
		}

		// Mismatched mapped executable must be rejected and fall back to errNoDarwinOwner.
		badPass := buildCmds("/opt/other/bin/evener")[1:11]
		frBad, idxBad := ownerRunner(t, badPass)
		mBad := newTestManager(t, testRegistry(t, bareHost), frBad, Options{})
		if _, err := mBad.resolveDarwinOwnerWithMode(t.Context(), bareHost, facts, bareReport, true); !errors.Is(err, errNoDarwinOwner) || *idxBad != len(badPass) {
			t.Fatalf("mismatched Darwin bare txt mapping = (%v, cmds=%d/%d), want errNoDarwinOwner", err, *idxBad, len(badPass))
		}
	})
}

func TestRemoteOwnerServiceAssociationWithoutVisibleLock(t *testing.T) {
	host, base := ownerCommands(t)
	// Resolve a service PID from its current definition and process context, then
	// independently inspect that owner and refresh the supervisor association.
	// The completed global read is empty: the candidate proof runs first, finds
	// no held lock on the reported PID, and leaves the service fallback intact.
	commands := []ownerCommand{base[0], {"selected-lock", ""}, {selectedLockCandidateRemote("/srv/state", "4242"), ""}, base[10], base[12], base[13]}
	commands = append(commands, base[4:10]...)
	commands = append(commands, ownerCommand{serviceLockVnodeRemote("/srv/state", "4242"), "match\n"}, base[11], base[14])
	commands = append(commands, base[2:17]...)
	commands = append(commands, base[10:15]...)
	fr, index := ownerRunner(t, commands)
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	owner, err := m.resolveOwnedEndpoint(t.Context(), host, selectedRestartFacts())
	if err != nil || owner.pid != "4242" || *index != len(commands) {
		t.Fatalf("service authority without lock: pid=%s err=%v commands=%d/%d", owner.pid, err, *index, len(commands))
	}
}

func TestRemoteOwnerRejectsUnresolvedServiceAsAdhoc(t *testing.T) {
	host, commands := ownerCommands(t)
	commands = append(commands[:10], ownerCommand{systemctlListUnits, ""}, ownerCommand{systemctlListUnitsUser, ""}, ownerCommand{"cat /proc/4242/cgroup", "0::/system.slice/evener-hub-selected.service\n"})
	fr, _ := ownerRunner(t, commands)
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	if _, err := m.RestartForOperation(t.Context(), host, selectedRestartFacts(), nil); !errors.Is(err, errOwnerEvidence) {
		t.Fatal(err)
	}
	for _, run := range fr.recordedRuns() {
		if strings.Contains(strings.Join(run, " "), "kill --") {
			t.Fatal("unresolved service was killed ad-hoc")
		}
	}
}

func TestRemoteOwnerDarwinRejectsMismatchedSelectedDefinition(t *testing.T) {
	host, _ := ownerCommands(t)
	commands := darwinOwnerCommands(t, false, false)[:5]
	commands[2].output = strings.ReplaceAll(commands[2].output, "/srv/selected.toml", "/srv/other.toml")
	commands = append(commands,
		ownerCommand{ownerContext("/srv", []string{"HOME=/home/dev"}) + resolveDeployCommand("/srv/other.toml"), "/srv/other.toml\n"},
		ownerCommand{ownerContext("/srv", []string{"HOME=/home/dev"}) + "stat -Lc '%d %i' /srv/other.toml 2>/dev/null || stat -L -f '%d %i' /srv/other.toml", "1 200\n"},
		ownerCommand{ownerContext("/srv", []string{"HOME=/home/dev"}) + "stat -Lc '%d %i' /srv/selected.toml 2>/dev/null || stat -L -f '%d %i' /srv/selected.toml", "1 100\n"})
	fr, index := ownerRunner(t, commands)
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	facts := selectedRestartFacts()
	facts.OS, facts.UID = "darwin", "1000"
	if _, err := m.RestartForOperation(t.Context(), host, facts, nil); !errors.Is(err, errOwnerEvidence) {
		t.Fatalf("mismatched definition=%v", err)
	}
	if *index != len(commands) || m.pendingRestart(host.Name).selected != nil {
		t.Fatal("mismatched selected service fell through to ad-hoc mutation")
	}
}
