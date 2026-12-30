package notes

import (
	"strings"
	"testing"
)

func TestNormalizeLabelCollapsesWhitespaceAndClamps(t *testing.T) {
	t.Parallel()
	in := "  hello\n\n  world\t\tfoo  "
	if got := normalizeLabel(in); got != "hello world foo" {
		t.Fatalf("normalizeLabel(%q) = %q", in, got)
	}
	long := strings.Repeat("a", 2000)
	if got := normalizeLabel(long); len([]rune(got)) != 1000 {
		t.Fatalf("clamped length = %d, want 1000", len([]rune(got)))
	}
}

// A whiteboard is a short capsule in lines (a paragraph, a "Now:" line, "Next:"
// lines), so its normalization keeps the line structure while tidying each line.
func TestNormalizeWhiteboardKeepsLineStructure(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ in, want string }{
		"lines kept":                 {"mission\nNow: a\nNext: b", "mission\nNow: a\nNext: b"},
		"spaces collapse per line":   {"  a \t  b  \n  c   d ", "a b\nc d"},
		"CRLF and CR become LF":      {"a\r\nb\rc", "a\nb\nc"},
		"blank-line run collapses":   {"a\n\n\n \t \nb", "a\n\nb"},
		"single blank line kept":     {"a\n\nb", "a\n\nb"},
		"outer blank lines dropped":  {"\n \n a \n\n", "a"},
		"whitespace only clears":     {" \n\t\r\n ", ""},
		"controls stripped in lines": {"a\x1b[31m\nb\x07", "a[31m\nb"},
		"control-only line is blank": {"a\n\x1b\nb", "a\n\nb"},
		"C1 NEL collapses as space":  {"a\u0085b", "a b"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := NormalizeWhiteboard(tc.in); got != tc.want {
				t.Fatalf("NormalizeWhiteboard(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
	long := strings.Repeat("a", 2000)
	if got := NormalizeWhiteboard(long); len([]rune(got)) != sessionNoteMaxRunes {
		t.Fatalf("clamped length = %d, want %d", len([]rune(got)), sessionNoteMaxRunes)
	}
	// A clamp that lands on a line break or a space must not leave it at the
	// end: re-saving the stored value would then normalize to something else and
	// count as a change (a spurious "human updated their whiteboard" steer).
	for _, longLines := range []string{strings.Repeat("a\n", 1500), strings.Repeat("a ", 1500), strings.Repeat("a\n\n", 1000)} {
		once := NormalizeWhiteboard(longLines)
		if n := len([]rune(once)); n > sessionNoteMaxRunes {
			t.Fatalf("clamped length = %d, want at most %d", n, sessionNoteMaxRunes)
		}
		if twice := NormalizeWhiteboard(once); twice != once {
			t.Fatalf("NormalizeWhiteboard is not idempotent after the clamp: once ends %q, twice ends %q", once[len(once)-3:], twice[len(twice)-3:])
		}
	}
}

// TestCanonicalSessionURLRejectsSchemalessNonWebSchemes covers the scheme
// bypass: inputs without "://" that still name a URI scheme
// (javascript:, data:, mailto:) must be rejected, not stored as file://
// entries.
func TestCanonicalSessionURLRejectsSchemalessNonWebSchemes(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"javascript:alert(1)",
		"JaVaScRiPt:alert(1)",
		"data:text/plain,hi",
		"mailto:foo@bar",
		"ftp:example.com/file",
	} {
		if got, err := canonicalSessionURL(raw, "/tmp/proj"); err == nil {
			t.Fatalf("canonicalSessionURL(%q) = %q, want rejection", raw, got)
		}
	}
}

// TestCanonicalSessionURLRejectsUserinfo covers credential-bearing http(s)
// URLs: userinfo must be rejected, never canonicalized with credentials
// intact into the persisted list.
func TestCanonicalSessionURLRejectsUserinfo(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"https://user:secret@example.com/",
		"https://user@example.com/y",
		"http://user:pw@x.test:8080/y",
	} {
		if got, err := canonicalSessionURL(raw, "/tmp/proj"); err == nil {
			t.Fatalf("canonicalSessionURL(%q) = %q, want rejection", raw, got)
		}
	}
}

// TestCanonicalSessionURLKeepsColonPathsWithoutSchemes pins the other side
// of the scheme gate: inputs whose pre-colon segment is not a valid scheme
// (a slash, a leading digit, an empty segment) still resolve as bare paths.
func TestCanonicalSessionURLKeepsColonPathsWithoutSchemes(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"docs/a:b.md", "10:30 note.md", "/tmp/proj/a:b.md"} {
		if _, err := canonicalSessionURL(raw, "/tmp/proj"); err != nil {
			t.Fatalf("canonicalSessionURL(%q): %v", raw, err)
		}
	}
}

// TestCanonicalSessionURLSchemeShapedColonPathNamesTheEscapeHatch pins the
// documented edge of the scheme gate: a bare path whose FIRST segment is
// scheme-shaped ("report:2024.md") is read as a scheme and rejected, because
// that is the same shape "javascript:alert(1)" arrives in. The rejection has to
// name the "./" form that resolves it as a path, and that form has to work, so
// the rule is discoverable instead of a dead end.
func TestCanonicalSessionURLSchemeShapedColonPathNamesTheEscapeHatch(t *testing.T) {
	t.Parallel()
	_, err := canonicalSessionURL("report:2024.md", "/tmp/proj")
	if err == nil {
		t.Fatal("scheme-shaped colon path was accepted")
	}
	if !strings.Contains(err.Error(), `"./report:2024.md"`) {
		t.Fatalf("error does not name the ./ workaround: %v", err)
	}
	if _, err := canonicalSessionURL("./report:2024.md", "/tmp/proj"); err != nil {
		t.Fatalf("./ form rejected: %v", err)
	}
}

// TestCanonicalSessionURLRejectsEmptyHostname covers URLs whose Host is
// non-empty but whose hostname is empty ("http://:80"): the Host check
// passes, but the canonical form builds from Hostname() and would persist
// an unusable link.
func TestCanonicalSessionURLRejectsEmptyHostname(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"http://:80", "https://:443/y", "http://@/y"} {
		if got, err := canonicalSessionURL(raw, "/tmp/proj"); err == nil {
			t.Fatalf("canonicalSessionURL(%q) = %q, want rejection", raw, got)
		}
	}
}

// TestCanonicalSessionURLRejectsFileQueryFragment covers file URLs carrying
// a query or fragment: they are path metadata, not path content, and must
// be rejected rather than silently collapsed onto the bare path.
func TestCanonicalSessionURLRejectsFileQueryFragment(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"file:///tmp/proj/a.md?bar", "file:///tmp/proj/a.md#frag"} {
		if got, err := canonicalSessionURL(raw, "/tmp/proj"); err == nil {
			t.Fatalf("canonicalSessionURL(%q) = %q, want rejection", raw, got)
		}
	}
}

// TestCanonicalSessionURLFileEscapedSeparators covers encoded separators in
// file URLs: an encoded "%2F" must not change path hierarchy before the
// scope check — the escaped form scopes, then unescapes for storage.
func TestCanonicalSessionURLFileEscapedSeparators(t *testing.T) {
	t.Parallel()
	got, err := canonicalSessionURL("file:///tmp/proj/docs%2Fa.md", "/tmp/proj")
	if err != nil {
		t.Fatalf("canonicalSessionURL escaped slash: %v", err)
	}
	if got != "file:///tmp/proj/docs/a.md" {
		t.Fatalf("canonicalSessionURL escaped slash = %q, want decoded storage form", got)
	}
	if _, err := canonicalSessionURL("file:///tmp%2F..%2Fetc%2Fpasswd", "/tmp/proj"); err == nil {
		t.Fatalf("canonicalSessionURL escaped traversal accepted, want rejection")
	}
}

// TestCanonicalSessionURLRejectsAbsoluteWithoutCWD covers absolute file URLs
// with no session working directory (nil env): with no scope to check
// against, they must be rejected fail-closed, not accepted unchecked.
func TestCanonicalSessionURLRejectsAbsoluteWithoutCWD(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"file:///etc/passwd", "file:///tmp/proj/a.md"} {
		if got, err := canonicalSessionURL(raw, ""); err == nil {
			t.Fatalf("canonicalSessionURL(%q) without cwd = %q, want rejection", raw, got)
		}
	}
}

func TestCanonicalSessionURLNormalizesHTTP(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"HTTPS://X.TEST/":             "https://x.test",
		"https://x.test":              "https://x.test",
		"https://x.test/#frag":        "https://x.test",
		"http://x.test:80/a":          "http://x.test/a",
		"https://x.test:443/a":        "https://x.test/a",
		"https://x.test:8443/a":       "https://x.test:8443/a",
		"HTTP://X.TEST:80/a?b=c#frag": "http://x.test/a?b=c",
	}
	for raw, want := range cases {
		got, err := canonicalSessionURL(raw, "/tmp/proj")
		if err != nil {
			t.Fatalf("canonicalSessionURL(%q): %v", raw, err)
		}
		if got != want {
			t.Fatalf("canonicalSessionURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestCanonicalSessionURLFileScope(t *testing.T) {
	t.Parallel()
	got, err := canonicalSessionURL("docs/x.md", "/tmp/proj")
	if err != nil {
		t.Fatalf("bare path: %v", err)
	}
	if got != "file:///tmp/proj/docs/x.md" {
		t.Fatalf("bare path canonical = %q", got)
	}
	abs, err := canonicalSessionURL("file:///tmp/proj/docs/x.md", "/tmp/proj")
	if err != nil {
		t.Fatalf("file URL: %v", err)
	}
	if abs != got {
		t.Fatalf("bare %q vs file URL %q do not collide", got, abs)
	}
	if _, err := canonicalSessionURL("../escape.md", "/tmp/proj"); err == nil {
		t.Fatalf("out-of-scope bare path accepted")
	}
	if _, err := canonicalSessionURL("file:///etc/passwd", "/tmp/proj"); err == nil {
		t.Fatalf("out-of-scope file URL accepted")
	}
}
