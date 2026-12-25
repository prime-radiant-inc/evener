package plugins

import (
	"encoding/json"
	"testing"
)

func TestSource_UnmarshalObjectForms(t *testing.T) {
	cases := map[string]Source{
		`{"source":"github","repo":"o/r"}`:                           {Kind: SourceGitHub, Repo: "o/r"},
		`{"source":"url","url":"https://x/y.git"}`:                   {Kind: SourceURL, URL: "https://x/y.git"},
		`{"source":"directory","path":"/abs"}`:                       {Kind: SourceDirectory, Path: "/abs"},
		`{"source":"git-subdir","url":"https://x.git","path":"a/b"}`: {Kind: SourceGitSubdir, URL: "https://x.git", Path: "a/b"},
	}
	for in, want := range cases {
		var s Source
		if err := json.Unmarshal([]byte(in), &s); err != nil {
			t.Fatalf("Unmarshal(%s): %v", in, err)
		}
		if s != want {
			t.Errorf("Unmarshal(%s) = %+v, want %+v", in, s, want)
		}
	}
}

func TestSource_UnmarshalStringForm(t *testing.T) {
	var s Source
	if err := json.Unmarshal([]byte(`"./plugins/widget"`), &s); err != nil {
		t.Fatalf("Unmarshal string: %v", err)
	}
	if s.Kind != SourceDirectory || s.Path != "./plugins/widget" || !s.Rel {
		t.Fatalf("string source = %+v, want directory/rel", s)
	}
}

func TestSource_MarshalWritesCanonicalKind(t *testing.T) {
	b, _ := json.Marshal(Source{Kind: SourceURL, URL: "https://x/y.git"})
	if got := string(b); got == `{"source":"git","url":"https://x/y.git"}` || !json.Valid(b) {
		t.Fatalf("marshalled = %s", got)
	}
	var round Source
	json.Unmarshal(b, &round)
	if round.Kind != SourceURL {
		t.Fatalf("round-trip kind = %q", round.Kind)
	}
}

func TestSource_UnmarshalRejectsUnknownKind(t *testing.T) {
	for _, in := range []string{`{"source":"bogus"}`, `{"source":"git"}`} {
		var s Source
		if err := json.Unmarshal([]byte(in), &s); err == nil {
			t.Fatalf("Unmarshal(%s) accepted unknown source kind; want error", in)
		}
	}
}

func TestSource_UnmarshalRejectsMalformedJSON(t *testing.T) {
	for _, in := range []string{`"unterminated`, `{`, `{"source":`, `{"source":"github","repo":123}`} {
		var s Source
		if err := s.UnmarshalJSON([]byte(in)); err == nil {
			t.Fatalf("UnmarshalJSON(%s) accepted malformed input; want error", in)
		}
	}
}

// The remote a source is cloned from: github names a repository, url and
// git-subdir carry their own, and a directory or relative source has none.
func TestGitRemoteURL(t *testing.T) {
	cases := []struct {
		src  Source
		want string
	}{
		{Source{Kind: SourceGitHub, Repo: "acme/widget"}, "https://github.com/acme/widget.git"},
		{Source{Kind: SourceURL, URL: "https://example.com/w.git"}, "https://example.com/w.git"},
		{Source{Kind: SourceGitSubdir, URL: "https://example.com/m.git", Path: "p"}, "https://example.com/m.git"},
		{Source{Kind: SourceDirectory, Path: "/abs"}, ""},
		{Source{Kind: SourceDirectory, Path: "./rel", Rel: true}, ""},
	}
	for _, c := range cases {
		if got := gitRemoteURL(c.src); got != c.want {
			t.Errorf("gitRemoteURL(%+v) = %q, want %q", c.src, got, c.want)
		}
	}
}

func TestSource_RelSurvivesRoundTrip(t *testing.T) {
	in := Source{Kind: SourceDirectory, Path: "./plugins/widget", Rel: true}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out Source
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out != in {
		t.Fatalf("round-trip = %+v, want %+v", out, in)
	}
}
