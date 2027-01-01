package worktree

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzDecideTotal asserts Decide is total: for any (event, state) int pair —
// including out-of-range values — it returns without panicking and yields an
// action within the defined LockAction range. Totality is the brief's core
// safety property: an unknown combination must fail safe, never crash.
func FuzzDecideTotal(f *testing.F) {
	f.Add(0, 0)
	f.Add(int(EvSweepCandidate), int(Foreign))
	f.Add(-1, -1)
	f.Add(999, 999)
	f.Add(int(EvEnter), 42)

	f.Fuzz(func(t *testing.T, ev, st int) {
		got := Decide(LockEvent(ev), LockState(st))
		if got < ActNone || got > lastAction {
			t.Fatalf("Decide(%d, %d) = %d, out of LockAction range [%d,%d]", ev, st, got, ActNone, lastAction)
		}
	})
}

// FuzzClassifyReason asserts ClassifyReason never panics on arbitrary reason /
// id strings and always returns a valid LockState.
func FuzzClassifyReason(f *testing.F) {
	f.Add("evener:01HXYZ", "01HXYZ", "")
	f.Add("evener:dlg:dlg_1:01HXYZ", "01HXYZ", "dlg_1")
	f.Add("", "", "")
	f.Add("evener:dlg::", "sid", "dlg")
	f.Add("held by hand", "sid", "dlg")
	f.Add("evener:a:b:c:d", "sid", "dlg")

	f.Fuzz(func(t *testing.T, reason, ownSID, ownDlgID string) {
		got := ClassifyReason(reason, ownSID, ownDlgID)
		if got < Unlocked || got > lastState {
			t.Fatalf("ClassifyReason(%q, %q, %q) = %d, out of LockState range [%d,%d]", reason, ownSID, ownDlgID, got, Unlocked, lastState)
		}
	})
}

// FuzzParseMarker drives ParseMarker with arbitrary strings. Two invariants
// hold regardless of input: ParseMarker never panics, and whenever it
// reports a reason as genuine (ok == true), re-formatting the decoded
// Marker with FormatSessionMarker/FormatDelegateMarker reproduces the exact
// input string — the strict 2-or-4-segment parse in ParseMarker guarantees
// this (spec §5), since a genuine marker's segments never themselves
// contain ':'.
func FuzzParseMarker(f *testing.F) {
	seeds := []string{
		"evener:01HXYZABCD0123456789ABCDEF",
		"evener:dlg:dlg_01JXYZABCD0123456789ABCDEF:01HXYZABCD0123456789ABCDEF",
		"",
		"evener:",
		"evener",
		"evener:dlg:x",
		"evener:dlg::",
		"evener:dlg:a:b:c",
		"random text",
		"evener:a:b",
		" evener:01HXYZABCD0123456789ABCDEF",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, reason string) {
		m, ok := ParseMarker(reason) // must not panic regardless of outcome
		if !ok {
			return
		}
		var got string
		if m.DelegateID == "" {
			got = FormatSessionMarker(m.SessionID)
		} else {
			got = FormatDelegateMarker(m.DelegateID, m.SessionID)
		}
		if got != reason {
			t.Fatalf("ParseMarker(%q) = %+v; re-formatting gave %q, want %q", reason, m, got, reason)
		}
	})
}

// FuzzValidateName drives ValidateName with arbitrary strings. ValidateName is
// deliberately dependency-free, so this target never delegates acceptance to a
// host git binary. Any accepted name must remain lexically contained below a
// private root and must survive the sidecar-name codec fixed point exactly.
func FuzzValidateName(f *testing.F) {
	seeds := []string{
		"feature/foo",
		"dlg_01HXYZ",
		"my_feature",
		"a.json/b",
		"..",
		"-x",
		"a/",
		"a@{1}",
		"a b",
		"",
		".",
		"a//b",
		"a.lock",
		"a/.b",
		"foo.",
		strings.Repeat("a", 101),
		strings.Repeat("a", 100),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, name string) {
		if ValidateName(name) != nil { // must not panic regardless of outcome
			return
		}

		root := filepath.Join(t.TempDir(), "worktrees")
		candidate := filepath.Join(root, filepath.FromSlash(name))
		rel, err := filepath.Rel(root, candidate)
		if err != nil {
			t.Fatalf("filepath.Rel(%q, %q): %v", root, candidate, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("ValidateName accepted path-escaping name %q: root=%q candidate=%q rel=%q", name, root, candidate, rel)
		}

		encoded := EncodeSidecarName(name)
		if strings.Contains(encoded, "/") {
			t.Fatalf("EncodeSidecarName(%q) = %q still contains a slash", name, encoded)
		}
		decoded, ok := DecodeSidecarName(encoded)
		if !ok || decoded != name {
			t.Fatalf("DecodeSidecarName(EncodeSidecarName(%q)) = (%q, %v), want (%q, true)", name, decoded, ok, name)
		}
	})
}

// FuzzSidecarNameRoundtrip checks that, for every name ValidateName accepts,
// EncodeSidecarName produces a "/"-free string and DecodeSidecarName
// reverses it exactly (spec §6 sidecar encoding).
func FuzzSidecarNameRoundtrip(f *testing.F) {
	seeds := []string{
		"feature/foo",
		"dlg_01HXYZ",
		"my_feature",
		"a.json/b",
		"a",
		"a/b/c",
		"a%b",
		"a%2Fb",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, name string) {
		if ValidateName(name) != nil {
			return
		}
		encoded := EncodeSidecarName(name)
		if strings.Contains(encoded, "/") {
			t.Fatalf("EncodeSidecarName(%q) = %q still contains a slash", name, encoded)
		}
		decoded, ok := DecodeSidecarName(encoded)
		if !ok {
			t.Fatalf("DecodeSidecarName(%q) (from %q) ok=false, want true", encoded, name)
		}
		if decoded != name {
			t.Fatalf("round trip mismatch: encode(%q) = %q, decode -> %q", name, encoded, decoded)
		}
	})
}

// FuzzParsePorcelain drives ParsePorcelain with arbitrary strings. Two
// invariants hold regardless of input: ParsePorcelain never panics, and
// every entry it returns has a non-empty Path — the parser only starts an
// entry on a "worktree <path>" line and only keeps entries with a non-empty
// Path (see the flush() guard in porcelain.go), so no malformed or
// truncated fuzz input should ever slip a Path-less entry through.
func FuzzParsePorcelain(f *testing.F) {
	seeds := []string{
		"",
		"worktree /a\nHEAD abc123\nbranch refs/heads/main\n",
		"worktree /a\nbare\n\nworktree /b\nHEAD abc123\ndetached\n",
		"worktree /a\nHEAD abc123\nbranch refs/heads/x\nlocked \"line one\\nline two\"\n\n",
		"worktree /a\nHEAD abc123\nbranch refs/heads/x\nprunable gitdir file points to non-existent location\n\n",
		"worktree\nHEAD\nbranch\n\n",
		"HEAD abc123\nbranch refs/heads/main\n\nworktree /a\n",
		"worktree /a\n\n\nworktree /b\n",
		"worktree /a\r\nHEAD abc\r\n",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, out string) {
		entries := ParsePorcelain(out) // must not panic regardless of input
		for _, e := range entries {
			if e.Path == "" {
				t.Fatalf("ParsePorcelain(%q) produced an entry with an empty Path: %+v", out, e)
			}
		}
	})
}

// FuzzCUnquote drives CUnquote with arbitrary strings. It never panics
// regardless of input. For the subset of inputs that are printable ASCII
// (byte range 0x20-0x7E, so also valid UTF-8 and unambiguous under both
// git's and Go's escaping rules), it also checks a round-trip oracle:
// strconv.Quote uses the same escape letters as git's quote_c_style for the
// characters a printable-ASCII string can actually contain (only \\ and \"
// ever fire in that range — the other escape letters like \n \t are for
// control bytes, which printable ASCII excludes by construction), so
// CUnquote(strconv.Quote(s)) must reproduce s exactly.
func FuzzCUnquote(f *testing.F) {
	seeds := []string{
		"",
		"reason with spaces",
		`"hello"`,
		`"line one\nline two"`,
		`"a\tb"`,
		`"he said \"hi\""`,
		`"a\\b"`,
		`"bell\001end"`,
		`"caf\303\251"`,
		`"unterminated`,
		`"`,
		`""`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		_ = CUnquote(s) // must not panic regardless of input

		for i := 0; i < len(s); i++ {
			if s[i] < 0x20 || s[i] > 0x7e {
				return // oracle below is only defined for printable ASCII
			}
		}
		quoted := strconv.Quote(s)
		got := CUnquote(quoted)
		if got != s {
			t.Fatalf("CUnquote(strconv.Quote(%q)) = %q, want %q (quoted form: %q)", s, got, s, quoted)
		}
	})
}

// FuzzParseGitVersion drives parseGitVersion with arbitrary strings. It
// must never panic, and whenever it reports ok=true, both returned numbers
// must be non-negative (the regex only ever matches digit runs, but Atoi
// overflow handling is worth pinning down here too).
func FuzzParseGitVersion(f *testing.F) {
	seeds := []string{
		"git version 2.43.0",
		"git version 2.32.9",
		"git version 2.33.0.windows.1",
		"git version 2.33.0",
		"git version 3.0.0",
		"git version 2.39.3 (Apple Git-146)",
		"",
		"not a version string",
		"version",
		"version 2",
		"version 2.",
		"version .2",
		"git version 999999999999999999999999.0",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		major, minor, ok := parseGitVersion(s) // must not panic regardless of input
		if !ok {
			return
		}
		if major < 0 || minor < 0 {
			t.Fatalf("parseGitVersion(%q) = %d.%d, ok=true but a version number is negative", s, major, minor)
		}
	})
}

// FuzzSidecarJSONRoundtrip drives Sidecar's JSON encoding with arbitrary
// field values (bypassing the codec's file I/O entirely) and checks
// marshal->unmarshal identity: every field the fuzzer sets must survive a
// round trip unchanged. This is the wire-format half of the codec contract;
// FuzzReadSidecar below covers the "arbitrary bytes on disk" half.
func FuzzSidecarJSONRoundtrip(f *testing.F) {
	seeds := []Sidecar{
		{},
		{
			Name:            "feature/foo",
			Branch:          "feature/foo",
			BaseSHA:         "abc123",
			MergeTarget:     "main",
			OriginalRoot:    "/home/jesse/git/prime-radiant/evener",
			CreatorSession:  "01HXYZ",
			DelegateID:      "dlg_01HXYZ",
			WorktreeRemoved: true,
			TipSHAAtRemoval: "def456",
			CreatedAt:       "2026-07-03T12:00:00Z",
		},
		{Name: "\x00 weird\tbytes\n\"quote\"\\slash", CreatedAt: "not-really-rfc3339"},
	}
	for _, sc := range seeds {
		f.Add(sc.Name, sc.Branch, sc.BaseSHA, sc.MergeTarget, sc.OriginalRoot,
			sc.CreatorSession, sc.DelegateID, sc.WorktreeRemoved, sc.TipSHAAtRemoval, sc.CreatedAt)
	}

	f.Fuzz(func(t *testing.T, name, branch, baseSHA, mergeTarget, originalRoot,
		creatorSession, delegateID string, worktreeRemoved bool, tipSHAAtRemoval, createdAt string) {
		// encoding/json replaces invalid UTF-8 with U+FFFD on marshal (Go
		// strings are arbitrary byte sequences; JSON strings are not) — that
		// substitution is documented json.Marshal behavior, not a codec bug,
		// so identity only holds for fields the fuzzer happened to generate
		// as valid UTF-8.
		for _, s := range []string{name, branch, baseSHA, mergeTarget, originalRoot, creatorSession, delegateID, tipSHAAtRemoval, createdAt} {
			if !utf8.ValidString(s) {
				return
			}
		}
		sc := Sidecar{
			Name:            name,
			Branch:          branch,
			BaseSHA:         baseSHA,
			MergeTarget:     mergeTarget,
			OriginalRoot:    originalRoot,
			CreatorSession:  creatorSession,
			DelegateID:      delegateID,
			WorktreeRemoved: worktreeRemoved,
			TipSHAAtRemoval: tipSHAAtRemoval,
			CreatedAt:       createdAt,
		}
		raw, err := json.Marshal(sc)
		if err != nil {
			t.Fatalf("json.Marshal(%+v): %v", sc, err)
		}
		var got Sidecar
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("json.Unmarshal(%s): %v", raw, err)
		}
		if got != sc {
			t.Fatalf("round trip mismatch: marshal(%+v) = %s, unmarshal -> %+v", sc, raw, got)
		}
	})
}

// FuzzReadSidecar writes arbitrary bytes to a sidecar-shaped path and drives
// ReadSidecar against them: whatever the bytes are, ReadSidecar must never
// panic — an error is the correct outcome for anything that isn't valid
// Sidecar JSON.
func FuzzReadSidecar(f *testing.F) {
	seeds := [][]byte{
		nil,
		{},
		[]byte("{}"),
		[]byte(`{"name":"a"}`),
		[]byte("not json at all"),
		[]byte(`{"name": `),
		[]byte(`{"worktree_removed": "not-a-bool"}`),
		[]byte("\x00\x01\x02\xff\xfe"),
		[]byte(`{"name":"a","branch":"a","base_sha":"x","original_root":"/r","creator_session":"s","created_at":"2026-01-01T00:00:00Z"}`),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, content []byte) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.json"), content, 0o644); err != nil {
			t.Fatalf("os.WriteFile: %v", err)
		}
		_, _ = ReadSidecar(dir, "a") // must not panic; error is fine
	})
}
