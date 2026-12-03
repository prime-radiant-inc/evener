package main

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/llm"
)

// altProviderConfig adds a second, credentialed instance that resolves the
// Copilot account's missing model through static metadata alone.
const altProviderConfig = "[providers.alt]\nbase = \"openai-compatible\"\napi_key = \"alt-key\"\nbase_url = \"http://alt.test.invalid/v1\"\n"

const haikuOnlyRoster = `{"data":[
 {"id":"claude-haiku-5.5","supported_endpoints":["/v1/messages"],"capabilities":{"family":"claude"}}
]}`

// TestBuildInitialProfileAbsentModelNamesAlternatives pins that the
// authoritative-roster refusal carries the configured alternative instance and
// renders it as <instance>/<model>, after still exactly one listing fetch.
func TestBuildInitialProfileAbsentModelNamesAlternatives(t *testing.T) {
	t.Parallel()
	client, ctx, hits := serveCopilotClientConfig(t, haikuOnlyRoster, http.StatusOK, altProviderConfig)
	_, _, err := buildInitialProfile(ctx, client, cmdutil.ModelRef{Provider: "work", Model: "gpt-5.6-sol"}, "", profileLaunch{})

	var absent *llm.ModelNotAvailableError
	if !errors.As(err, &absent) {
		t.Fatalf("error = %v, want a typed available-models error", err)
	}
	if !slices.Contains(absent.Alternatives, "alt") {
		t.Fatalf("alternatives = %v, want the configured alt instance", absent.Alternatives)
	}
	wantRef := cmdutil.ModelRef{Provider: "alt", Model: "gpt-5.6-sol"}.Qualified()
	if !strings.Contains(err.Error(), wantRef) {
		t.Fatalf("error = %q, want it to name %s", err.Error(), wantRef)
	}
	if *hits != 1 {
		t.Fatalf("listing fetches = %d, want 1", *hits)
	}
}

// TestBuildInitialProfileResumeModelHint pins the resume-only hint: an
// explicit --model refused as unavailable names the saved provider/model to
// reuse by omitting --model, while a same-provider selection and an ordinary
// resume stay unchanged.
func TestBuildInitialProfileResumeModelHint(t *testing.T) {
	t.Parallel()

	t.Run("different saved provider adds the hint", func(t *testing.T) {
		t.Parallel()
		client, ctx, hits := serveCopilotClientConfig(t, haikuOnlyRoster, http.StatusOK, altProviderConfig)
		ref := cmdutil.ModelRef{Provider: "work", Model: "gpt-5.6-sol"}
		_, _, err := buildInitialProfile(ctx, client, ref, "", profileLaunch{
			resuming: true, selectedModel: true, resumeProvider: "saved", resumeModel: "old-model",
		})
		if err == nil {
			t.Fatal("explicit selection of an absent model = nil error")
		}
		wantRef := cmdutil.ModelRef{Provider: "saved", Model: "old-model"}.Qualified()
		if !strings.Contains(err.Error(), wantRef) {
			t.Fatalf("error = %q, want the saved provider/model hint", err.Error())
		}
		if !strings.Contains(err.Error(), "--model") {
			t.Fatalf("error = %q, want the omit-flag hint", err.Error())
		}
		if *hits != 1 {
			t.Fatalf("listing fetches = %d, want 1", *hits)
		}
	})

	t.Run("same saved provider adds no hint", func(t *testing.T) {
		t.Parallel()
		client, ctx, _ := serveCopilotClientConfig(t, haikuOnlyRoster, http.StatusOK, altProviderConfig)
		ref := cmdutil.ModelRef{Provider: "work", Model: "gpt-5.6-sol"}
		_, _, err := buildInitialProfile(ctx, client, ref, "", profileLaunch{
			resuming: true, selectedModel: true, resumeProvider: "work", resumeModel: "old-model",
		})
		if err == nil {
			t.Fatal("explicit selection of an absent model = nil error")
		}
		savedRef := cmdutil.ModelRef{Provider: "work", Model: "old-model"}.Qualified()
		if strings.Contains(err.Error(), savedRef) {
			t.Fatalf("error = %q, must not name the saved same-provider model", err.Error())
		}
	})

	t.Run("ordinary resume reopens the saved model", func(t *testing.T) {
		t.Parallel()
		client, ctx, hits := serveCopilotClientConfig(t, haikuOnlyRoster, http.StatusOK, altProviderConfig)
		ref := cmdutil.ModelRef{Provider: "work", Model: "old-model"}
		profile, _, err := buildInitialProfile(ctx, client, ref, "", profileLaunch{
			resuming: true, resumeProvider: "work", resumeModel: "old-model",
		})
		if err != nil {
			t.Fatalf("ordinary resume: %v", err)
		}
		if profile == nil || profile.Model() != "old-model" {
			t.Fatalf("profile = %+v, want the saved work/old-model", profile)
		}
		if *hits != 1 {
			t.Fatalf("listing fetches = %d, want 1", *hits)
		}
	})
}
