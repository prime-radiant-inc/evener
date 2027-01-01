//go:build (linux && amd64) || (darwin && arm64)

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/selfupdate"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// Build the test and CLIs with CGO_ENABLED=0 for the empty chroot.
// Run with -test.run=^TestTranscriptMixedCLI$ -- transcript-mixed-cli /absolute/legacy /absolute/aware /absolute/coordinated.
// Only the installed child runs the census, inside its own PID namespace and procfs.
func TestTranscriptMixedCLI(t *testing.T) {
	switch flag.Arg(0) {
	case "transcript-mixed-cli-child":
		if pid, err := os.Readlink("/proc/self"); os.Getpid() != 1 || err != nil || pid != "1" {
			t.Fatal("private PID namespace and procfs required")
		}
		testTranscriptMixedCLI(t, "/legacy/evener", "/aware/evener", "/coordinated/evener")
		return
	case "transcript-mixed-cli":
		if runtime.GOOS != "linux" {
			t.Skip("requires a private PID namespace")
		}
		if !filepath.IsAbs(flag.Arg(1)) || !filepath.IsAbs(flag.Arg(2)) || !filepath.IsAbs(flag.Arg(3)) || flag.Arg(1) == flag.Arg(2) {
			t.Fatal("supply absolute paths to the legacy, archive-aware and coordinated CLIs")
		}
	default:
		t.Skip("opt-in mixed CLI release test")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"proc", "tmp", "dev", "bin", "legacy", "aware", "coordinated", "share/evener/bin"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "dev", "null"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for dir, binary := range map[string]string{"share/evener/bin": currentExecutable(), "legacy": flag.Arg(1), "aware": flag.Arg(2), "coordinated": flag.Arg(3)} {
		if err := os.WriteFile(filepath.Join(home, dir, "evener"), fileBytes(t, binary), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Mounting over the host's /proc would leave stacked mounts, which the
	// production visibility check rightly rejects. Expose just the new mount.
	cmd := exec.CommandContext(t.Context(), "unshare", "--map-root-user", "--mount", "--propagation", "private", "--pid", "--fork", "--net", "sh", "-ec", `
		mount -t proc proc proc
		ip link set lo up
		exec chroot . /share/evener/bin/evener -test.run='^TestTranscriptMixedCLI$' -test.v -test.timeout=2m -- transcript-mixed-cli-child`)
	cmd.Dir = home
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin", "HOME=/", "TMPDIR=/tmp", "GOMAXPROCS=2"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("native CLI test: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}

func testTranscriptMixedCLI(t *testing.T, legacyBinary, awareBinary, coordinatedBinary string) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	root, err := DefaultHubStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	glob, err := DefaultStateGlob()
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(home, "alpha")
	project := func(dir string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		project, err := identifier.ResolveProject(dir)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(filepath.Dir(glob), project.ID)
	}
	other := filepath.Join(home, "beta")
	state, sibling := project(work), project(other)
	seed := func(dir, cwd string, parent *mixedHistory) *mixedHistory {
		t.Helper()
		id, marker := hubtest.SessionID(t), hubtest.SessionID(t)
		stamp := time.Date(2014, 1, 1, 0, 0, 0, 0, time.UTC)
		meta := schema.SessionMeta{CreatedAt: stamp, UpdatedAt: stamp, ProfileID: "fake", Model: fakellm.ModelID, EnvInfo: schema.EnvironmentInfo{WorkingDir: cwd}}
		ref := "proj:" + filepath.Base(dir) + ":" + id
		if parent != nil {
			meta.IsSubagent, meta.ScratchTreeRootID = true, parent.id
			meta.ParentSessionID, meta.JobTreeRootSessionID = parent.id, parent.id
			writeDelegateDescriptors(t, state, parent.id, delegateLink{childID: id})
		}
		seedPastJournal(t, dir, id, "", meta,
			schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("padding ", 4096))),
			schema.NewTurn(schema.TurnUserInput, llm.User(marker)))
		if err := os.WriteFile(schema.SessionAPILogPath(dir, id), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		h := &mixedHistory{id: id, marker: marker, ref: ref, path: schema.SessionTranscriptPath(dir, id)}
		h.capture(t, "")
		return h
	}
	prior, coordinated := seed(state, work, nil), seed(sibling, other, nil)
	if root != filepath.Join(home, "state", "evener") || !physicalTranscriptDir(root) {
		t.Fatalf("unexpected state root: %s", root)
	}
	provider, proxy := newFakeLLMProvider(t), startOutsideProxy(t)
	t.Cleanup(func() {
		if hosts := proxy.asked(); len(hosts) != 0 {
			t.Errorf("unexpected outbound requests: %v", hosts)
		}
	})
	config := filepath.Join(home, "config", "evener", "providers.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(tutorialProviderConfig(provider.BaseURL())), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(tutorialChildEnvironment(t, home), proxy.env()...)
	env = append(env, "GOMAXPROCS=2", "PATH=/usr/bin:/bin")
	// Each serve resolves its project's only history before the CLI families
	// and idle neighbors exist. Only the legacy server overrides the run dir.
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	serve := func(binary, cwd, dir, run string, h *mixedHistory) (rendezvous.Entry, <-chan error) {
		t.Helper()
		server := exec.CommandContext(ctx, binary, "serve", "--addr", rendezvous.UnixListenAddr,
			"--state-dir", dir, "--resume-last", "--disable-memory", "--model", "fake/"+fakellm.ModelID)
		if run != "" {
			server.Args = append(server.Args, "--run-dir", run)
		} else {
			var err error
			run, err = rendezvous.DefaultDir()
			if err != nil {
				t.Fatal(err)
			}
		}
		server.Dir, server.Env = cwd, env
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
		exit := make(chan error, 1)
		go func() { exit <- server.Wait(); close(exit) }()
		t.Cleanup(func() { <-exit })
		entry, err := waitForRendezvousOrExit(ctx, run, server.Process.Pid, exit)
		if err != nil || entry.SessionID != h.id || entry.CoordinatesTranscriptWrites != (h == coordinated) {
			t.Fatalf("unexpected server registration for %s: %v", h.ref, err)
		}
		h.capture(t, "")
		return entry, exit
	}
	run := t.TempDir()
	owner, exit := serve(legacyBinary, work, state, run, prior)
	_, coordinatedExit := serve(coordinatedBinary, other, sibling, "", coordinated)
	legacy, aware := seed(state, work, nil), seed(state, work, nil)
	oldChild, awareChild := seed(sibling, other, legacy), seed(sibling, other, aware)
	idle := []*mixedHistory{seed(state, work, nil), seed(sibling, other, nil)}
	start := func(binary string, h *mixedHistory) *mixedCLI {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		prompt := "resume-nonce-" + h.id
		cmd := exec.CommandContext(ctx, binary, "--resume", h.id, "--state-dir", state, "--api-log=off",
			"--no-default-marketplaces", "--disable-memory", "--model", "fake/"+fakellm.ModelID, prompt)
		cmd.Dir, cmd.Env = work, env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatal(err)
		}
		exited := make(chan struct{})
		var exitErr error
		go func() {
			exitErr = cmd.Wait()
			close(exited)
		}()
		t.Cleanup(func() { cancel(); <-exited })
		wait := func() {
			t.Helper()
			<-exited
			if exitErr != nil {
				t.Fatalf("%s exited: %v: %s", binary, exitErr, stderr.String())
			}
		}
		next := func() *fakellm.Call {
			t.Helper()
			call, err := provider.Next(exited)
			if err != nil {
				wait()
				t.Fatal(err)
			}
			if dailyUserCount(call, prompt) != 1 || call.Body["model"] != fakellm.ModelID {
				t.Fatalf("unexpected CLI request for %s", h.ref)
			}
			return call
		}
		cli := &mixedCLI{call: next(), next: next, wait: wait, history: h, state: state}
		cli.live(t)
		return cli
	}
	old := start(legacyBinary, legacy)
	web := mixedInstalledHub(t, root, glob)
	if !transcriptInstallReady(web) {
		t.Fatal("managed install not ready")
	}
	entries, generation := web.cfg.Past.Installed()
	if len(entries) != 8 {
		t.Fatalf("unexpected catalog: %d entries", len(entries))
	}
	for _, h := range append(idle, legacy, oldChild, aware, awareChild, prior, coordinated) {
		entry, ok := web.cfg.Past.Lookup(h.id)
		if !ok || pastTranscriptPath(entry) != h.path || entry.Row().IsSubagent != (h == oldChild || h == awareChild) {
			t.Fatalf("wrong catalog entry for %s", h.ref)
		}
	}
	t.Logf("installed generation %d with %d entries while old CLI holds %s", generation, len(entries), legacy.ref)
	var worker transcriptCatchup
	defer worker.close()
	sweep := func(t *testing.T) {
		t.Helper()
		var inspected, attempted int
		for {
			batch, err := worker.step(t.Context(), web)
			inspected += batch.inspected
			attempted += batch.attempted
			if err != nil || batch.inspected == 0 || inspected > len(entries) {
				t.Fatalf("catch-up stopped after %d entries: %+v, %v", inspected, batch, err)
			}
			if batch.wrapped {
				break
			}
		}
		if _, g := web.cfg.Past.Installed(); g != generation || inspected != len(entries) {
			t.Fatalf("inspected %d entries in generation %d", inspected, g)
		}
		t.Logf("inspected %d entries, attempted %d", inspected, attempted)
	}
	// Take the upgrade census with both servers but before the aware CLI
	// starts. All files are fresh on the real clock.
	sweep(t)
	// Session locks alone could mask a census that silently missed the CLI.
	checkOwners := func() {
		t.Helper()
		if len(worker.owners.legacy) != 2 {
			t.Fatalf("census retained %d pre-upgrade runtimes", len(worker.owners.legacy))
		}
		for p, protected := range worker.owners.legacy {
			if p.PID() == owner.PID {
				if len(protected) != 1 || !protected[owner.SessionID] {
					t.Fatalf("unexpected server scope: %v", protected)
				}
			} else if len(protected) != 2 || !protected[legacy.id] || !protected[oldChild.id] {
				t.Fatalf("unexpected pre-upgrade family: %v", protected)
			}
		}
	}
	checkOwners()
	if err := os.Remove(rendezvous.ArtifactPath(run, owner.PID)); err != nil {
		t.Fatal(err)
	}
	release, err := selfupdate.AcquireInstallLockForVerify(ctx, hubLaunchShareBinDir)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := worker.step(t.Context(), web)
	release()
	if err != nil || paused.inspected != 0 {
		t.Fatalf("worker did not pause for install: %+v, %v", paused, err)
	}
	sweep(t)
	checkOwners()
	current := start(awareBinary, aware)
	// Both resumes move the owner's metadata past the search cutoff. Capture
	// both controls against the same set of searchable histories.
	old.inspect(t, idle, false)
	current.inspect(t, idle, false)
	// The hub retains resume mutex channels across sweeps, so they must
	// share one bubble. Both CLIs and the provider stay on real time.
	then := time.Now().Add(2 * time.Hour)
	synctest.Test(t, func(t *testing.T) {
		<-time.After(time.Until(then))
		sweep(t)
		old.busy(t, oldChild)
		current.busy(t, awareChild)
		for _, h := range idle {
			h.compressed(t)
		}
		for _, h := range []*mixedHistory{prior, coordinated} {
			info, err := os.Stat(h.path)
			if err != nil || !os.SameFile(h.info, info) || !bytes.Equal(fileBytes(t, h.path), h.plain) {
				t.Fatalf("live server history changed: %s", h.ref)
			}
		}
		if held, _, err := schema.SessionLivelockHeld(sibling, coordinated.id); err != nil || !held {
			t.Fatalf("coordinated server lost ownership: %v", err)
		}
		select {
		case err := <-exit:
			t.Fatalf("legacy server exited before unrelated histories compressed: %v", err)
		case err := <-coordinatedExit:
			t.Fatalf("coordinated server exited before unrelated histories compressed: %v", err)
		default:
		}
		stop()
		<-exit
		<-coordinatedExit
		old.inspect(t, idle, true)
		current.inspect(t, idle, false)
		old.finish(t)
		sweep(t)
		if len(worker.owners.legacy) != 0 {
			t.Fatal("census retained an exited owner")
		}
		current.busy(t, awareChild)
		prior.compressed(t)
		coordinated.compressed(t)
		legacy.compressed(t)
		oldChild.compressed(t)
		current.finish(t)
		sweep(t)
		aware.compressed(t)
		awareChild.compressed(t)
	})

	// Roll back to the first aware CLI with no worker. A retained reader
	// keeps the archive while the writer restores just its own history.
	worker.close()
	h := idle[0]
	pin, err := os.Open(h.path)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	archive, err := pin.Stat()
	if err != nil {
		t.Fatal(err)
	}
	rollback := start(awareBinary, h)
	if dailyUserCount(rollback.call, h.marker) != 1 {
		t.Fatal("rollback lost or duplicated a prior turn")
	}
	h.info, err = os.Stat(h.path)
	if err != nil || os.SameFile(archive, h.info) {
		t.Fatalf("rollback did not restore the archive: %v", err)
	}
	prompt := "resume-nonce-" + h.id
	h.capture(t, prompt)
	rollback.finish(t)
	if bytes.Count(h.plain, []byte(prompt)) != 1 {
		t.Fatal("rollback did not append exactly one prompt")
	}
	if data, err := io.ReadAll(pin); err != nil || string(data) != h.journal.hash {
		t.Fatalf("rollback changed the pinned archive: %v", err)
	}
	for _, sibling := range []*mixedHistory{idle[1], legacy, oldChild, aware, awareChild, prior, coordinated} {
		if snapshotHubTree(t, sibling.path)["."] != sibling.journal {
			t.Fatalf("rollback changed unrelated archive %s", sibling.ref)
		}
	}
}

func mixedInstalledHub(t *testing.T, root, glob string) *WebServer {
	t.Helper()
	if err := os.Symlink("../share/evener/bin/evener", "bin/evener"); err != nil {
		t.Fatal(err)
	}
	if err := runMain([]string{"--help"}, io.Discard, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	testswap.Swap(t, &buildinfo.Channel, "release")
	testswap.Swap(t, &buildinfo.GitSHA, "abc1234")
	testswap.Swap(t, &buildinfo.GitDirty, "false")
	runDir, err := rendezvous.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := rendezvous.EnsureDir(runDir); err != nil {
		t.Fatal(err)
	}
	locks, err := hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	deletions, err := hubcore.NewDeletionStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return &WebServer{cfg: hubcore.WebConfig{
		HubStateRoot: root, RunDir: runDir, Past: newRebuiltPastIndex(t, glob),
		Roster: hubcore.NewRoster(runDir, &hubcore.StatusProber{}), ResumeLocks: locks, DeletionStore: deletions,
		Spawner: &HubSpawner{EvenerBinary: resolveEvenerBinaryPath("", currentExecutable(), exec.LookPath), RunDir: runDir},
	}}
}

type mixedHistory struct {
	id, marker, ref, path string
	info                  os.FileInfo
	plain                 []byte
	control               map[string]string
	journal               hubTreeEntry
	index                 map[string]hubTreeEntry
}

func (h *mixedHistory) capture(t *testing.T, appendMarker string) {
	t.Helper()
	info, err := os.Stat(h.path)
	if err != nil {
		t.Fatal(err)
	}
	data := fileBytes(t, h.path)
	if appendMarker != "" && (!os.SameFile(h.info, info) || !bytes.HasPrefix(data, h.plain) || !bytes.Contains(data[len(h.plain):], []byte(appendMarker))) {
		t.Fatalf("lost append to %s", h.ref)
	}
	h.info, h.plain = info, data
}

const mixedArchiveMagic = "\x50\x2a\x4d\x18"

func (h *mixedHistory) compressed(t *testing.T) {
	t.Helper()
	info, err := os.Stat(h.path)
	if err != nil || os.SameFile(h.info, info) || info.Size() >= h.info.Size() || !bytes.HasPrefix(fileBytes(t, h.path), []byte(mixedArchiveMagic)) {
		t.Fatalf("no compressed replacement for %s: %v", h.ref, err)
	}
	reader, err := transcript.OpenHistory(h.path)
	if err != nil {
		t.Fatal(err)
	}
	logical, err := io.ReadAll(reader)
	if closeErr := reader.Close(); err != nil || closeErr != nil || !bytes.Equal(logical, h.plain) {
		t.Fatalf("logical bytes changed for %s: %v, %v", h.ref, err, closeErr)
	}
	h.journal = snapshotHubTree(t, h.path)["."]
	t.Logf("%s: %d -> %d bytes", h.ref, h.info.Size(), info.Size())
}

type mixedCLI struct {
	call    *fakellm.Call
	next    func() *fakellm.Call
	wait    func()
	history *mixedHistory
	state   string
}

func (c *mixedCLI) live(t *testing.T) {
	t.Helper()
	select {
	case <-c.call.Cancelled():
		t.Fatalf("cancelled provider request for %s", c.history.ref)
	default:
	}
	if held, exists, err := schema.SessionLivelockHeld(c.state, c.history.id); err != nil || !exists || !held {
		t.Fatalf("missing session owner for %s: %v", c.history.ref, err)
	}
}

func (c *mixedCLI) busy(t *testing.T, child *mixedHistory) {
	t.Helper()
	c.live(t)
	for _, h := range []*mixedHistory{c.history, child} {
		info, err := os.Stat(h.path)
		if err != nil || !os.SameFile(info, h.info) || !bytes.HasPrefix(fileBytes(t, h.path), h.plain) || h == child && info.Size() != h.info.Size() {
			t.Fatalf("busy family changed at %s: %v", h.ref, err)
		}
	}
}

func (c *mixedCLI) finish(t *testing.T) {
	t.Helper()
	marker := "commit-nonce-" + c.history.id
	c.call.RespondToolCall("communicate", communicateArgs(marker))
	c.wait()
	c.history.capture(t, marker)
}

func (c *mixedCLI) inspect(t *testing.T, idle []*mixedHistory, legacyAfterReplacement bool) {
	t.Helper()
	// Each search spans both projects. Pin both indexes before the first
	// read; only the worker may replace the history, never its index.
	for _, h := range idle {
		if h.index == nil {
			h.journal = snapshotHubTree(t, h.path)["."]
			h.index = snapshotHubTree(t, transcriptindex.DirFor(h.path))
			if _, ok := h.index["CURRENT"]; !ok {
				t.Fatalf("missing index for %s", h.ref)
			}
		}
	}
	for _, h := range idle {
		plain := h.control == nil
		if plain {
			h.control = make(map[string]string)
		}
		issue := func(name, format string, args map[string]any) {
			t.Helper()
			args["intent"] = "Checking a past session"
			id := c.call.ToolCallID()
			c.call.RespondToolCall(name, args)
			c.call = c.next()
			requireReceiptTool(t, c.call, id)
			result := receiptToolResults(t, c.history.path)[id]
			text, ok := result.Content.(string)
			if result.Name != name || result.PrevalOnly || !ok || text == "" || strings.Contains(text, mixedArchiveMagic) {
				t.Fatalf("bad %s receipt for %s: %.200v", format, h.ref, result.Content)
			}
			hit := strings.Contains(text, h.marker) && strings.Contains(text, h.id)
			t.Logf("%s %s error=%t hit=%t", h.ref, format, result.IsError, hit)
			if legacyAfterReplacement && (result.IsError || format == "search" && !hit) {
				if strings.Contains(text, h.marker) || strings.Contains(text, "proj:") || strings.Contains(text, "local:") {
					t.Fatalf("unexpected legacy %s output: %.200s", format, text)
				}
				return
			}
			if result.IsError || !hit {
				t.Fatalf("missing %s result for %s: %.200s", format, h.ref, text)
			}
			if format != "search" {
				var envelope struct{ Format, Content string }
				if err := json.NewDecoder(strings.NewReader(text)).Decode(&envelope); err != nil || envelope.Format != format || !strings.Contains(envelope.Content, h.marker) {
					t.Fatalf("invalid %s envelope: %v %.200s", format, err, text)
				}
				text = envelope.Content
				if format == "jsonl" {
					lines := bytes.SplitAfter(h.plain, []byte("\n"))
					if len(lines) != 4 || text != string(lines[0])+string(lines[2]) {
						t.Fatalf("wrong header or second raw record for %s", h.ref)
					}
				}
			}
			if plain {
				h.control[format] = text
			} else if h.control[format] != text {
				t.Fatalf("%s result differs from plain control for %s: %.1600q != %.1600q", format, h.ref, text, h.control[format])
			}
		}
		issue("read_transcript", "markdown", map[string]any{"transcript_ref": h.ref, "format": "markdown", "range": "2-2"})
		issue("read_transcript", "jsonl", map[string]any{"transcript_ref": h.id, "format": "jsonl", "range": "2-2"})
		// Live tool receipts contain the same marker. Only the untouched past sessions predate the cutoff.
		search := map[string]any{"scope": "all_projects", "query": h.marker, "updated_before": "2020-01-01T00:00:00Z"}
		if strings.HasPrefix(h.journal.hash, mixedArchiveMagic) {
			// Spell out the default so the repeat-call notice does not alter the result.
			search["limit"] = 10
		}
		issue("find_session_transcripts", "search", search)
	}
	for _, h := range idle {
		if snapshotHubTree(t, h.path)["."] != h.journal || !maps.Equal(snapshotHubTree(t, transcriptindex.DirFor(h.path)), h.index) {
			t.Fatalf("inspection changed %s or its index", h.ref)
		}
	}
}
