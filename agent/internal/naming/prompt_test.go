package naming

import (
	"strings"
	"testing"
)

func TestNormalizeSessionNameSource(t *testing.T) {
	t.Parallel()
	// Compaction source preserved.
	if got := NormalizeSource(SourceCompaction); got != SourceCompaction {
		t.Fatalf("got %q, want %q", got, SourceCompaction)
	}
	// Whitespace-trimmed compaction source.
	if got := NormalizeSource("  " + SourceCompaction + "  "); got != SourceCompaction {
		t.Fatalf("got %q, want %q", got, SourceCompaction)
	}
	// Unknown source defaults to prompt.
	if got := NormalizeSource("unknown"); got != SourcePrompt {
		t.Fatalf("got %q, want %q", got, SourcePrompt)
	}
	// Empty source defaults to prompt.
	if got := NormalizeSource(""); got != SourcePrompt {
		t.Fatalf("got %q, want %q", got, SourcePrompt)
	}
}

func TestTrimForSessionNamer(t *testing.T) {
	t.Parallel()
	// Short text — returned as-is.
	short := "hello world"
	if got := trimForSessionNamer(short); got != short {
		t.Fatalf("got %q, want %q", got, short)
	}

	// Long text — truncated.
	long := strings.Repeat("x", 5000)
	got := trimForSessionNamer(long)
	if !strings.HasPrefix(got, long[:4000]) || len(got) <= 4000 || len(got) >= len(long) {
		t.Fatal("expected truncated suffix")
	}
}

func TestSanitizeSessionName(t *testing.T) {
	t.Parallel()
	// Empty string.
	if got := sanitizeSessionName(""); got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
	// Normal name — kept as-is.
	if got := sanitizeSessionName("My Session"); got != "My Session" {
		t.Fatalf("got %q, want 'My Session'", got)
	}
	// Name with surrounding quotes/punctuation — trimmed.
	if got := sanitizeSessionName(`"Hello"`); got == "" {
		t.Fatal("expected non-empty after trimming quotes")
	}
}

func TestSessionNameSchema(t *testing.T) {
	t.Parallel()
	schema := sessionNameSchema()
	if schema["type"] != "object" {
		t.Fatalf("type = %v, want object", schema["type"])
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatal("properties is not a map")
	}
	nameProp, ok := props["name"].(map[string]any)
	if !ok {
		t.Fatal("name property is not a map")
	}
	if nameProp["type"] != "string" {
		t.Fatalf("name type = %v, want string", nameProp["type"])
	}
}

func TestSessionNamerUserPrompt(t *testing.T) {
	t.Parallel()
	const text, title = "opaque-input-33", "opaque-title-71"
	initial := sessionNamerUserPrompt(SourcePrompt, text, "")
	firstFold := sessionNamerUserPrompt(SourceCompaction, text, "")
	refresh := sessionNamerUserPrompt(SourceCompaction, text, title)
	if initial == firstFold || !strings.HasSuffix(initial, "\n\n"+text) || !strings.HasSuffix(firstFold, "\n\n"+text) {
		t.Fatalf("expected distinct source instructions followed by input: %q, %q", initial, firstFold)
	}
	if strings.Count(firstFold, "\n\n") != 1 || !strings.HasSuffix(refresh, title+"\n\n"+text) || strings.Count(refresh, title) != 1 {
		t.Fatalf("current title should appear only on refresh: %q, %q", firstFold, refresh)
	}
}

func TestS2Cov_SanitizeSessionName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, want string
	}{
		{"  Fix Flaky Test  ", "Fix Flaky Test"},
		{`"Quoted Title"`, "Quoted Title"},
		{`" "0`, "0"},
		{"Trailing Punctuation!!!", "Trailing Punctuation"},
		{"0`!", "0"},
		{"a  b   c", "a b c"},
		{strings.Repeat("A", 80), strings.Repeat("A", sessionNameMaxRunes)},
		{strings.Repeat("0", sessionNameMaxRunes-1) + "`0", strings.Repeat("0", sessionNameMaxRunes-1)},
	}
	for _, tc := range cases {
		if got := sanitizeSessionName(tc.in); got != tc.want {
			t.Fatalf("sanitizeSessionName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestS2Cov_TrimForSessionNamer(t *testing.T) {
	t.Parallel()
	if got := trimForSessionNamer("  short  "); got != "short" {
		t.Fatalf("short = %q, want short", got)
	}
	long := strings.Repeat("界", 5000)
	got := trimForSessionNamer(long)
	if !strings.HasPrefix(got, strings.Repeat("界", 4000)+"\n") {
		t.Fatal("expected a marker after the first 4000 runes")
	}
	if len([]rune(got)) != 4015 {
		t.Fatalf("truncated length = %d runes", len([]rune(got)))
	}
}

func TestS2Cov_SessionNameSourceLabel(t *testing.T) {
	t.Parallel()
	if got := NormalizeSource(SourceCompaction); got != "compaction" {
		t.Fatalf("compaction label = %q", got)
	}
	if got := NormalizeSource(SourcePrompt); got != "prompt" {
		t.Fatalf("prompt label = %q", got)
	}
	if got := NormalizeSource("anything-else"); got != "prompt" {
		t.Fatalf("default label = %q, want prompt", got)
	}
}
