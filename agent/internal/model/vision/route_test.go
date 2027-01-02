package vision

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

func TestResolveVisionRoute(t *testing.T) {
	t.Parallel()
	profile := provider.NewOpenAIProfile("session-model")
	for _, tc := range []struct {
		setting, provider, model string
		off                      bool
	}{
		{"", profile.ID(), "session-model", false},
		{"OFF", "", "", true},
		{"anthropic/claude-x", "anthropic", "claude-x", false},
		{"other-model", profile.ID(), "other-model", false},
		{"/", profile.ID(), "/", false},
		{" off/some-model ", "off", "some-model", false},
	} {
		route := Resolve(profile, tc.setting)
		if route.Provider != tc.provider || route.Model != tc.model || route.disabled != tc.off {
			t.Errorf("Resolve(%q) = %+v, want (%q, %q, %v)", tc.setting, route, tc.provider, tc.model, tc.off)
		}
	}

	t.Run("explicit session route still describes native images", func(t *testing.T) {
		profile := provider.NewOpenAIProfile("gpt-5.2")
		client := llm.NewClient(llm.WithRegistry(profile.Registry()))
		data := []byte{1, 2}
		s := Snapshot{Profile: profile, Route: Resolve(profile, "")}
		if _, _, action := s.Prepare(client, "", data); action != Skip {
			t.Fatalf("native action = %v, want skip", action)
		}
		s.Route = Resolve(profile, profile.Model())
		route, part, action := s.Prepare(client, "", data)
		if action != Describe || route != s.Route || part.Kind != llm.ContentImage || part.Image == nil ||
			part.Image.MediaType != "image/png" || !bytes.Equal(part.Image.Data, data) {
			t.Fatalf("explicit route = %+v, part = %+v, action = %v", route, part, action)
		}
	})

	t.Run("unresolved PDF route defers to provider without effort", func(t *testing.T) {
		profile := provider.NewOpenAIProfile("gpt-5.4")
		client := llm.NewClient(llm.WithRegistry(profile.Registry()))
		s := Snapshot{Profile: profile, Route: Resolve(profile, "missing-provider/model")}
		data := []byte("%PDF-1.4")
		route, part, action := s.Prepare(client, " Application/PDF ", data)
		if action != Describe || route != s.Route || route.Effort(profile, client) != nil {
			t.Fatalf("unresolved route = %+v, action = %v", route, action)
		}
		if part.Kind != llm.ContentDocument || part.Document == nil || part.Document.MediaType != "application/pdf" ||
			part.Document.FileName != "document.pdf" || !bytes.Equal(part.Document.Data, data) {
			t.Fatalf("document part = %+v", part)
		}
		failure := errors.New("provider failure")
		if effort, retry := s.RetrySession(t.Context(), part, failure, false); !retry || effort == nil || *effort != "low" {
			t.Fatalf("session retry = %v, effort = %v", retry, effort)
		}
		if _, retry := s.RetrySession(t.Context(), part, failure, true); retry {
			t.Fatal("already attempted session model would run twice")
		}
	})
}

func TestSideChannelHelpersAndDescribe(t *testing.T) {
	t.Parallel()
	if got := Prompt("  "); !strings.HasSuffix(got, RequestContract) || strings.Count(got, RequestContract) != 1 {
		t.Fatalf("Prompt(blank) = %q", got)
	}
	le := llm.ErrorFromHTTPStatus("openai", 400, "secret echo", nil, nil)
	if FailureCause(errors.New("secret")) != "" || !strings.Contains(FailureCause(le), "openai, status 400") || strings.Contains(FailureCause(le), "secret echo") {
		t.Fatalf("unexpected FailureCause: %q", FailureCause(le))
	}
	res := SideChannelResult{Description: "a chart", Elapsed: 42 * time.Millisecond, Usage: llm.Usage{InputTokens: 10, OutputTokens: 3}, Outcome: SideChannelSuccess}
	if s := FormatSideChannelStats(res); !strings.HasPrefix(s, StatsOpen) || !strings.HasSuffix(s, StatsClose) || !strings.Contains(s, `"usage_available":true`) || !strings.Contains(s, `"elapsed_ms":42`) {
		t.Fatalf("FormatSideChannelStats = %q", s)
	}
	if s := FormatDescriptionSteering("application/pdf", "/tmp/a.pdf", res); !strings.Contains(s, "Document description (from content analysis) for /tmp/a.pdf: a chart") || !strings.Contains(s, StatsOpen) {
		t.Fatalf("FormatDescriptionSteering = %q", s)
	}
	if s := FormatSideChannelStats(SideChannelResult{Elapsed: 5 * time.Millisecond}); !strings.Contains(s, `"usage_available":false`) {
		t.Fatalf("empty stats = %q", s)
	}
	profile := provider.NewOpenAIProfile("gpt-5.2")
	client := llm.NewClient(llm.WithRegistry(profile.Registry()))
	snap := Snapshot{Profile: profile, Route: Resolve(profile, "anthropic/claude-x")}
	got, warnErr := snap.Describe(t.Context(), CallDeps{
		Client: client,
		Now:    func() time.Time { return time.Unix(100, 0) },
		Complete: func(context.Context, *provider.Profile, singlecall.CompleteRequest) (singlecall.Completion, error) {
			return singlecall.Completion{Response: llm.Response{Message: llm.Assistant("described"), Usage: llm.Usage{InputTokens: 7}}}, nil
		},
	}, MediaInput{Data: []byte("png"), MediaType: "image/png", Prompt: "what is this?"})
	if warnErr != nil || got.Outcome != SideChannelSuccess || got.Description != "described" || got.Usage.InputTokens != 7 {
		t.Fatalf("Describe = (%+v, %v)", got, warnErr)
	}
}
