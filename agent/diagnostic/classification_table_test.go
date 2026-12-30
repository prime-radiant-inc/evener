package diagnostic

import (
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// Every keyword the classifier matches on, one message each, with the category
// it must land in. Messages are spelled out rather than taken from the
// implementation's lists, so deleting a keyword fails the row that names it.
// The category is compared by identity (the same Info the classifier builds for
// it), which tells evener configuration apart from a plain evener failure even
// though both carry SourceEvener.
var classificationRows = []struct {
	message string
	source  Source
	want    Info
}{
	{"unknown provider", SourceEvener, evenerConfiguration()},
	{"configuration error", SourceEvener, evenerConfiguration()},
	{"must use provider/model", SourceEvener, evenerConfiguration()},
	{"no model:", SourceEvener, evenerConfiguration()},
	{"rendezvous", SourceHub, hubFailure()},
	{"daemon spawn", SourceHub, hubFailure()},
	{"resume timed out", SourceHub, hubFailure()},
	{"process exited before rendezvous", SourceHub, hubFailure()},
	{"appwire", SourceHub, hubFailure()},
	{"websocket", SourceHub, hubFailure()},
	{"stream failed", SourceHub, hubFailure()},
	{"source not found", SourceHub, hubFailure()},
	{"local daemon unavailable", SourceHub, hubFailure()},
	{"session unavailable", SourceHub, hubFailure()},
	{"provider unavailable", SourceProvider, providerFailure()},
	{"api key", SourceProvider, providerFailure()},
	{"rate limit", SourceProvider, providerFailure()},
	{"quota", SourceProvider, providerFailure()},
	{"unauthorized", SourceProvider, providerFailure()},
	{"invalid_grant", SourceProvider, providerFailure()},
	{"token endpoint", SourceProvider, providerFailure()},
	{"stream ended without", SourceProvider, providerFailure()},
	{"stream error", SourceProvider, providerFailure()},
	{"missing response in finish event", SourceProvider, providerFailure()},
	{"encrypted content is not supported", SourceProvider, providerFailure()},
	{"openai error (status=500): upstream detail", SourceProvider, providerFailure()},
	{"ordinary local failure", SourceEvener, evenerFailure()},
	{"something unexpected blew up", SourceEvener, evenerFailure()},
}

func TestClassifyKeywordTable(t *testing.T) {
	for _, row := range classificationRows {
		t.Run(row.message, func(t *testing.T) {
			if got := Classify(row.message); got != row.want || got.Source != row.source {
				t.Errorf("Classify = %+v, want %+v from %q", got, row.want, row.source)
			}
			// Matching ignores case and surrounding whitespace.
			if got := Classify("  " + strings.ToUpper(row.message) + "\n"); got != row.want {
				t.Errorf("Classify(upper-case, padded) = %+v, want %+v", got, row.want)
			}
			if got := FromError(errors.New(row.message)); got != row.want {
				t.Errorf("FromError(plain error) = %+v, want %+v", got, row.want)
			}
			// A source the classifier does not know falls back to the message.
			if got := defaultForSource(Source("not-a-source"), row.message); got != row.want {
				t.Errorf("defaultForSource(unknown source) = %+v, want %+v", got, row.want)
			}
		})
	}
}

// A structured error's category wins over whatever its message says.
func TestFromErrorStructuredCategoryIgnoresMessage(t *testing.T) {
	for _, row := range classificationRows {
		if got := FromError(&llm.ConfigurationError{Message: row.message}); got != evenerConfiguration() {
			t.Errorf("FromError(ConfigurationError %q) = %+v, want the configuration category", row.message, got)
		}
		if got := FromError(llm.ErrorFromHTTPStatus("scripted", 500, row.message, nil, nil)); got != providerFailure() {
			t.Errorf("FromError(provider error %q) = %+v, want the provider category", row.message, got)
		}
	}
}

// An explicit source is authoritative over the message. Sources are matched
// ignoring case and surrounding whitespace; one that is not recognized is
// ignored and the message decides.
func TestFromFieldsSourceOverrideTable(t *testing.T) {
	for _, row := range []struct {
		source  string
		message string
		want    Info
	}{
		{"provider", "ordinary local failure", providerFailure()},
		{"evener", "unknown provider", evenerConfiguration()},
		{"evener", "ordinary local failure", evenerFailure()},
		{"evener", "rate limit", evenerFailure()},
		{"hub", "ordinary local failure", hubFailure()},
		{"ui", "ordinary local failure", defaultForSource(SourceUI, "")},
		{"hook", "rate limit", defaultForSource(SourceHook, "")},
		{"mcp", "ordinary local failure", mcpFailure()},
		{"mcp", "401 unauthorized", mcpFailure()},
		{"  HUB ", "ordinary local failure", hubFailure()},
		{"not a source", "rate limit", providerFailure()},
		{"", "rendezvous", hubFailure()},
	} {
		if got := FromFields(row.source, "", "", row.message); got != row.want {
			t.Errorf("FromFields(%q, %q) = %+v, want %+v", row.source, row.message, got, row.want)
		}
		got := FromFields(row.source, "  custom title  ", "  custom hint  ", row.message)
		if got.Source != row.want.Source || got.Title != "custom title" || got.Hint != "custom hint" {
			t.Errorf("FromFields(%q, %q) with overrides = %+v, want source %q and the trimmed overrides", row.source, row.message, got, row.want.Source)
		}
	}
}

// Each declared source has its own attribution, distinct from the others.
func TestDefaultForSourceAttributesEveryDeclaredSource(t *testing.T) {
	seen := map[Info]Source{}
	for _, source := range []Source{SourceProvider, SourceEvener, SourceHub, SourceUI, SourceHook, SourceMCP} {
		got := defaultForSource(source, "")
		if got.Source != source || got.Title == "" || got.Hint == "" {
			t.Errorf("defaultForSource(%q) = %+v", source, got)
		}
		if other, dup := seen[got]; dup {
			t.Errorf("defaultForSource(%q) is the same diagnostic as %q", source, other)
		}
		seen[got] = source
	}
}
