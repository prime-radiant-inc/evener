package sandbox

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/identifier"
)

var updateSeatbeltGolden = flag.Bool("update-seatbelt-golden", false, "regenerate agent/sandbox/testdata/seatbelt/*.sbpl")

// seatbeltHost is a darwin host with sandbox-exec present, anchored at a fixed
// fake home so masked-path params are deterministic across runs.
func seatbeltHost() HostFacts {
	return HostFacts{OS: "darwin", Home: "/Users/tester", SandboxExecPath: "/usr/bin/sandbox-exec"}
}

// seatbeltResolve materializes a git workspace of the given kind and resolves a
// seatbelt-backend policy for it.
func seatbeltResolve(t *testing.T, mode Mode, netOn bool, ws WorkspaceKind) (ResolvedPolicy, string) {
	t.Helper()
	cwd := materializeWorkspace(t, ws)
	net := netOn
	rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, seatbeltHost(), cwd)
	if err != nil {
		t.Fatalf("Resolve(%v, net=%v): %v", mode, netOn, err)
	}
	if rp.Backend != BackendSeatbelt {
		t.Fatalf("expected seatbelt backend, got %v", rp.Backend)
	}
	return rp, cwd
}

// paramFor returns the DirParam with the given key, or false.
func paramFor(params []DirParam, key string) (DirParam, bool) {
	for _, p := range params {
		if p.Key == key {
			return p, true
		}
	}
	return DirParam{}, false
}

// paramKeyForPath returns the key whose param path equals path, or "".
func paramKeyForPath(params []DirParam, path string) string {
	for _, p := range params {
		if p.Path == path {
			return p.Key
		}
	}
	return ""
}

// --- Task 1: envelope, params-not-interpolated, argv assembly ---------------

func TestSeatbeltEnvelope(t *testing.T) {
	t.Parallel()
	const root = "/work/tree"
	rp := ResolvedPolicy{
		Mode:    ModeWorkspaceWrite,
		Network: false,
		Spawned: AccessScope{Read: ReadAnywhere, WriteRoots: []string{root}},
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{}, identityCanon)

	if !strings.HasPrefix(strings.TrimSpace(text), "(version 1)") {
		t.Errorf("policy must start with the embedded base (version 1):\n%s", text[:min(len(text), 120)])
	}
	if !strings.Contains(text, "(deny default)") {
		t.Errorf("policy must embed the deny-default base")
	}
	// The writable root reaches the policy ONLY as a param reference, never as text.
	if strings.Contains(text, root) {
		t.Errorf("root path %q must not appear in the policy text (param-only):\n%s", root, text)
	}
	if !strings.Contains(text, `(param "WRITABLE_ROOT_0")`) {
		t.Errorf("policy must reference the writable root via (param \"WRITABLE_ROOT_0\")")
	}
	p, ok := paramFor(params, "WRITABLE_ROOT_0")
	if !ok || p.Path != root {
		t.Errorf("WRITABLE_ROOT_0 param = %+v, want path %q", p, root)
	}
	// net=off is the ABSENCE of a network allow.
	if strings.Contains(text, "network-outbound") {
		t.Errorf("net=off must emit no network allow:\n%s", text)
	}
}

func TestParamKeys(t *testing.T) {
	t.Parallel()
	// Keys must be composed only of an alphabet that is safe to double-quote
	// without escaping (the injection defense relies on keys never carrying path
	// text). Exercise the most key-dense mode.
	rp, _ := seatbeltResolve(t, ModeRestricted, true, MainCheckout)
	_, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/session-tmp"}, identityCanon)
	if len(params) == 0 {
		t.Fatal("expected params")
	}
	const allowed = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_"
	seen := map[string]bool{}
	for _, p := range params {
		for _, r := range p.Key {
			if !strings.ContainsRune(allowed, r) {
				t.Errorf("param key %q contains a non-safe rune %q", p.Key, r)
			}
		}
		if seen[p.Key] {
			t.Errorf("duplicate param key %q", p.Key)
		}
		seen[p.Key] = true
	}
}

func TestSeatbeltArgs(t *testing.T) {
	t.Parallel()
	params := []DirParam{{Key: "WRITABLE_ROOT_0", Path: "/work"}, {Key: "READABLE_ROOT_0", Path: "/"}}
	got := seatbeltArgs("/usr/bin/sandbox-exec", "(version 1)\n(deny default)", params, []string{"/bin/echo", "hi"})
	want := []string{
		"/usr/bin/sandbox-exec", "-p", "(version 1)\n(deny default)",
		"-DWRITABLE_ROOT_0=/work", "-DREADABLE_ROOT_0=/",
		"--", "/bin/echo", "hi",
	}
	if !slices.Equal(got, want) {
		t.Errorf("seatbeltArgs =\n%v\nwant\n%v", got, want)
	}
	// The command after "--" is the original argv, unmodified.
	sep := slices.Index(got, "--")
	if sep < 0 || !slices.Equal(got[sep+1:], []string{"/bin/echo", "hi"}) {
		t.Errorf("command after -- must be the original argv: %v", got)
	}
}

// --- Task 2: golden snapshots per (mode × net) -----------------------------

func TestSeatbeltGolden(t *testing.T) {
	// The worktree-config deny anchors by the root spelling's component count
	// — path-derived, therefore machine-dependent. The golden asserts the
	// host-independent structure, so normalize the repetition run on both sides
	// before comparing; the unit tests verify the emitted count against real
	// paths. The run is matched as LITERAL text (QuoteMeta): the policy text
	// carries the regex source itself, whose internal "/" defeats a wildcard
	// character class. A drift inside the group body still shows up (the
	// normalization pattern then matches nothing and the literal text compares).
	goldenRepeatRun := regexp.MustCompile(`(?:` + regexp.QuoteMeta("(/[^/]+)") + `){2,}`)
	// The pin rule names every directory above the workspace, so its length
	// depends on where the temp dir is.
	goldenPins := regexp.MustCompile(`(?: \(literal \(param "PINNED_\d+(?:_ALIAS)?"\)\))+`)
	normalizeGolden := func(s string) string {
		s = goldenPins.ReplaceAllString(s, " {PINNED}")
		return goldenRepeatRun.ReplaceAllString(s, "(/[^/]+){N}")
	}
	cases := []struct {
		name string
		mode Mode
		net  bool
	}{
		{"read-only_net-off", ModeReadOnly, false},
		{"read-only_net-on", ModeReadOnly, true},
		{"workspace-write_net-off", ModeWorkspaceWrite, false},
		{"workspace-write_net-on", ModeWorkspaceWrite, true},
		{"restricted_net-off", ModeRestricted, false},
		{"restricted_net-on", ModeRestricted, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rp, _ := seatbeltResolve(t, tc.mode, tc.net, MainCheckout)
			// Fixed sessionTmp + identity canonicalizer -> host-independent text
			// (paths ride in params, which are not part of the golden text).
			text, _ := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
			golden := filepath.Join("testdata", "seatbelt", tc.name+".sbpl")

			if *updateSeatbeltGolden {
				if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, []byte(text), 0o644); err != nil { //nolint:gosec // golden fixture
					t.Fatal(err)
				}
				return
			}

			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read golden (run: go test ./agent/sandbox -run TestSeatbeltGolden -update-seatbelt-golden): %v", err)
			}
			if got, exp := normalizeGolden(text), normalizeGolden(string(want)); got != exp {
				t.Errorf("policy text drift for %s (rerun with -update-seatbelt-golden if intended)\n%s", tc.name, firstDiff(exp, got))
			}
		})
	}
}

// TestSeatbeltPlatformDefaultsGating pins that the macOS system read-roots are
// appended ONLY for restricted (worktree-only reads), never for the full-disk
// read modes, and the network block ONLY when egress is on.
func TestSeatbeltPlatformDefaultsGating(t *testing.T) {
	t.Parallel()
	marker := "; Evener Seatbelt platform defaults"
	for _, tc := range []struct {
		mode         Mode
		net          bool
		wantDefaults bool
	}{
		{ModeReadOnly, true, false},
		{ModeWorkspaceWrite, true, false},
		{ModeRestricted, true, true},
		{ModeRestricted, false, true},
	} {
		rp, _ := seatbeltResolve(t, tc.mode, tc.net, MainCheckout)
		text, _ := SeatbeltPolicy(rp, SessionDirs{Scratch: "/tmp/s"}, identityCanon)
		if got := strings.Contains(text, marker); got != tc.wantDefaults {
			t.Errorf("%v net=%v: platform-defaults present=%v, want %v", tc.mode, tc.net, got, tc.wantDefaults)
		}
		wantNet := tc.net
		// Restricted mode is the one mode that narrows outbound: it emits
		// the closed TCP/UDP + mDNSResponder block instead of the bare allow.
		wantBare := wantNet && tc.mode != ModeRestricted
		if got := slices.Contains(strings.Split(text, "\n"), "(allow network-outbound)"); got != wantBare {
			t.Errorf("%v net=%v: blanket network-outbound allow present=%v, want %v", tc.mode, tc.net, got, wantBare)
		}
		wantNarrowed := wantNet && tc.mode == ModeRestricted
		if got := strings.Contains(text, "(allow network-outbound\n  (remote tcp)"); got != wantNarrowed {
			t.Errorf("%v net=%v: narrowed network-outbound allow present=%v, want %v", tc.mode, tc.net, got, wantNarrowed)
		}
	}
}

// TestSeatbeltNetworkRestrictedNarrowsOutbound pins the closed outbound set:
// restricted mode with egress on must not emit the blanket
// (allow network-outbound) that reaches every AF_UNIX socket on the host (tmux,
// ssh-agent). It permits TCP/UDP, the mDNSResponder resolver socket, and one
// unix-socket grant per granted read root. Read-only and workspace-write keep
// the blanket allow byte-for-byte (the permissive-with-warnings posture).
func TestSeatbeltNetworkRestrictedNarrowsOutbound(t *testing.T) {
	t.Parallel()
	const (
		narrowed = "(allow network-outbound\n  (remote tcp)\n  (remote udp)\n  (literal \"/private/var/run/mDNSResponder\"))"
		bare     = "(allow network-outbound)\n(allow network-inbound)\n"
		unixLine = "(allow network-outbound (remote unix-socket "
	)

	rp, _ := seatbeltResolve(t, ModeRestricted, true, MainCheckout)
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)

	if !strings.Contains(text, narrowed) {
		t.Errorf("restricted net=on must emit the narrowed outbound block:\nwant:\n%s\ngot:\n%s", narrowed, text)
	}
	if strings.Contains(text, bare) {
		t.Errorf("restricted net=on must not emit the blanket outbound allow:\n%s", text)
	}

	var readRoots []string
	for _, p := range params {
		if strings.HasPrefix(p.Key, "READABLE_ROOT_") {
			readRoots = append(readRoots, p.Key)
		}
	}
	if len(readRoots) == 0 {
		t.Fatal("restricted policy defines no readable roots, so the unix-socket grant would be vacuous")
	}
	for _, key := range readRoots {
		want := unixLine + subpathParam(key) + "))"
		if !slices.Contains(strings.Split(text, "\n"), want) {
			t.Errorf("restricted net=on must grant unix sockets under %s; missing exact line %q", key, want)
		}
	}
	if got := strings.Count(text, "(allow network-outbound (remote unix-socket"); got != len(readRoots) {
		t.Errorf("restricted net=on emits %d (allow network-outbound (remote unix-socket)) lines, want one per readable root (%d):\n%s", got, len(readRoots), text)
	}
	// A unix-socket grant is a subpath of the read root, so a socket under a
	// masked path must be denied outbound as well (a gpg-agent socket in
	// ~/.gnupg when the worktree is the home directory).
	var masked []string
	for _, p := range params {
		if strings.HasPrefix(p.Key, "MASKED_") {
			masked = append(masked, p.Key)
		}
	}
	if len(masked) == 0 {
		t.Fatal("restricted policy defines no masked paths, so the mask deny would be vacuous")
	}
	for _, key := range masked {
		want := "(deny network-outbound (remote unix-socket (literal (param " + quoteParam(key) + "))) (remote unix-socket (subpath (param " + quoteParam(key) + "))))"
		if !slices.Contains(strings.Split(text, "\n"), want) {
			t.Errorf("restricted net=on must deny outbound to masked path %s; missing exact line %q", key, want)
		}
	}

	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite} {
		rp, _ := seatbeltResolve(t, mode, true, MainCheckout)
		text, _ := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
		if !strings.Contains(text, bare) {
			t.Errorf("%v net=on must keep the blanket outbound allow:\n%s", mode, text)
		}
		for _, unwanted := range []string{"remote tcp", "remote unix-socket"} {
			if strings.Contains(text, unwanted) {
				t.Errorf("%v net=on must keep its permissive outbound policy; found %q", mode, unwanted)
			}
		}
	}
}

// TestSeatbeltReadOnlyNoPersistentWrite pins the read-only contract: the only
// writable root is the session tmp — no worktree write allow.
func TestSeatbeltReadOnlyNoPersistentWrite(t *testing.T) {
	t.Parallel()
	rp, cwd := seatbeltResolve(t, ModeReadOnly, true, MainCheckout)
	_, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)

	if k := paramKeyForPath(params, "/evener-session-tmp"); !strings.HasPrefix(k, "WRITABLE_ROOT_") {
		t.Errorf("read-only must grant the session tmp as the writable root; params: %+v", params)
	}
	// No writable root covers the worktree.
	for _, p := range params {
		if strings.HasPrefix(p.Key, "WRITABLE_ROOT_") && (p.Path == cwd || identifier.PathUnder(cwd, p.Path)) {
			t.Errorf("read-only must not grant a worktree-covering write root, got %q=%q", p.Key, p.Path)
		}
	}
}

// --- Task 3: git-metadata protection, linked worktree, canonicalization ----

func TestSeatbeltGitProtection(t *testing.T) {
	t.Parallel()
	rp, cwd := seatbeltResolve(t, ModeWorkspaceWrite, true, MainCheckout)
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)

	// The worktree is the first writable root.
	wt, ok := paramFor(params, "WRITABLE_ROOT_0")
	if !ok || wt.Path != cwd {
		t.Fatalf("WRITABLE_ROOT_0 = %+v, want worktree %q", wt, cwd)
	}

	// Every protected config/hook surface is denied for WRITE authoritatively (as
	// a PROTECTED_n param), as BOTH a literal (deny first-time creation) and a
	// subpath, in a trailing (deny file-write* ...) that overrides every allow.
	// Per-worktree config surfaces are the exception: they are denied by the
	// scoped WORKTREE_CONFIG_ rule instead (see TestSeatbeltWorktreeConfigDenyScales).
	for _, protected := range rp.Git.ProtectedPaths {
		if _, ok := worktreeConfigSurface(protected); ok {
			continue
		}
		key := paramKeyForPath(params, protected)
		if key == "" || !strings.HasPrefix(key, "PROTECTED_") {
			t.Errorf("protected surface %q has no PROTECTED_ deny param (key %q)", protected, key)
			continue
		}
		want := "(deny file-write* (literal (param " + `"` + key + `"` + ")) (subpath (param " + `"` + key + `"` + ")))"
		if !strings.Contains(text, want) {
			t.Errorf("protected %q (%s) missing authoritative write-deny %q", protected, key, want)
		}
	}

	// The git dir and the worktree keep their place; the rule names only the
	// paths themselves.
	_, pins, _ := strings.Cut(text, "(deny file-write-unlink")
	pins, _, _ = strings.Cut(pins, "\n")
	if strings.Contains(pins, "subpath") {
		t.Errorf("pin rule reaches beneath the pinned paths: %s", pins)
	}
	for _, pinned := range []string{filepath.Join(cwd, ".git"), cwd} {
		if !unlinkDenied(text, params, pinned) {
			t.Errorf("%q can be renamed or removed", pinned)
		}
	}

	// .git/objects stays writable: it is a write root and is NOT denied.
	objects := filepath.Join(cwd, ".git", "objects")
	for _, p := range params {
		if p.Path == objects && (strings.HasPrefix(p.Key, "PROTECTED_") || strings.HasPrefix(p.Key, "MASKED_")) {
			t.Errorf(".git/objects must remain writable, but is a deny param %q", p.Key)
		}
	}

	// Secrets are denied for read AND write (a MASKED_ param), not merely a
	// write-only protection.
	secret := filepath.Join(seatbeltHost().Home, ".ssh")
	key := paramKeyForPath(params, secret)
	if key == "" || !strings.HasPrefix(key, "MASKED_") {
		t.Fatalf("secret %q must be a MASKED_ deny param; got key %q", secret, key)
	}
	if !strings.Contains(text, "(deny file-read* file-write* (literal (param "+`"`+key+`"`+")) (subpath (param "+`"`+key+`"`+")))") {
		t.Errorf("secret %q (%s) missing authoritative read+write deny", secret, key)
	}
}

// TestSeatbeltFirmlinkAliasDenies pins the firmlink-alias masked-path defense.
// macOS firmlinks give a data-volume file a SECOND real spelling that
// filepath.EvalSymlinks does NOT collapse: $HOME/.ssh is also reachable as
// /System/Volumes/Data$HOME/.ssh. Under the read-only / workspace-write "/" read
// grant, a deny emitted for only the /Users spelling lets `cat
// /System/Volumes/Data/Users/x/.ssh/id_rsa` slip through and leak the secret.
// Every masked path and protected git surface must be denied for BOTH spellings.
func TestSeatbeltFirmlinkAliasDenies(t *testing.T) {
	t.Parallel()
	rp, _ := seatbeltResolve(t, ModeWorkspaceWrite, true, MainCheckout)
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)

	// A masked secret is denied for read+write under BOTH spellings.
	secret := filepath.Join(seatbeltHost().Home, ".ssh") // /Users/tester/.ssh
	assertDeniedBothSpellings(t, text, params, secret, "MASKED_", "(deny file-read* file-write* ")

	// A protected git surface is write-denied under BOTH spellings.
	if len(rp.Git.ProtectedPaths) == 0 {
		t.Fatal("expected protected git paths for a main checkout")
	}
	assertDeniedBothSpellings(t, text, params, rp.Git.ProtectedPaths[0], "PROTECTED_", "(deny file-write* ")
}

// materializeWorktreeHub creates a main checkout carrying n linked worktrees and
// returns the hub path plus the worktree working-dir paths. The worktrees put
// config/config.worktree surfaces under .git/worktrees/<id> that the policy must
// protect.
func materializeWorktreeHub(t *testing.T, n int) (hub string, worktrees []string) {
	t.Helper()
	return materializeWorktreeHubIn(t, n, t.TempDir())
}

// materializeWorktreeHubIn creates the main checkout under base (which the
// caller ensures exists) so a test can force a specific ancestor layout — such
// as a directory segment named "config" — around the worktrees root.
func materializeWorktreeHubIn(t *testing.T, n int, base string) (hub string, worktrees []string) {
	t.Helper()
	// Create the repo directory BEFORE canonicalizing: resolving a
	// not-yet-existing path keeps its unresolved spelling, so a fixture under
	// a symlinked temp root (macOS /var/folders, /tmp -> /private/tmp) would
	// disagree with Resolve's canonical view of the created repo and every
	// policy-param lookup in the tests would miss it.
	hub = filepath.Join(base, "repo")
	if err := os.MkdirAll(hub, 0o755); err != nil {
		t.Fatal(err)
	}
	hub = identifier.ResolveClean(hub)
	newRepository(t, hub)
	for i := range n {
		wt := hub + "-wt-" + strconv.Itoa(i)
		newWorktree(t, hub, wt)
		worktrees = append(worktrees, wt)
	}
	return hub, worktrees
}

// scopedDenyTail extracts the regex tail of the root-scoped worktree-config
// deny rule emitted for the given root spelling path.
func scopedDenyTail(t *testing.T, text string, params []DirParam, root string) string {
	t.Helper()
	key := paramKeyForPath(params, root)
	if key == "" {
		t.Errorf("worktrees root %q has no deny param", root)
		return ""
	}
	re := regexp.MustCompile(`\(deny file-write\* \(require-all \(subpath \(param "` + regexp.QuoteMeta(key) + `"\)\) \(regex #"([^"]*)"\)\)\)`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		t.Errorf("worktrees root %q (param %q) has no require-all regex deny rule", root, key)
		return ""
	}
	return m[1]
}

// TestSeatbeltWorktreeConfigDenyScales pins the compacted denial of per-worktree
// git config surfaces. Protecting every linked worktree's config/config.worktree
// must not scale the policy with the worktree count: all worktree-shaped
// protected surfaces under one worktrees root collapse into a bounded set of
// require-all (subpath root) (regex ...) denials in both firmlink spellings,
// whose regexes match exactly the enumerated surfaces, while every other
// protected surface keeps its per-path PROTECTED_ literal deny.
func TestSeatbeltWorktreeConfigDenyScales(t *testing.T) {
	t.Parallel()

	type fixture struct {
		hub    string
		rp     ResolvedPolicy
		text   string
		params []DirParam
	}
	resolve := func(n int) fixture {
		t.Helper()
		hub, _ := materializeWorktreeHub(t, n)
		net := true
		rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, seatbeltHost(), hub)
		if err != nil {
			t.Fatalf("Resolve(workspace-write, n=%d): %v", n, err)
		}
		text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
		return fixture{hub: hub, rp: rp, text: text, params: params}
	}

	small, large := resolve(2), resolve(9)

	// Sanity: the fixtures really enumerate per-worktree config surfaces.
	worktreeSurfaces := func(f fixture) []string {
		var out []string
		for _, p := range f.rp.Git.ProtectedPaths {
			if _, ok := worktreeConfigSurface(p); ok {
				out = append(out, p)
			}
		}
		return out
	}
	if got, want := len(worktreeSurfaces(small)), 4; got != want {
		t.Fatalf("small fixture: got %d worktree config surfaces, want %d", got, want)
	}
	if got, want := len(worktreeSurfaces(large)), 18; got != want {
		t.Fatalf("large fixture: got %d worktree config surfaces, want %d", got, want)
	}

	// Every worktree-shaped surface is covered by a root-scoped regex deny in
	// both firmlink spellings, and carries no per-path PROTECTED_ param. The
	// synthetic surfaces pin that the rule is root-scoped, not id-enumerated:
	// worktrees created after Resolve are denied too.
	for _, f := range []fixture{small, large} {
		synthetic := []string{
			filepath.Join(f.hub, ".git", "worktrees", "wt-later", "config"),
			filepath.Join(f.hub, ".git", "worktrees", "wt-later", "config.worktree"),
		}
		for _, p := range append(worktreeSurfaces(f), synthetic...) {
			if key := paramKeyForPath(f.params, p); key != "" {
				t.Errorf("worktree config surface %q still has per-path deny param %q; compaction regressed", p, key)
				continue
			}
			root, _ := worktreeConfigSurface(p)
			for _, spelling := range []string{root, firmlinkAlias(root)} {
				tail := scopedDenyTail(t, f.text, f.params, spelling)
				if tail == "" {
					continue
				}
				compiled, err := regexp.Compile(tail)
				if err != nil {
					t.Errorf("worktree-config deny regex %q does not compile: %v", tail, err)
					continue
				}
				// The anchored tail is spelling-specific (its component count
				// comes from the root spelling), so pair it with the surface's
				// matching spelling.
				surface := p
				if spelling != root {
					surface = firmlinkAlias(p)
				}
				if !compiled.MatchString(surface) {
					t.Errorf("worktree-config deny regex %q does not match protected surface %q", tail, surface)
				}
			}
		}
		// The anchored rule covers the config leaf and its descendants, and
		// nothing else under the root: the old per-path denies never covered a
		// nested non-leaf config name, so pin both directions.
		root := filepath.Join(f.hub, ".git", "worktrees")
		if tail := scopedDenyTail(t, f.text, f.params, root); tail != "" {
			if compiled, err := regexp.Compile(tail); err != nil {
				t.Errorf("worktree-config deny regex %q does not compile: %v", tail, err)
			} else {
				if !compiled.MatchString(filepath.Join(root, "wt-later", "config", "inner")) {
					t.Errorf("worktree-config deny regex %q does not match the config-leaf descendant", tail)
				}
				if compiled.MatchString(filepath.Join(root, "wt-later", "deep", "config")) {
					t.Errorf("worktree-config deny regex %q over-matches a nested non-leaf config path", tail)
				}
			}
		}
		// The enumerator and the recognizer must agree: a per-worktree leaf added
		// to gitDirProtectedSurfaces without updating worktreeConfigSurface would
		// silently fall back to per-path O(N) denies on worktree-heavy repos.
		for _, p := range gitDirProtectedSurfaces(filepath.Join(f.hub, ".git")) {
			if _, ok := worktreeConfigSurface(p); !ok && filepath.Base(filepath.Dir(filepath.Dir(p))) == "worktrees" {
				t.Errorf("enumerator produced worktree-shaped surface %q that the compaction does not recognize", p)
			}
		}
	}

	// O(1) in the worktree count: the scoped-rule and param counts for this
	// subset are identical whether the hub carries 2 or 9 worktrees.
	countScoped := func(f fixture) int {
		return len(regexp.MustCompile(`\(deny file-write\* \(require-all \(subpath \(param "[^"]*"\)\) \(regex #"[^"]*"\)\)\)`).FindAllString(f.text, -1))
	}
	countParams := func(f fixture, prefix string) int {
		n := 0
		for _, p := range f.params {
			if strings.HasPrefix(p.Key, prefix) {
				n++
			}
		}
		return n
	}
	if got, want := countScoped(large), countScoped(small); got != want {
		t.Errorf("scoped regex denials scale with worktree count: small=%d large=%d", want, got)
	}
	if got, want := countParams(large, "PROTECTED_"), countParams(small, "PROTECTED_"); got != want {
		t.Errorf("PROTECTED_ params scale with worktree count: small=%d large=%d", want, got)
	}
	if got, want := countParams(large, "PINNED_"), countParams(small, "PINNED_"); got != want {
		t.Errorf("PINNED_ params scale with worktree count: small=%d large=%d", want, got)
	}
	// The policy text names params, never paths, so it is the same size whatever
	// the fixtures are called.
	if got, want := len(large.text), len(small.text); got != want {
		t.Errorf("policy text scales with worktree count: small=%d large=%d bytes", want, got)
	}
	if got, want := len(large.params), len(small.params); got != want {
		t.Errorf("policy params scale with worktree count: small=%d large=%d", want, got)
	}

	// Non-worktree protected surfaces keep per-path PROTECTED_ literal denies.
	for _, p := range small.rp.Git.ProtectedPaths {
		if _, ok := worktreeConfigSurface(p); ok {
			continue
		}
		key := paramKeyForPath(small.params, p)
		if key == "" || !strings.HasPrefix(key, "PROTECTED_") {
			t.Errorf("protected surface %q lost its PROTECTED_ deny param (key %q)", p, key)
			continue
		}
		if want := "(deny file-write* " + literalAndSubpath(key) + ")"; !strings.Contains(small.text, want) {
			t.Errorf("protected surface %q (%s) missing authoritative write-deny", p, key)
		}
	}
}

// TestSeatbeltWorktreeConfigDenyAncestorSegments pins the component-count
// anchoring of the worktree-config deny: an ancestor directory segment named
// "config" must not over-match per-worktree metadata writes through the
// path-free suffix, while the config leaf and its descendants stay denied.
// Seatbelt matches the regex as a search over the full resolved path, so an
// unanchored tail would match every path under a checkout whose directory (or
// any parent) is named "config" — breaking git's own index writes there.
func TestSeatbeltWorktreeConfigDenyAncestorSegments(t *testing.T) {
	t.Parallel()
	base := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	hub, _ := materializeWorktreeHubIn(t, 1, base)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, seatbeltHost(), hub)
	if err != nil {
		t.Fatalf("Resolve(workspace-write): %v", err)
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
	root := filepath.Join(hub, ".git", "worktrees")
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		t.Fatalf("reading %s: %v (entries=%d)", root, err, len(entries))
	}
	id := entries[0].Name()
	tail := scopedDenyTail(t, text, params, root)
	if tail == "" {
		return
	}
	compiled, err := regexp.Compile(tail)
	if err != nil {
		t.Fatalf("worktree-config deny regex %q does not compile: %v", tail, err)
	}
	for _, m := range []struct {
		path string
		want bool
	}{
		{filepath.Join(root, id, "config"), true},
		{filepath.Join(root, id, "config.worktree"), true},
		{filepath.Join(root, id, "config", "inner"), true},
		{filepath.Join(root, id, "index.lock"), false},
		{filepath.Join(root, id, "HEAD"), false},
		{filepath.Join(root, id, "refs", "config"), false},
	} {
		if got := compiled.MatchString(m.path); got != m.want {
			t.Errorf("tail %q match for %q = %v, want %v", tail, m.path, got, m.want)
		}
	}
}

// TestSeatbeltWorktreeConfigDenySymlinkEscape pins that a grouped worktree
// config surface which is a symlink keeps a per-path deny on its resolved
// target whenever the scoped rule cannot cover that target — whether the
// target lies outside the worktrees root or is a differently named file
// inside it. Git reads a symlinked config.worktree as worktree configuration
// wherever it points, so an uncovered target is a persistence vector.
func TestSeatbeltWorktreeConfigDenySymlinkEscape(t *testing.T) {
	t.Parallel()
	hub, _ := materializeWorktreeHub(t, 2)
	admin := filepath.Join(hub, ".git", "worktrees")
	entries, err := os.ReadDir(admin)
	if err != nil || len(entries) < 2 {
		t.Fatalf("reading %s: %v (entries=%d)", admin, err, len(entries))
	}
	// Scenario 1: the target is inside the checkout but outside the worktrees
	// root. Scenario 2: the target is inside the worktrees root but is not a
	// config-leaf-shaped path, so the scoped rule cannot cover it.
	outsideTarget := identifier.ResolveClean(filepath.Join(hub, "planted-target"))
	if err := os.WriteFile(outsideTarget, []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	insideTarget := filepath.Join(admin, entries[0].Name(), "evil-config")
	if err := os.WriteFile(insideTarget, []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkOutside := filepath.Join(admin, entries[0].Name(), "config.worktree")
	linkInside := filepath.Join(admin, entries[1].Name(), "config.worktree")
	if err := os.Symlink(outsideTarget, linkOutside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(insideTarget, linkInside); err != nil {
		t.Fatal(err)
	}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, seatbeltHost(), hub)
	if err != nil {
		t.Fatalf("Resolve(workspace-write): %v", err)
	}
	// The injected canonicalizer resolves the planted symlinks exactly as the
	// darwin backend's longest-prefix canonicalizer does on a real host.
	canon := func(p string) string {
		if p == linkOutside {
			return outsideTarget
		}
		if p == linkInside {
			return insideTarget
		}
		return p
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, canon)
	for _, target := range []string{outsideTarget, insideTarget} {
		for _, spelling := range []string{target, firmlinkAlias(target)} {
			key := paramKeyForPath(params, spelling)
			if key == "" || !strings.HasPrefix(key, "PROTECTED_") {
				t.Errorf("symlinked config target %q has no per-path deny param (key %q)", spelling, key)
				continue
			}
			if want := "(deny file-write* " + literalAndSubpath(key) + ")"; !strings.Contains(text, want) {
				t.Errorf("symlinked config target %q (%s) missing authoritative write-deny", spelling, key)
			}
		}
	}
}

// TestSeatbeltWorktreeConfigDenySeedsFirstWorktree pins that the scoped rule
// is seeded from the common git dir's worktrees root even when the checkout
// had no linked worktrees at Resolve time: the first worktree created during
// the session must have its config surfaces denied from session start, while
// its other metadata stays writable.
func TestSeatbeltWorktreeConfigDenySeedsFirstWorktree(t *testing.T) {
	t.Parallel()
	hub, _ := materializeWorktreeHubIn(t, 0, t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, seatbeltHost(), hub)
	if err != nil {
		t.Fatalf("Resolve(workspace-write): %v", err)
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
	root := filepath.Join(hub, ".git", "worktrees")
	tail := scopedDenyTail(t, text, params, root)
	if tail == "" {
		return
	}
	compiled, err := regexp.Compile(tail)
	if err != nil {
		t.Fatalf("worktree-config deny regex %q does not compile: %v", tail, err)
	}
	if !compiled.MatchString(filepath.Join(root, "first-wt", "config")) {
		t.Errorf("seeded rule does not deny the first worktree's config")
	}
	if !compiled.MatchString(filepath.Join(root, "first-wt", "config.worktree")) {
		t.Errorf("seeded rule does not deny the first worktree's config.worktree")
	}
	if compiled.MatchString(filepath.Join(root, "first-wt", "index")) {
		t.Errorf("seeded rule over-matches the first worktree's index")
	}
}

// assertDeniedBothSpellings asserts base and its /System/Volumes/Data firmlink
// alias are each a deny param (with the given key prefix) referenced by an
// authoritative deny rule (with the given action prefix).
func assertDeniedBothSpellings(t *testing.T, text string, params []DirParam, base, keyPrefix, denyPrefix string) {
	t.Helper()
	alias := "/System/Volumes/Data" + base
	for _, path := range []string{base, alias} {
		key := paramKeyForPath(params, path)
		if !strings.HasPrefix(key, keyPrefix) {
			t.Errorf("path %q has no %s deny param (key %q); firmlink alias bypass is open", path, keyPrefix, key)
			continue
		}
		want := denyPrefix + literalAndSubpath(key) + ")"
		if !strings.Contains(text, want) {
			t.Errorf("missing authoritative deny for %q (%s):\n%s", path, key, want)
		}
	}
}

func TestSeatbeltLinkedWorktreeReadNotWrite(t *testing.T) {
	t.Parallel()
	rp, _ := seatbeltResolve(t, ModeRestricted, true, LinkedWorktree)
	_, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)

	common := rp.Git.CommonDir
	if common == "" {
		t.Fatal("linked worktree must resolve a common dir")
	}
	// The main repo's common dir is READ-granted (git must read common config).
	if k := paramKeyForPath(params, common); !strings.HasPrefix(k, "READABLE_ROOT_") {
		t.Errorf("linked-worktree common dir %q must be a readable root; got key %q", common, k)
	}
	// The main repo's config is never a writable root (write-denied). A write root
	// that is the main config, the common dir, or any ancestor of the main config
	// would make it writable — report EVERY such match, not only the common-dir one.
	mainConfig := filepath.Join(common, "config")
	for _, p := range params {
		if strings.HasPrefix(p.Key, "WRITABLE_ROOT_") && (p.Path == mainConfig || p.Path == common || identifier.PathUnder(mainConfig, p.Path)) {
			t.Errorf("linked-worktree write root %q=%q would make the main repo config writable (common=%q)", p.Key, p.Path, common)
		}
	}
}

func TestCanonicalizeLongestPrefix(t *testing.T) {
	t.Parallel()
	// Fake resolver: /var (and its existing descendants) firmlink to /private/var;
	// only paths up to the .git dir "exist".
	resolved := map[string]string{
		"/var":                 "/private/var",
		"/var/wt":              "/private/var/wt",
		"/var/wt/.git":         "/private/var/wt/.git",
		"/private/var":         "/private/var",
		"/private/var/wt":      "/private/var/wt",
		"/private/var/wt/.git": "/private/var/wt/.git",
	}
	eval := func(p string) (string, error) {
		if r, ok := resolved[p]; ok {
			return r, nil
		}
		return "", os.ErrNotExist
	}

	// A not-yet-existing protected surface under a /var worktree must still get the
	// /private/var canonical prefix its existing parent has — otherwise the
	// require-not exclusion would miss the kernel's canonical write path.
	if got := canonicalizeLongestPrefix("/var/wt/.git/config.worktree", eval); got != "/private/var/wt/.git/config.worktree" {
		t.Errorf("nonexistent tail: got %q, want /private/var/wt/.git/config.worktree", got)
	}
	// A wholly-existing path resolves directly.
	if got := canonicalizeLongestPrefix("/var/wt", eval); got != "/private/var/wt" {
		t.Errorf("existing path: got %q, want /private/var/wt", got)
	}
	// A path with no resolvable ancestor is returned cleaned, never dropped.
	if got := canonicalizeLongestPrefix("/nonexistent/./a/b", eval); got != "/nonexistent/a/b" {
		t.Errorf("unresolvable path: got %q, want /nonexistent/a/b", got)
	}
}

func TestSeatbeltCanonicalizeRoots(t *testing.T) {
	t.Parallel()
	// A canonicalizer mapping /tmp -> /private/tmp (the macOS firmlink) must make
	// the emitted -D param of a read root carry the canonical path. A write root
	// is canonical when the policy is built, and is named as it is.
	canon := func(p string) string {
		if p == "/tmp/work" {
			return "/private/tmp/work"
		}
		return p
	}
	rp := ResolvedPolicy{
		Mode:    ModeRestricted,
		Spawned: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/tmp/work"}, WriteRoots: []string{"/private/tmp/out"}},
	}
	_, params := SeatbeltPolicy(rp, SessionDirs{}, canon)
	for key, want := range map[string]string{"READABLE_ROOT_0": "/private/tmp/work", "WRITABLE_ROOT_0": "/private/tmp/out"} {
		if p, ok := paramFor(params, key); !ok || p.Path != want {
			t.Errorf("%s = %+v, want %s", key, p, want)
		}
	}
}

// --- Task 1: fuzz the no-interpolation (injection) invariant ----------------

func FuzzSeatbeltPolicyNoInterpolation(f *testing.F) {
	for _, s := range []string{"/work/tree", `/a")evil`, "/a\nb", `/a\b`, "/a(b)c", "/tmp/x;# y", "/dev/null", "", "..", "/../../x"} {
		f.Add(s)
	}
	staticText := seatbeltBasePolicy + "\n" + seatbeltNetworkPolicy + "\n" + seatbeltPlatformDefaults
	f.Fuzz(func(t *testing.T, raw string) {
		root := "/fuzz" + raw
		rp := ResolvedPolicy{
			Mode:        ModeWorkspaceWrite,
			Network:     true,
			Spawned:     AccessScope{Read: ReadAnywhere, WriteRoots: []string{root}},
			MaskedPaths: []string{root + "/secret"},
			Git:         GitLayout{WorktreeRoot: root, ProtectedPaths: []string{root + "/.git/config"}},
		}
		// Must never panic.
		text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: root + "/session"}, identityCanon)

		// The adversarial path bytes must never reach the policy TEXT — they ride in
		// -D params only. (A path that happened to be a substring of the static
		// embeds is excluded: the /fuzz prefix guarantees the needles below never
		// occur in the static base/network/platform text.)
		for _, needle := range []string{root, root + "/secret", root + "/.git/config"} {
			if strings.Contains(text, needle) && !strings.Contains(staticText, needle) {
				t.Errorf("path %q leaked into generated policy text (must be param-only):\n%s", needle, text)
			}
		}
		if len(params) == 0 {
			t.Errorf("expected params carrying the roots for %q", raw)
		}
	})
}

// firstDiff returns a short human-readable pointer to the first line that
// differs between want and got.
func firstDiff(want, got string) string {
	wl, gl := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(wl) || i < len(gl); i++ {
		var w, g string
		if i < len(wl) {
			w = wl[i]
		}
		if i < len(gl) {
			g = gl[i]
		}
		if w != g {
			return "first diff at line " + strconv.Itoa(i+1) + ":\n  want: " + w + "\n   got: " + g
		}
	}
	return "(no line diff; trailing bytes differ)"
}

// TestSeatbeltReadRootGrantsBothSymlinkSpellings pins the emitter half of the
// 2026-08-07 global-git-config grant: a read root whose literal spelling differs
// from its canonical form (a symlink, as a dotfile-managed ~/.gitconfig is) is
// granted under BOTH names, because Seatbelt judges the path a process actually
// names. Write roots and denials are untouched by this — a widening there would
// be the expensive mistake.
func TestSeatbeltReadRootGrantsBothSymlinkSpellings(t *testing.T) {
	t.Parallel()
	const link = "/Users/tester/.gitconfig"
	const target = "/Users/tester/dotfiles/gitconfig"
	const worktree = "/Users/tester/worktree"
	canon := func(p string) string {
		if p == link {
			return target
		}
		return p
	}
	rp := ResolvedPolicy{
		Mode: ModeRestricted,
		Spawned: AccessScope{
			Read:       ReadWorktreeOnly,
			ReadRoots:  []string{worktree, link},
			WriteRoots: []string{worktree},
		},
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/tmp/session"}, canon)

	byKey := map[string]string{}
	for _, p := range params {
		if _, dup := byKey[p.Key]; dup {
			t.Fatalf("duplicate param key %q", p.Key)
		}
		byKey[p.Key] = p.Path
	}
	// Both spellings of the symlinked READ root, each referenced by the allow rule.
	if got := byKey["READABLE_ROOT_1"]; got != target {
		t.Errorf("READABLE_ROOT_1 = %q, want the canonical target %q", got, target)
	}
	if got := byKey["READABLE_ROOT_1_LINK"]; got != link {
		t.Errorf("READABLE_ROOT_1_LINK = %q, want the literal spelling %q", got, link)
	}
	for _, key := range []string{"READABLE_ROOT_1", "READABLE_ROOT_1_LINK"} {
		if !strings.Contains(text, `(subpath (param "`+key+`"))`) {
			t.Errorf("the read allow must reference %q:\n%s", key, text)
		}
	}
	// The WRITE surface gets no such alias: only the canonical spelling is granted.
	if got := byKey["WRITABLE_ROOT_0"]; got != worktree {
		t.Errorf("WRITABLE_ROOT_0 = %q, want the write root %q", got, worktree)
	}
	if _, aliased := byKey["WRITABLE_ROOT_0_LINK"]; aliased {
		t.Errorf("a write root must not gain a literal-spelling alias: %v", params)
	}
	if strings.Contains(text, "WRITABLE_ROOT_0_LINK") {
		t.Errorf("the write allow must not reference a link alias:\n%s", text)
	}
}

// The plugin store is re-granted read-only AFTER the authoritative denials, for
// both firmlink spellings, since under Seatbelt the last matching rule wins; it
// never gets a write grant (#4171).
func TestSeatbeltRegrantsEvenerContentAfterTheMask(t *testing.T) {
	t.Parallel()
	host := seatbeltHost()
	config := filepath.Join(host.Home, ".config", "evener")
	store := filepath.Join(config, "plugins")
	host.EvenerContentRoots = []string{store}
	cwd := materializeWorkspace(t, MainCheckout)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			rp, err := Resolve(SandboxPolicy{Mode: mode, Network: new(true)}, host, cwd)
			if err != nil {
				t.Fatal(err)
			}
			text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
			maskRule := "(deny file-read* file-write* " + literalAndSubpath(paramKeyForPath(params, config)) + ")"
			maskIdx := strings.Index(text, maskRule)
			if maskIdx < 0 {
				t.Fatalf("missing the mask of %q:\n%s", config, text)
			}
			for _, path := range []string{store, "/System/Volumes/Data" + store} {
				var keys []string
				for _, p := range params {
					if p.Path == path {
						keys = append(keys, p.Key)
					}
				}
				regranted := false
				for _, key := range keys {
					if i := strings.LastIndex(text, "(allow file-read* "+literalAndSubpath(key)+")"); i > maskIdx {
						regranted = true
					}
					for rule := range strings.SplitSeq(text, "\n(") {
						if strings.HasPrefix(rule, "allow file-write*") && strings.Contains(rule, quoteParam(key)) {
							t.Errorf("%q must never be writable:\n%s", path, text)
						}
					}
				}
				if !regranted {
					t.Errorf("%q must be re-granted read-only after the mask:\n%s", path, text)
				}
				// Any .git inside the carve-out is denied again after the re-grant.
				for _, key := range keys {
					gitDeny := "(deny file-read* file-write* (require-all (subpath (param " + quoteParam(key) + ")) (regex #\"" + gitBelowRootRegex(path) + "\")))"
					if i := strings.Index(text, gitDeny); i < strings.LastIndex(text, "(allow file-read* "+literalAndSubpath(key)+")") {
						t.Errorf("%q must deny .git after its re-grant (want %s):\n%s", path, gitDeny, text)
					}
				}
			}
		})
	}
}

// A carve-out that resolves elsewhere at policy-build time (swapped for a
// symlink after resolution) gets no read grant anywhere in the policy: not as a
// spawned read root, which never lists carve-outs, nor after the denials.
func TestSeatbeltGrantsNothingForARedirectedCarveOut(t *testing.T) {
	t.Parallel()
	host := seatbeltHost()
	store := filepath.Join(host.Home, ".config", "evener", "plugins")
	host.EvenerContentRoots = []string{store}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	redirect := func(p string) string {
		if p == store {
			return "/Users/tester/private"
		}
		return p
	}
	_, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, redirect)
	for _, p := range params {
		if p.Path == "/Users/tester/private" || strings.HasPrefix(p.Path, "/System/Volumes/Data/Users/tester/private") {
			t.Errorf("a redirected carve-out must get no grant, got param %+v", p)
		}
	}
}

// The carve-out is canonicalized once: the grant goes to exactly the path that
// was validated, so a root redirected between validation and emission (here a
// canonicalizer whose second answer is ~/.ssh) gets no grant for the new target.
func TestSeatbeltGrantsTheValidatedCarveOutPath(t *testing.T) {
	t.Parallel()
	host := seatbeltHost()
	store := filepath.Join(host.Home, ".config", "evener", "plugins")
	ssh := filepath.Join(host.Home, ".ssh")
	host.EvenerContentRoots = []string{store}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	flipping := func(p string) string {
		if p != store {
			return p
		}
		calls++
		if calls > 1 {
			return ssh
		}
		return p
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, flipping)
	for _, p := range params {
		if strings.HasPrefix(p.Key, "UNMASKED_") && (p.Path == ssh || strings.HasSuffix(p.Path, ssh)) {
			t.Errorf("the grant must go to the validated path, got %+v in\n%s", p, text)
		}
	}
}

// seatbeltContentFixture builds a real ~/.config/evener/plugins tree under a
// canonical temp home: plugin "linked" has a .git symlinked to store/real.git
// inside the carve-out, whose config a direct read must not reach.
func seatbeltContentFixture(t *testing.T) (host HostFacts, store, realGit string) {
	t.Helper()
	home := canonicalTempDir(t)
	store = filepath.Join(home, ".config", "evener", "plugins")
	realGit = filepath.Join(store, "store", "real.git")
	if err := os.MkdirAll(realGit, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realGit, "config"), []byte("[remote]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(store, "linked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realGit, filepath.Join(store, "linked", ".git")); err != nil {
		t.Fatal(err)
	}
	host = seatbeltHost()
	host.Home = home
	host.EvenerContentRoots = []string{store}
	return host, store, realGit
}

// A .git symlinked to another directory inside the carve-out is denied at its
// target too: the target's own path has no .git component for the regex to
// match, so its config would otherwise be readable directly.
func TestSeatbeltDeniesTheTargetOfASymlinkedGitInsideTheCarveOut(t *testing.T) {
	host, store, realGit := seatbeltContentFixture(t)
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
	grant := strings.LastIndex(text, "(allow file-read* "+literalAndSubpath(paramKeyForPath(params, store))+")")
	if grant < 0 {
		t.Fatalf("the carve-out must be granted:\n%s", text)
	}
	key := paramKeyForPath(params, realGit)
	if key == "" || strings.LastIndex(text, "(deny file-read* file-write* "+literalAndSubpath(key)+")") < grant {
		t.Errorf("the symlinked .git's target %q must be denied after the grant:\n%s", realGit, text)
	}
}

// With Evener's config mask removed by the user, nothing masks a carve-out's
// .git, so Seatbelt denies none (as ResolvedPolicy.Masks and bwrap agree).
func TestSeatbeltLeavesGitReadableWithoutTheConfigMask(t *testing.T) {
	host, _, realGit := seatbeltContentFixture(t)
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true), DenylistRemove: []string{".config/evener"}}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, identityCanon)
	if strings.Contains(text, gitBelowRootRegex("/")) {
		t.Errorf("no .git denial may remain once the config mask is removed:\n%s", text)
	}
	if key := paramKeyForPath(params, realGit); key != "" {
		t.Errorf("no .git target denial may remain once the config mask is removed:\n%s", text)
	}
}

// A .git component above a carve-out (the config kept inside a dotfiles
// repository's .git) must not deny the whole carve-out: its .git regex counts
// that component, matching only a further .git below the root.
func TestSeatbeltDeniesOnlyTheGitBelowACarveOutUnderAGitDirectory(t *testing.T) {
	home := canonicalTempDir(t)
	fx := writeGitAncestryEvenerContentFixture(t, home)
	host := seatbeltHost()
	host.Home = home
	host.EvenerContentRoots = fx.contentRoots()
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	canon := func(p string) string { return canonicalizeLongestPrefix(p, filepath.EvalSymlinks) }
	text, _ := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-tmp"}, canon)
	if strings.Contains(text, `(regex #"/\.[Gg][Ii][Tt](/|$)")`) {
		t.Errorf("a carve-out under a .git directory must not be denied by the plain .git regex:\n%s", text)
	}
	if want := `(regex #"/\.[Gg][Ii][Tt](/.*)?/\.[Gg][Ii][Tt](/|$)")`; !strings.Contains(text, want) {
		t.Errorf("a carve-out under one .git directory must deny a second .git component (want %s):\n%s", want, text)
	}
}

// Seatbelt grants a session its own scratch and temp, for reads and writes.
func TestSeatbeltGrantsBothSessionDirs(t *testing.T) {
	rp := ResolvedPolicy{Mode: ModeRestricted, Backend: BackendSeatbelt, Spawned: AccessScope{Read: ReadWorktreeOnly}}
	_, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/session-scratch", Tmp: "/session-tmp"}, identityCanon)
	granted := map[string][]string{}
	for _, p := range params {
		for _, prefix := range []string{"READABLE_ROOT_", "WRITABLE_ROOT_"} {
			if strings.HasPrefix(p.Key, prefix) {
				granted[prefix] = append(granted[prefix], p.Path)
			}
		}
	}
	want := []string{"/session-scratch", "/session-tmp"}
	for _, prefix := range []string{"READABLE_ROOT_", "WRITABLE_ROOT_"} {
		if !slices.Equal(granted[prefix], want) {
			t.Errorf("%s params = %v, want %v", prefix, granted[prefix], want)
		}
	}
}

// TestFirmlinkAliasIsTheOtherSpelling: a path and its data-volume spelling map to
// each other, and the data volume's own mount point has no second spelling.
func TestFirmlinkAliasIsTheOtherSpelling(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"/Users/example":                     "/System/Volumes/Data/Users/example",
		"/System/Volumes/Data/Users/example": "/Users/example",
		"/System/Volumes/Data":               "/System/Volumes/Data",
	} {
		if got := firmlinkAlias(path); got != want {
			t.Errorf("firmlinkAlias(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestSeatbeltEmitsNothingForNoGrants: with no read roots (and a blank session
// tmp) a worktree-only policy defines no read-root params and renders no allow
// rule, rather than an empty grant that would match everything.
func TestSeatbeltEmitsNothingForNoGrants(t *testing.T) {
	t.Parallel()
	ps := &paramSet{canon: identityCanon}
	if keys := readRootKeys(ResolvedPolicy{Spawned: AccessScope{Read: ReadWorktreeOnly}}, SessionDirs{Scratch: "  ", Tmp: " "}, ps); len(keys) != 0 || len(ps.params) != 0 {
		t.Errorf("no read roots defined keys %v and params %v", keys, ps.params)
	}
	if rule := buildAllowRule("file-read*", nil); rule != "" {
		t.Errorf("allow rule with no roots = %q, want none", rule)
	}
	if got := appendNonEmpty([]string{"keep"}, " \t"); !slices.Equal(got, []string{"keep"}) {
		t.Errorf("appendNonEmpty added a blank entry: %v", got)
	}
}

// unlinkDenied reports whether the policy denies unlinking or renaming path
// itself, in every firmlink spelling it was defined under.
func unlinkDenied(text string, params []DirParam, path string) bool {
	_, rule, _ := strings.Cut(text, "(deny file-write-unlink")
	rule, _, _ = strings.Cut(rule, "\n")
	found := false
	for _, p := range params {
		if p.Path == path && strings.Contains(rule, " (literal (param "+quoteParam(p.Key)+"))") {
			found = true
		}
	}
	return found
}

// The Seatbelt profile pins each chosen writable root, the session's
// directories, and every directory between a writable root and a protected
// name, so protected names keep their place.
func TestSeatbeltPinsWritableRootsAndTheDirectoriesAboveProtectedNames(t *testing.T) {
	rp, cwd := seatbeltResolve(t, ModeWorkspaceWrite, true, MainCheckout)
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-scratch", Tmp: "/evener-session-tmp"}, identityCanon)
	for _, path := range []string{cwd, "/evener-session-scratch", "/evener-session-tmp", filepath.Join(cwd, ".git"), filepath.Join(cwd, ".git", "worktrees")} {
		if !unlinkDenied(text, params, path) {
			t.Errorf("%s is not pinned", path)
		}
	}
	if unlinkDenied(text, params, filepath.Join(cwd, ".git", "config")) {
		t.Error("a protected name is pinned rather than write-denied")
	}
}
