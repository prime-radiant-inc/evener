package hub

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestNormalizeThreadListStatusFilter(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"active", appwire.ThreadStatusActive},
		{"ACTIVE", appwire.ThreadStatusActive},
		{"notloaded", appwire.ThreadStatusNotLoaded},
		{"systemerror", appwire.ThreadStatusSystemError},
		{"  CuStOm  ", "custom"},
	} {
		if got := normalizeThreadListStatusFilter(tc.in); got != tc.want {
			t.Errorf("normalizeThreadListStatusFilter(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestThreadListSourceIDPrefersTheRowThenItsRefThenTheDefault(t *testing.T) {
	thread := appwire.Thread{
		ID: "id", SessionID: "session", Source: "fallback",
		Evener: appwire.EvenerThread{Ref: appwire.Ref{SourceID: "refsource", ThreadID: "id"}.String()},
	}
	if got := threadListSourceID("default", thread); got != "fallback" {
		t.Fatalf("source with a Source field = %q, want fallback", got)
	}
	thread.Source = ""
	if got := threadListSourceID("default", thread); got != "refsource" {
		t.Fatalf("source from the ref = %q, want refsource", got)
	}
	thread.Evener.Ref = "bad"
	if got := threadListSourceID("default", thread); got != "default" {
		t.Fatalf("source with an unparseable ref = %q, want default", got)
	}
}

func TestThreadListSourceSelection(t *testing.T) {
	params := appwire.ThreadListParams{SourceIDs: []string{"a", "b"}}
	if !sourceAllowedForList("a", params) || sourceAllowedForList("c", params) {
		t.Fatal("a named source list must allow exactly its members")
	}
	if !sourceAllowedForList("c", appwire.ThreadListParams{}) {
		t.Fatal("an empty source list must allow every source")
	}
	if !sourceExplicitlyRequestedForList("b", params) || sourceExplicitlyRequestedForList("c", params) {
		t.Fatal("explicit requests must match exactly the named sources")
	}
	if sourceExplicitlyRequestedForList("c", appwire.ThreadListParams{}) {
		t.Fatal("an empty source list requests no source explicitly")
	}
	if got := threadListSourceKey("local", "id"); got != (appwire.Ref{SourceID: "local", ThreadID: "id"}).String() {
		t.Fatalf("source key = %q", got)
	}
	if got := threadListSourceKey("local", ""); got != "" {
		t.Fatalf("source key without a thread id = %q, want empty", got)
	}
}

func TestAppThreadMatchesFiltersAndSearchesRowText(t *testing.T) {
	thread := appwire.Thread{
		ID: "id", SessionID: "sid", Name: "Name", Preview: "Preview", CWD: "/work", Path: "/path",
		ModelProvider: "Provider", Source: "local",
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Profile: "Profile"},
	}
	for _, tc := range []struct {
		name   string
		params appwire.ThreadListParams
		want   bool
	}{
		{"no filter", appwire.ThreadListParams{}, true},
		{"search, source and status together", appwire.ThreadListParams{SearchTerm: "preview", SourceIDs: []string{"local"}, Statuses: []string{"ACTIVE"}}, true},
		{"search matches the profile", appwire.ThreadListParams{SearchTerm: "profile"}, true},
		{"search ignores case and padding", appwire.ThreadListParams{SearchTerm: "  PREVIEW "}, true},
		{"search misses", appwire.ThreadListParams{SearchTerm: "absent-suffix"}, false},
		{"other status", appwire.ThreadListParams{Statuses: []string{"idle"}}, false},
		{"other source", appwire.ThreadListParams{SourceIDs: []string{"remote"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := appThreadMatches(thread, tc.params); got != tc.want {
				t.Fatalf("appThreadMatches = %v, want %v", got, tc.want)
			}
		})
	}
}
