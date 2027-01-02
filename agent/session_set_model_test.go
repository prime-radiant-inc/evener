package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// unknownInstanceResolver mirrors the production resolver's behavior for an
// unknown instance ref: it returns an error naming the configured instances.
func unknownInstanceResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 && parts[0] == "openai" {
		return NewOpenAIProfile(parts[1]), nil
	}
	return nil, fmt.Errorf("unknown instance %q; configured instances: openai", ref)
}

// fakeEnumerableAdapter is a fakeAdapter that serves a fixed live listing,
// standing in for a provider instance whose models can be live-enumerated
// (mirrors an API-key-backed instance in production).
type fakeEnumerableAdapter struct {
	fakeAdapter
	models []registry.Model
}

func (a *fakeEnumerableAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	_ = ctx
	return a.models, nil
}

// newFakeEnumerableAdapter serves a live listing of the given ids under name.
func newFakeEnumerableAdapter(name string, ids ...string) *fakeEnumerableAdapter {
	models := make([]registry.Model, len(ids))
	for i, id := range ids {
		models[i] = registry.Model{ID: id}
	}
	a := &fakeEnumerableAdapter{models: models}
	a.name = name
	return a
}

// codexProfile is a profile on the Codex instance for model, built the way a
// model switch builds one: an id off the allowlist does not resolve, and
// WithModel keeps it verbatim so the membership check is what reports it.
func codexProfile(t *testing.T, model string) *provider.Profile {
	t.Helper()
	p, err := provider.Resolve(provider.EmbeddedRegistry(), "openai-codex/gpt-5.6")
	if err != nil {
		t.Fatalf("resolve openai-codex: %v", err)
	}
	return p.WithModel(model)
}

// TestValidateModelSwitchMembership_ServabilityRunsBeforeMembership pins spec
// §7.3: a reference the registry refuses outright — the Codex transport is the
// only place an id can fail to resolve — is refused with the resolver's own
// error naming the allowlist, even when the listing (incorrectly, for test
// purposes) carries the requested model. An allowlisted id on the same
// instance still passes.
func TestValidateModelSwitchMembership_ServabilityRunsBeforeMembership(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	listing := llm.ModelListing{Live: true, Models: []registry.Resolved{
		{ModelID: "gpt-5.6-mini"},
		{ModelID: "gpt-5.6"},
	}}

	err := validateModelSwitchMembership(client, codexProfile(t, "gpt-5.6-mini"), listing)
	if err == nil {
		t.Fatal("a model off the Codex allowlist = nil error, want non-nil")
	}
	if !strings.Contains(err.Error(), "gpt-5.6-mini") {
		t.Fatalf("error = %q, want it to name gpt-5.6-mini", err.Error())
	}
	for _, want := range []string{"gpt-5.6-luna", "gpt-5.6-sol", "gpt-5.6-terra"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to name allowlisted slug %q", err.Error(), want)
		}
	}

	if err := validateModelSwitchMembership(client, codexProfile(t, "gpt-5.6"), listing); err != nil {
		t.Fatalf("an allowlisted Codex model must pass: %v", err)
	}
}

// TestValidateModelSwitchMembership_RegistryOnlyListingAcceptsEveryID pins
// spec §8.1: a listing the instance could not fetch live is not evidence of
// absence, so membership is not enforced against it.
func TestValidateModelSwitchMembership_RegistryOnlyListingAcceptsEveryID(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	listing := llm.ModelListing{Models: []registry.Resolved{{ModelID: "gpt-5.5"}}}
	if err := validateModelSwitchMembership(client, NewOpenAIProfile("gpt-9.9-unlisted"), listing); err != nil {
		t.Fatalf("registry-only listing must accept any resolvable id: %v", err)
	}
}

// authoritativeMembershipClient builds a client whose "copilot-plan" instance
// is account-owned and whose "gateway" instance is not. Both carry one static
// row so the servability check resolves before membership is judged.
func authoritativeMembershipClient(t *testing.T) (*llm.Client, *provider.Profile, *provider.Profile) {
	t.Helper()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"copilot-plan": {
				Base:      "github-copilot",
				Protocol:  registry.ProtocolOpenAIChat,
				Transport: registry.Transport{Auth: registry.AuthOAuthGitHubCopilot},
				Models:    map[string]registry.Model{"gpt-5.6-sol": {ID: "gpt-5.6-sol"}},
			},
			"gateway": {
				Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
				APIKey:    "test-key",
				Transport: registry.Transport{Auth: registry.AuthBearer, BaseURL: "https://gw.example.com/v1"},
				Models:    map[string]registry.Model{"gpt-5.5": {ID: "gpt-5.5"}},
			},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	copilot, err := provider.Resolve(r, "copilot-plan/gpt-5.6-sol")
	if err != nil {
		t.Fatalf("copilot profile: %v", err)
	}
	gateway, err := provider.Resolve(r, "gateway/gpt-5.5")
	if err != nil {
		t.Fatalf("gateway profile: %v", err)
	}
	return llm.NewClient(llm.WithRegistry(r)), copilot, gateway
}

// TestValidateModelSwitchMembership_AuthoritativeEmptyRosterRejects pins the
// account roster rule at the switch: a successful answer with no usable row
// is proof the target is unavailable, so the switch must not be accepted. A
// failed fetch and a non-authoritative listing stay fail-open.
func TestValidateModelSwitchMembership_AuthoritativeEmptyRosterRejects(t *testing.T) {
	t.Parallel()
	client, copilot, gateway := authoritativeMembershipClient(t)
	if !client.CanServe(copilot.ID(), copilot.Model()) {
		t.Fatal("fixture precondition: the copilot model must resolve")
	}
	if !client.CanServe(gateway.ID(), gateway.Model()) {
		t.Fatal("fixture precondition: the gateway model must resolve")
	}

	err := validateModelSwitchMembership(client, copilot, llm.ModelListing{Live: true})
	if err == nil {
		t.Fatal("authoritative empty roster accepted the switch, want a refusal")
	}

	if err := validateModelSwitchMembership(client, copilot, llm.ModelListing{
		Models: []registry.Resolved{{ModelID: gateway.Model()}},
	}); err != nil {
		t.Fatalf("a failed roster fetch is not evidence of absence: %v", err)
	}
	if err := validateModelSwitchMembership(client, gateway, llm.ModelListing{
		Live:   true,
		Models: []registry.Resolved{{ModelID: gateway.Model()}},
	}); err != nil {
		t.Fatalf("a non-authoritative listing is not evidence of absence: %v", err)
	}
}

// documentTurn and audioTurn build a user-role Turn carrying a document (or
// audio) ContentPart directly, so unrepresentable-history tests don't depend
// on the tool path that produces these parts in production.
func documentTurn() schema.Turn {
	return schema.NewTurn(schema.TurnUserInput, llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{
			{Kind: llm.ContentDocument, Document: &llm.DocumentData{Data: []byte("pdf-bytes"), MediaType: "application/pdf"}},
		},
	})
}

// urlDocumentTurn builds a user-role Turn carrying a document part with a
// source URL and no bytes, for targets whose wire has no URL file mechanism.
func urlDocumentTurn() schema.Turn {
	return schema.NewTurn(schema.TurnUserInput, llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{
			{Kind: llm.ContentDocument, Document: &llm.DocumentData{URL: "https://example.com/doc.pdf", MediaType: "application/pdf"}},
		},
	})
}

func audioTurn() schema.Turn {
	return schema.NewTurn(schema.TurnUserInput, llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{
			{Kind: llm.ContentAudio, Audio: &llm.AudioData{Data: []byte("wav-bytes"), MediaType: "audio/wav"}},
		},
	})
}

// Google and Chat Completions carry user documents, but not assistant
// documents. Both unsupported cases reject the switch.
func TestSetModel_DocumentInHistory_RejectedForUnsupportedTargetsAndRoles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		target string
		role   llm.Role
	}{
		{"google/gemini-3-pro", llm.RoleAssistant},
		{"kimi/kimi-k3", llm.RoleAssistant},
	}
	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t,
				withProfile(NewOpenAIProfile("gpt-5.4")),
				withAdapter(&fakeAdapter{name: "openai"}),
				withAdapter(&fakeAdapter{name: "anthropic"}),
				withAdapter(&fakeAdapter{name: "google"}),
				withAdapter(&fakeAdapter{name: "kimi"}),
				withConfig(SessionConfig{
					ResolveProfile: testResolver,
					testOnly:       testConfig{skipGitSnapshot: true},
				}),
			)
			msg := documentTurn().Message
			msg.Role = tc.role
			kind := schema.TurnUserInput
			if tc.role == llm.RoleAssistant {
				kind = schema.TurnAssistant
			}
			sess.appendTurn(kind, msg)

			err := sess.SetModel("", tc.target)
			if err == nil {
				t.Fatalf("SetModel(%q) with %s document in history = nil error, want non-nil", tc.target, tc.role)
			}
			if !strings.Contains(err.Error(), "document") {
				t.Fatalf("error = %q, want it to name the document kind", err.Error())
			}
		})
	}
}

func TestSetModel_DocumentInHistory_AcceptedForGoogleTarget(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "google"}),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnUserInput, documentTurn().Message)
	beforeLen := len(sess.history)
	before := mustJSON(t, sess.history)

	if err := sess.SetModel("", "google/gemini-2.5-flash"); err != nil {
		t.Fatalf("SetModel Google target with user document in history: %v", err)
	}
	profile := sess.currentProfile()
	doc := documentTurn().Message.Content[0].Document
	if profile.ID() != "google" || profile.Model() != "gemini-2.5-flash" || !profile.AcceptsDocumentInput(doc) {
		t.Fatalf("switched profile = %s/%s, accepts documents = %v", profile.ID(), profile.Model(), profile.AcceptsDocumentInput(doc))
	}
	if len(sess.history) != beforeLen+1 {
		t.Fatalf("history length = %d, want %d existing turns plus one model-switch marker", len(sess.history), beforeLen)
	}
	after := mustJSON(t, sess.history[:beforeLen])
	if before != after {
		t.Fatal("model switch changed existing history or document bytes")
	}
}

// TestSetModel_DocumentInHistory_AcceptedForResponsesTarget verifies (d): the
// same history containing a document is accepted for an openai Responses
// target, which carries documents.
func TestSetModel_DocumentInHistory_AcceptedForResponsesTarget(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withConfig(SessionConfig{
			testOnly: testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnUserInput, documentTurn().Message)

	if err := sess.SetModel("", "gpt-4.1-mini"); err != nil {
		t.Fatalf("SetModel same-provider (Responses) switch with document in history: %v", err)
	}
}

// TestSetModel_DocumentInHistory_AcceptedForAnthropicTarget verifies the
// counterpart of (c) for the Anthropic protocol: once the Anthropic builder
// writes a document content block (#4209), a document in history switches into
// an Anthropic-family target instead of being refused.
func TestSetModel_DocumentInHistory_AcceptedForAnthropicTarget(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnUserInput, documentTurn().Message)

	if err := sess.SetModel("", "anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel cross-provider (Anthropic) switch with document in history: %v", err)
	}
}

// TestSetModel_DocumentInHistory_AcceptedForChatTarget verifies the
// counterpart for the Chat Completions protocol: once the Chat builder writes
// a file part (#5472), a document in history switches into an openai-compat
// target instead of being refused.
func TestSetModel_DocumentInHistory_AcceptedForChatTarget(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "kimi"}),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnUserInput, documentTurn().Message)

	if err := sess.SetModel("", "kimi/kimi-k3"); err != nil {
		t.Fatalf("SetModel openai-compat (Chat) switch with document in history: %v", err)
	}
}

// TestSetModel_UrlOnlyDocumentInHistory_RejectedForChatTarget pins the
// payload boundary of the Chat flip: the Chat builder carries inline bytes
// only (base64 file_data; chat has no URL file mechanism), so a URL-only
// user document must still count as unrepresentable and refuse the switch —
// accepting it would let every subsequent request silently omit the PDF.
func TestSetModel_UrlOnlyDocumentInHistory_RejectedForChatTarget(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "kimi"}),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnUserInput, urlDocumentTurn().Message)

	err := sess.SetModel("", "kimi/kimi-k3")
	if err == nil {
		t.Fatal("SetModel(\"kimi/kimi-k3\") with URL-only user document in history = nil error, want non-nil")
	}
	if !strings.Contains(err.Error(), "document") {
		t.Fatalf("error = %q, want it to name the document kind", err.Error())
	}
}

// TestSetModel_AudioInHistory_RejectedForAllTargetsIncludingResponses verifies
// (e): audio in history is rejected for anthropic-family, google,
// openai-compat, AND openai Responses targets.
func TestSetModel_AudioInHistory_RejectedForAllTargetsIncludingResponses(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name   string
		target string
	}
	cases := []testCase{
		{"anthropic-family", "anthropic/claude-opus-4-6"},
		{"google", "google/gemini-3-pro"},
		{"openai-compat", "kimi/kimi-k3"},
		{"openai-responses-same-provider", "gpt-4.1-mini"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t,
				withProfile(NewOpenAIProfile("gpt-5.4")),
				withAdapter(&fakeAdapter{name: "openai"}),
				withAdapter(&fakeAdapter{name: "anthropic"}),
				withAdapter(&fakeAdapter{name: "google"}),
				withAdapter(&fakeAdapter{name: "kimi"}),
				withConfig(SessionConfig{
					ResolveProfile: testResolver,
					testOnly:       testConfig{skipGitSnapshot: true},
				}),
			)
			sess.appendTurn(schema.TurnUserInput, audioTurn().Message)

			err := sess.SetModel("", tc.target)
			if err == nil {
				t.Fatalf("SetModel(%q) with audio in history = nil error, want non-nil", tc.target)
			}
			if !strings.Contains(err.Error(), "audio") {
				t.Fatalf("error = %q, want it to name the audio kind", err.Error())
			}
		})
	}
}

// unrepresentableTargetResolver resolves the anthropic-builder targets whose
// misclassification was the bricking bug the unification fix closes:
// kimi-anthropic and minimax both route through the anthropic request builder,
// which hard-errors on document/audio. Before the fix,
// unrepresentableContentKinds' hand-maintained anthropic branch omitted both, so
// a switch into them with a document or audio already in history passed the
// preflight and then hard-failed at every subsequent turn — a bricked session.
func unrepresentableTargetResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return nil, nil
	}
	provider := strings.ToLower(parts[0])
	model := parts[1]
	switch provider {
	case "openai":
		return NewOpenAIProfile(model), nil
	case "kimi-anthropic":
		return newKimiAnthropicProfile(model), nil
	case "minimax":
		return newMiniMaxProfile(model), nil
	}
	return nil, nil
}

// TestSetModel_DocumentInHistory_RejectedForNewlyClassifiedTargets is the
// TestSetModel_DocumentInHistory_AcceptedForAnthropicBuilderTargets is the
// counterpart of the old bricking guard: kimi-anthropic and minimax route
// through the Anthropic builder, which now writes a document content block
// (#4209), so a document in history switches cleanly instead of being refused.
// Audio stays rejected for both (TestSetModel_AudioInHistory_
// RejectedForAnthropicBuilderTargets).
func TestSetModel_DocumentInHistory_AcceptedForAnthropicBuilderTargets(t *testing.T) {
	t.Parallel()
	targets := []string{
		"kimi-anthropic/kimi-k3",
		"minimax/MiniMax-M2.7",
	}
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t,
				withProfile(NewOpenAIProfile("gpt-5.4")),
				withAdapter(&fakeAdapter{name: "openai"}),
				withAdapter(&fakeAdapter{name: "kimi-anthropic"}),
				withAdapter(&fakeAdapter{name: "minimax"}),
				withConfig(SessionConfig{
					ResolveProfile: unrepresentableTargetResolver,
					testOnly:       testConfig{skipGitSnapshot: true},
				}),
			)
			sess.appendTurn(schema.TurnUserInput, documentTurn().Message)

			if err := sess.SetModel("", target); err != nil {
				t.Fatalf("SetModel(%q) with document in history: %v, want nil (the Anthropic builder now carries documents)", target, err)
			}
		})
	}
}

// TestSetModel_AudioInHistory_RejectedForAnthropicBuilderTargets verifies the
// same unification for audio: kimi-anthropic and minimax route through the
// anthropic builder, which hard-errors on audio, so an audio part in history
// must reject the switch (was silently allowed → bricked session before the fix).
func TestSetModel_AudioInHistory_RejectedForAnthropicBuilderTargets(t *testing.T) {
	t.Parallel()
	targets := []string{"kimi-anthropic/kimi-k3", "minimax/MiniMax-M2.7"}
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t,
				withProfile(NewOpenAIProfile("gpt-5.4")),
				withAdapter(&fakeAdapter{name: "openai"}),
				withConfig(SessionConfig{
					ResolveProfile: unrepresentableTargetResolver,
					testOnly:       testConfig{skipGitSnapshot: true},
				}),
			)
			sess.appendTurn(schema.TurnUserInput, audioTurn().Message)

			err := sess.SetModel("", target)
			if err == nil {
				t.Fatalf("SetModel(%q) with audio in history = nil error, want non-nil (was bricking before fix)", target)
			}
			if !strings.Contains(err.Error(), "audio") {
				t.Fatalf("error = %q, want it to name the audio kind", err.Error())
			}
		})
	}
}

// rejectionTestResolver behaves like testResolver for the anthropic/google
// instances the byte-identical rejection test configures, but — like
// unknownInstanceResolver — returns an error naming the configured instances
// for any other prefix, so an unknown-instance switch actually rejects
// instead of silently falling through to a same-provider WithModel.
func rejectionTestResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 {
		switch strings.ToLower(parts[0]) {
		case "anthropic":
			return newAnthropicProfile(parts[1]), nil
		case "google":
			return newGeminiProfile(parts[1]), nil
		}
	}
	return nil, fmt.Errorf("unknown instance %q; configured instances: openai, anthropic, google", ref)
}

// TestSetModel_RejectionLeavesProfileMetaAndHistoryUnchanged verifies (f):
// every rejection path (unknown instance, unknown model on an enumerable
// instance, and unrepresentable history) leaves the profile, the flushed
// meta.json, and the history byte-identical.
func TestSetModel_RejectionLeavesProfileMetaAndHistoryUnchanged(t *testing.T) {
	t.Parallel()

	newRejectionSession := func(t *testing.T) *Session {
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		c.Register(&fakeAdapter{name: "anthropic"})
		c.Register(newFakeEnumerableAdapter("google", "gemini-3-pro"))
		sess, err := NewSession(c, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:       dir,
			ResolveProfile: rejectionTestResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(func() { sess.Close() })
		return sess
	}

	// readMeta reads the on-disk meta.json without triggering a save, so a
	// rejected SetModel that (correctly) never calls maybeAutoSave leaves the
	// file's updated_at, and everything else, untouched.
	readMeta := func(t *testing.T, sess *Session) []byte {
		t.Helper()
		path := filepath.Join(sess.stateDir, "sessions", sess.ID()+".meta.json")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read meta.json: %v", err)
		}
		return b
	}

	rejections := []struct {
		name  string
		setup func(sess *Session)
		model string
	}{
		{name: "unknown-instance", setup: func(sess *Session) {}, model: "bogus/some-model"},
		{name: "unknown-model-on-enumerable-instance", setup: func(sess *Session) {}, model: "google/not-a-real-model"},
		{name: "unrepresentable-assistant-document", setup: func(sess *Session) {
			msg := documentTurn().Message
			msg.Role = llm.RoleAssistant
			sess.appendTurn(schema.TurnAssistant, msg)
		}, model: "google/gemini-3-pro"},
	}

	for _, rc := range rejections {
		t.Run(rc.name, func(t *testing.T) {
			t.Parallel()
			sess := newRejectionSession(t)
			rc.setup(sess)
			// Establish a baseline meta.json on disk before SetModel runs, so
			// the "after" read below proves a rejected SetModel never called
			// maybeAutoSave (rather than merely producing an identical
			// re-save).
			sess.maybeAutoSave()

			beforeProfile := sess.currentProfile()
			beforeMeta := readMeta(t, sess)
			beforeHistory := append([]schema.Turn(nil), sess.history...)

			if err := sess.SetModel("", rc.model); err == nil {
				t.Fatalf("SetModel(%q) = nil error, want a rejection", rc.model)
			}

			afterProfile := sess.currentProfile()
			if afterProfile.ID() != beforeProfile.ID() || afterProfile.Model() != beforeProfile.Model() {
				t.Fatalf("profile changed: before=%s/%s after=%s/%s",
					beforeProfile.ID(), beforeProfile.Model(), afterProfile.ID(), afterProfile.Model())
			}

			afterMeta := readMeta(t, sess)
			if !bytes.Equal(afterMeta, beforeMeta) {
				t.Fatalf("meta.json changed on rejection:\nbefore=%s\nafter=%s", beforeMeta, afterMeta)
			}

			if len(sess.history) != len(beforeHistory) {
				t.Fatalf("history length changed: before=%d after=%d", len(beforeHistory), len(sess.history))
			}
			for i := range beforeHistory {
				if sess.history[i].Message.Text() != beforeHistory[i].Message.Text() ||
					len(sess.history[i].Message.Content) != len(beforeHistory[i].Message.Content) {
					t.Fatalf("history[%d] changed", i)
				}
			}
		})
	}
}

// TestSetModel_CrossTagSwitch_DropsInvalidatedFallbacksAndSurfacesNames
// verifies (g): after a successful cross-tag switch, model_fallbacks entries
// that no longer validate against the new profile are dropped, and the
// dropped names are surfaced (for the Task 5 marker's warning line) via
// DroppedModelFallbacksFromLastSwitch.
func TestSetModel_CrossTagSwitch_DropsInvalidatedFallbacksAndSurfacesNames(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			// "openai/gpt-4.1-mini" self-prefix-validates fine against the
			// launch openai profile; after switching to anthropic below, the
			// same qualified entry names a different provider than the
			// session is now on, so it no longer validates (cross-tag).
			ModelFallbacks: []string{"openai/gpt-4.1-mini"},
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)

	if err := sess.SetModel("", "anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel cross-tag switch: %v", err)
	}

	dropped := sess.DroppedModelFallbacksFromLastSwitch()
	if len(dropped) != 1 || dropped[0] != "openai/gpt-4.1-mini" {
		t.Fatalf("DroppedModelFallbacksFromLastSwitch() = %v, want [openai/gpt-4.1-mini]", dropped)
	}
	if len(sess.cfg.ModelFallbacks) != 0 {
		t.Fatalf("cfg.ModelFallbacks after drop = %v, want empty", sess.cfg.ModelFallbacks)
	}
}

// TestSetModel_SameTagSwitch_KeepsValidFallbacks verifies (g): a same-tag
// switch keeps valid model_fallbacks entries and reports nothing dropped.
func TestSetModel_SameTagSwitch_KeepsValidFallbacks(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"openai/gpt-4.1"},
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)

	if err := sess.SetModel("", "gpt-4.1-mini"); err != nil {
		t.Fatalf("SetModel same-tag switch: %v", err)
	}

	if dropped := sess.DroppedModelFallbacksFromLastSwitch(); len(dropped) != 0 {
		t.Fatalf("DroppedModelFallbacksFromLastSwitch() = %v, want none dropped", dropped)
	}
	if len(sess.cfg.ModelFallbacks) != 1 || sess.cfg.ModelFallbacks[0] != "openai/gpt-4.1" {
		t.Fatalf("cfg.ModelFallbacks after same-tag switch = %v, want [openai/gpt-4.1]", sess.cfg.ModelFallbacks)
	}
}

// TestValidateModelSwitchMembership_NilClient covers the nil-client/profile
// guard.
func TestValidateModelSwitchMembership_NilClient(t *testing.T) {
	t.Parallel()
	if err := validateModelSwitchMembership(nil, nil, llm.ModelListing{}); err != nil {
		t.Fatalf("expected nil for nil client, got %v", err)
	}
}

// TestCappedModelIDs_Duplicate covers the dedupe branch: a listing that names
// the same id twice reports it once.
func TestCappedModelIDs_Duplicate(t *testing.T) {
	t.Parallel()
	models := []registry.Resolved{
		{ModelID: "model-a"},
		{ModelID: "model-a"}, // duplicate
	}
	if got := cappedModelIDs(models); len(got) != 1 || got[0] != "model-a" {
		t.Fatalf("cappedModelIDs = %v, want [model-a]", got)
	}
}

// TestCappedModelIDs_MoreThanMax covers the truncation branch when there are
// more than maxModelAlternatives rows.
func TestCappedModelIDs_MoreThanMax(t *testing.T) {
	t.Parallel()
	// Generate more than maxModelAlternatives unique model IDs.
	models := make([]registry.Resolved, maxModelAlternatives+5)
	for i := range models {
		models[i] = registry.Resolved{ModelID: "model-" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))}
	}
	got := cappedModelIDs(models)
	if len(got) != maxModelAlternatives+1 || got[len(got)-1] != "+5 more" {
		t.Fatalf("cappedModelIDs = %v, want %d ids plus the overflow count", got, maxModelAlternatives)
	}
}

// TestCappedModelIDs_Empty covers the empty case.
func TestCappedModelIDs_Empty(t *testing.T) {
	t.Parallel()
	if got := cappedModelIDs(nil); len(got) != 0 {
		t.Fatalf("cappedModelIDs(nil) = %v, want none", got)
	}
}

// TestValidateModelSwitchMembership_ProfileNil covers the case where
// only profile is nil.
func TestValidateModelSwitchMembership_ProfileNil(t *testing.T) {
	t.Parallel()
	client := &llm.Client{}
	if err := validateModelSwitchMembership(client, nil, llm.ModelListing{}); err != nil {
		t.Fatalf("expected nil for nil profile, got %v", err)
	}
}

// stagedCodexLiveProtocol is a Codex instance whose live roster gains a model
// after the first listing: the session's startup capture sees only the bundled
// id, and the switch's own listing sees the live-only id.
type stagedCodexLiveProtocol struct {
	id    string
	mu    sync.Mutex
	calls map[string]int
}

func (p *stagedCodexLiveProtocol) ID() string { return p.id }
func (*stagedCodexLiveProtocol) PrunablePaths() []string {
	return nil
}
func (*stagedCodexLiveProtocol) BuildBody(llm.Request, registry.Resolved) (map[string]any, error) {
	return map[string]any{}, nil
}
func (*stagedCodexLiveProtocol) Complete(context.Context, llm.Request, registry.Resolved) (llm.Response, error) {
	return llm.Response{}, nil
}
func (*stagedCodexLiveProtocol) Stream(context.Context, llm.Request, registry.Resolved) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (p *stagedCodexLiveProtocol) ListModels(_ context.Context, res registry.Resolved) ([]registry.Model, error) {
	p.mu.Lock()
	p.calls[res.Instance]++
	call := p.calls[res.Instance]
	p.mu.Unlock()
	if res.Instance == "codex-target" && call >= 2 {
		return []registry.Model{{ID: "gpt-reserve"}}, nil
	}
	return []registry.Model{{ID: "gpt-5.6"}}, nil
}

func (p *stagedCodexLiveProtocol) callCount(instance string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[instance]
}

func (*stagedCodexLiveProtocol) CountTokens(context.Context, llm.Request, registry.Resolved) (int, error) {
	return 0, llm.ErrInputTokenCountUnsupported
}

// stagedCodexProtocol returns the id's registered protocol, resetting its
// counters for a repeated test run, or registers a new one.
func stagedCodexProtocol(id string) *stagedCodexLiveProtocol {
	if existing, ok := llm.ProtocolFor(id); ok {
		p, ok := existing.(*stagedCodexLiveProtocol)
		if !ok {
			panic("staged codex protocol registered with another type")
		}
		p.mu.Lock()
		p.calls = map[string]int{}
		p.mu.Unlock()
		return p
	}
	p := &stagedCodexLiveProtocol{id: id, calls: map[string]int{}}
	llm.RegisterProtocol(p)
	return p
}

// TestSetModel_SwitchesToLiveListedCodexModel pins the in-session door: a
// running session's registry may hold only the startup capture's roster (or
// none of the target's rows), while the model the picker offered is in the
// instance's live listing. The switch must list before it takes the session
// lock so the strict cross-provider resolve accepts the model.
func TestSetModel_SwitchesToLiveListedCodexModel(t *testing.T) {
	const protocolID = "test-proto-agent-codex-live"
	proto := stagedCodexProtocol(protocolID)

	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-home":   {Base: "openai-codex", Protocol: protocolID},
			"codex-target": {Base: "openai-codex", Protocol: protocolID},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	// Every other instance, including the implicit local Ollama, gets a
	// scripted adapter: session startup enumerates all of them, and the
	// registry's offline mode does not disable a listing request.
	for _, inst := range r.Instances() {
		if inst.Name != "codex-home" && inst.Name != "codex-target" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	profile, err := provider.Resolve(r, "codex-home/gpt-5.6")
	if err != nil {
		t.Fatalf("home profile: %v", err)
	}

	sess := newSession(t,
		withClient(client),
		withProfile(profile),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
			testOnly: testConfig{skipGitSnapshot: true},
		}),
	)
	before := proto.callCount("codex-target")
	if err := sess.SetModel("", "codex-target/gpt-reserve"); err != nil {
		t.Fatalf("SetModel to a model the target lists live: %v", err)
	}
	if got := proto.callCount("codex-target") - before; got != 1 {
		t.Fatalf("target listed %d times during the switch, want the primed listing reused", got)
	}
	got := sess.currentProfile()
	if got.ID() != "codex-target" || got.Model() != "gpt-reserve" {
		t.Fatalf("profile = %s/%s, want codex-target/gpt-reserve", got.ID(), got.Model())
	}
}

// TestSetModel_DisabledNamespacedRowDoesNotMaskSwitch pins the classifier
// against a disabled row on the current instance whose name looks like another
// instance's model. The row cannot serve the id, so CrossProviderRef calls it a
// provider switch; priming must still fetch the target's live roster.
func TestSetModel_DisabledNamespacedRowDoesNotMaskSwitch(t *testing.T) {
	const protocolID = "test-proto-agent-codex-disabled-namespace"
	proto := stagedCodexProtocol(protocolID)

	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-home": {
				Base:     "openai-codex",
				Protocol: protocolID,
				Models: map[string]registry.Model{
					"codex-target/gpt-reserve": {Disabled: new(true)},
				},
			},
			"codex-target": {Base: "openai-codex", Protocol: protocolID},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "codex-home" && inst.Name != "codex-target" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	profile, err := provider.Resolve(r, "codex-home/gpt-5.6")
	if err != nil {
		t.Fatalf("home profile: %v", err)
	}

	sess := newSession(t,
		withClient(client),
		withProfile(profile),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
			testOnly: testConfig{skipGitSnapshot: true},
		}),
	)
	before := proto.callCount("codex-target")
	if err := sess.SetModel("", "codex-target/gpt-reserve"); err != nil {
		t.Fatalf("a disabled namespaced row masked a provider switch: %v", err)
	}
	if got := proto.callCount("codex-target") - before; got != 1 {
		t.Fatalf("target listed %d times during the switch, want the primed listing reused", got)
	}
	if got := sess.currentProfile(); got.ID() != "codex-target" || got.Model() != "gpt-reserve" {
		t.Fatalf("profile = %s/%s, want codex-target/gpt-reserve", got.ID(), got.Model())
	}
}

// TestModelSwitchRefusalNamesConfiguredAlternatives pins that a switch-time
// membership refusal names another configured, credentialed instance that
// serves the model, without issuing an HTTP request.
func TestModelSwitchRefusalNamesConfiguredAlternatives(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	r := mustTestRegistry(map[string]registry.Provider{
		"anthropic": {APIKey: "k", Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
		"altsrc":    {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"rejected-model": {}}, Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
	})
	client := llm.NewClient(llm.WithRegistry(r))
	profile := resolveClientProfile(t, client, "anthropic/rejected-model")

	listing := llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{{ModelID: "claude-opus-4-6"}}}
	err := validateModelSwitchMembership(client, profile, listing)
	if err == nil {
		t.Fatal("membership refusal = nil, want an error")
	}
	if want := (registry.Ref{Instance: "altsrc", Model: "rejected-model"}).String(); !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to name %s", err.Error(), want)
	}
	if hits != 0 {
		t.Fatalf("network requests = %d, want 0", hits)
	}
}

// TestModelSwitchVertexUnsupportedModelCarriesTypedRefusal pins the Vertex
// Interactions refusal: it is the typed model refusal whose cause is the
// validator's own explanation, so a resumed session can add the saved-model
// hint on top of it.
func TestModelSwitchVertexUnsupportedModelCarriesTypedRefusal(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(k string) (string, bool) {
			switch k {
			case "GOOGLE_VERTEX_PROJECT":
				return "p", true
			case "GOOGLE_VERTEX_LOCATION":
				return "global", true
			}
			return "", false
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	res, err := r.Resolve("google-vertex/gemini-3-flash-preview")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	profile := provider.FromResolved(res, r)

	err = validateModelSwitchMembership(client, profile, llm.ModelListing{Usable: false})
	var notAvailable *llm.ModelNotAvailableError
	if !errors.As(err, &notAvailable) {
		t.Fatalf("error = %T, want the typed model refusal", err)
	}
	if notAvailable.Instance != profile.ID() || notAvailable.Model != profile.Model() {
		t.Fatalf("refusal = %s/%s, want %s/%s", notAvailable.Instance, notAvailable.Model, profile.ID(), profile.Model())
	}
	if notAvailable.Cause == nil {
		t.Fatal("refusal has no cause, want the Vertex explanation preserved")
	}
	if want := notAvailable.Cause.Error(); !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want the cause %q kept in the message", err.Error(), want)
	}
}

// TestGoogleMigrationTargetErrorCarriesTypedRefusal pins that retired or
// unsupported migration targets use the typed model refusal, preserving the
// migration cause.
func TestGoogleMigrationTargetErrorCarriesTypedRefusal(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(k string) (string, bool) {
			switch k {
			case "GOOGLE_VERTEX_PROJECT":
				return "p", true
			case "GOOGLE_VERTEX_LOCATION":
				return "global", true
			}
			return "", false
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))

	for _, tc := range []struct {
		name     string
		provider string
		model    string
		wantErr  bool
	}{
		{name: "retired google-vertex-express", provider: "google-vertex-express", model: "gemini-2.5-flash", wantErr: true},
		{name: "unsupported Vertex Gemini", provider: "google-vertex", model: "gemini-2.5-flash", wantErr: true},
		{name: "served Vertex Gemini", provider: "google-vertex", model: "gemini-3.8-flash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := googleMigrationTargetError(client, r, tc.provider, tc.model)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("googleMigrationTargetError = %v, want nil", err)
				}
				return
			}
			var notAvailable *llm.ModelNotAvailableError
			if !errors.As(err, &notAvailable) {
				t.Fatalf("error = %T, want the typed model refusal", err)
			}
			if notAvailable.Instance != tc.provider || notAvailable.Model != tc.model {
				t.Fatalf("refusal = %s/%s, want %s/%s", notAvailable.Instance, notAvailable.Model, tc.provider, tc.model)
			}
			if notAvailable.Cause == nil {
				t.Fatal("refusal has no cause, want the migration explanation preserved")
			}
			if want := notAvailable.Cause.Error(); !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want the cause %q kept in the message", err.Error(), want)
			}
		})
	}
}

// TestModelSwitchCodexRosterMissNamesAlternatives pins the other refusal shape:
// an id off the Codex allowlist keeps the registry's sentinel and names the
// other configured, credentialed instance that serves it, without an HTTP
// request.
func TestModelSwitchCodexRosterMissNamesAlternatives(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	r := mustTestRegistry(map[string]registry.Provider{
		"altsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"altsrc-only-model": {}}, Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
	})
	client := llm.NewClient(llm.WithRegistry(r))
	profile := codexProfile(t, "altsrc-only-model")

	listing := llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{{ModelID: "gpt-5.6"}}}
	err := validateModelSwitchMembership(client, profile, listing)
	if !errors.Is(err, registry.ErrCodexModelNotListed) {
		t.Fatalf("error = %v, want the Codex roster sentinel", err)
	}
	var notAvailable *llm.ModelNotAvailableError
	if !errors.As(err, &notAvailable) {
		t.Fatalf("error = %T, want the typed model refusal", err)
	}
	if want := []string{"altsrc"}; !slices.Equal(notAvailable.Alternatives, want) {
		t.Fatalf("alternatives = %v, want %v", notAvailable.Alternatives, want)
	}
	if want := (registry.Ref{Instance: "altsrc", Model: "altsrc-only-model"}).String(); !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to name %s", err.Error(), want)
	}
	if hits != 0 {
		t.Fatalf("network requests = %d, want 0", hits)
	}
}

// Regression tests for #4217: switching a session to a model that cannot see
// tool-result images must not silently orphan the images read earlier. Request
// assembly drops the bytes the target cannot accept (the text of the result
// stays), and the switch marker tells the user the transcript's images are now
// out of the model's view.

// imageToolResultMessage is one tool result carrying an image the tool layer
// read earlier in the session, with no describing text beside it.
func imageToolResultMessage() llm.Message {
	return llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: "call_img", Name: "read_file", Content: "[image: chart.png]",
			ImageData: []byte("png-bytes"), ImageMediaType: "image/png",
		},
	}}}
}

// runOneTurn drives a single turn whose only model reply is a communicate call,
// so the round completes without a tool loop, and returns the request the
// session dispatched.
func runOneTurn(t *testing.T, sess *Session, adapter *fakeAdapter) llm.Request {
	t.Helper()
	adapter.setSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "ok")) },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("no provider request recorded")
	}
	return reqs[len(reqs)-1]
}

// toolResultImages returns every image payload still riding in the request's
// tool-result messages.
func toolResultImages(req llm.Request) [][]byte {
	var out [][]byte
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 {
				out = append(out, p.ToolResult.ImageData)
			}
		}
	}
	return out
}

// TestChatTargetRequestDropsUnseenToolResultImages is the reproduced defect: a
// text-only chat-protocol target cannot see tool-result images, so the bytes
// must not be sent to it. The result's text still reaches the model.
func TestChatTargetRequestDropsUnseenToolResultImages(t *testing.T) {
	t.Parallel()
	profile := newOpenAICompatProfile("glm", "glm-4.6", 0)
	if profile.SeesToolResultMedia("image/png") {
		t.Fatal("test premise: the text-only chat fixture row must not see tool-result images")
	}
	adapter := &fakeAdapter{name: "glm"}
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, imageToolResultMessage())

	req := runOneTurn(t, sess, adapter)
	if got := toolResultImages(req); len(got) != 0 {
		t.Fatalf("chat request carried %d tool-result image(s); an image-blind target must not receive them", len(got))
	}
	if !strings.Contains(toolResultText(req.Messages), "[image: chart.png]") {
		t.Fatalf("request lost the tool result's text: %+v", req.Messages)
	}
}

// TestAnthropicTargetRequestKeepsSeenToolResultImages keeps the other side:
// an image-capable target still receives the bytes.
func TestAnthropicTargetRequestKeepsSeenToolResultImages(t *testing.T) {
	t.Parallel()
	profile := newAnthropicProfile("claude-opus-4-6")
	if !profile.SeesToolResultMedia("image/png") {
		t.Fatal("test premise: the Anthropic fixture row must see tool-result images")
	}
	adapter := &fakeAdapter{name: "anthropic"}
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, imageToolResultMessage())

	req := runOneTurn(t, sess, adapter)
	if got := toolResultImages(req); len(got) != 1 {
		t.Fatalf("Anthropic request carried %d tool-result image(s), want 1", len(got))
	}
}

// The marker a switch records counts only the media the departing model saw and
// the new one cannot: an image neither could see was already out of view.
func TestSetModel_MarkerReportsNewlyOrphanedMedia(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		from        *provider.Profile
		fromAdapter string
		sees        bool
		to          string
		toAdapter   string
		want        int
	}{
		{"seeing to blind", newAnthropicProfile("claude-opus-4-6"), "anthropic", true, "glm/glm-4.6", "glm", 1},
		{"blind to blind", newOpenAICompatProfile("glm", "glm-4.6", 0), "glm", false, "minimax/MiniMax-M2.7", "minimax", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t,
				withProfile(tc.from),
				withAdapter(&fakeAdapter{name: tc.fromAdapter}),
				withAdapter(&fakeAdapter{name: tc.toAdapter}),
				withConfig(SessionConfig{ResolveProfile: testResolver, testOnly: testConfig{skipGitSnapshot: true}}),
			)
			sess.appendTurn(schema.TurnToolResults, imageToolResultMessage())
			before := sess.currentProfile()
			if err := sess.SetModel("", tc.to); err != nil {
				t.Fatalf("SetModel: %v", err)
			}
			after := sess.currentProfile()
			if before.SeesToolResultMedia("image/png") != tc.sees || after.SeesToolResultMedia("image/png") {
				t.Fatal("test premise: the profiles must see tool-result images as the row says")
			}
			want := model.BuildSwitchMarkerText(model.SwitchMarkerParams{OldProfile: before, NextProfile: after, OrphanedToolResultMedia: tc.want})
			if got := lastMarkerTurn(t, sess).Message.Text(); got != want {
				t.Fatalf("marker = %q, want %q", got, want)
			}
		})
	}
}

// fallbackMediaProfiles builds the production one-registry shape the fallback
// media tests need: the client and the profiles resolve from the same rows, so
// shared client shaping and request assembly make the same media decision.
func fallbackMediaProfiles(t *testing.T, primaryProtocol string, primaryCaps registry.Caps, fallbackProtocol string, fallbackCaps registry.Caps) (*registry.Registry, *llm.Client, *provider.Profile, *provider.Profile) {
	t.Helper()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"gw": {
				Surface: registry.SurfaceOpenAI, Protocol: primaryProtocol, APIKey: "k",
				DefaultModel: "primary", InheritModels: new(false),
				Transport: registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
				Models:    map[string]registry.Model{"primary": {Caps: primaryCaps}},
			},
			"gwb": {
				Surface: registry.SurfaceOpenAI, Protocol: fallbackProtocol, APIKey: "k",
				DefaultModel: "fallback", InheritModels: new(false),
				Transport: registry.Transport{BaseURL: "http://gwb.test.invalid/v1"},
				Models:    map[string]registry.Model{"fallback": {Caps: fallbackCaps}},
			},
		}),
	)
	if err != nil {
		t.Fatalf("fixture registry: %v", err)
	}
	primary, err := provider.Resolve(r, "gw/primary")
	if err != nil {
		t.Fatalf("resolve primary: %v", err)
	}
	fallback, err := provider.Resolve(r, "gwb/fallback")
	if err != nil {
		t.Fatalf("resolve fallback: %v", err)
	}
	return r, llm.NewClient(llm.WithRegistry(r)), primary, fallback
}

// TestFallbackRequestDropsMediaTheFallbackCannotSee covers one direction: an
// image-capable primary must not hand tool-result images to an image-blind
// fallback, and the fallback's own budget then prices what it receives.
func TestFallbackRequestDropsMediaTheFallbackCannotSee(t *testing.T) {
	t.Parallel()
	r, client, primary, _ := fallbackMediaProfiles(t,
		registry.ProtocolOpenAIResponses, registry.Caps{InputModalities: []string{"text", "image"}},
		registry.ProtocolOpenAIChat, registry.Caps{InputModalities: []string{"text"}})
	primaryAdapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(llm.Request) error {
			return llm.ErrorFromHTTPStatus("gw", 404, "model not found", nil, nil)
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c0", "unused"))
		},
	}
	blindAdapter := &agenttest.ScriptedAdapter{
		Provider: "gwb",
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	client.Register(primaryAdapter)
	client.Register(blindAdapter)
	sess := newSession(t,
		withClient(client),
		withProfile(primary),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"gwb/fallback"},
			ResolveProfile: func(ref string) (*provider.Profile, error) { return provider.Resolve(r, ref) },
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnToolResults, imageToolResultMessage())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	primaryReqs := primaryAdapter.Requests()
	if len(primaryReqs) == 0 || len(toolResultImages(primaryReqs[0])) == 0 {
		t.Fatal("test premise: the image-capable primary must carry the image")
	}
	blindReqs := blindAdapter.Requests()
	if len(blindReqs) == 0 {
		t.Fatal("the fallback never ran")
	}
	if got := toolResultImages(blindReqs[0]); len(got) != 0 {
		t.Fatalf("image-blind fallback received %d tool-result image(s)", len(got))
	}
	if !strings.Contains(toolResultText(blindReqs[0].Messages), "[image: chart.png]") {
		t.Fatal("the fallback lost the tool result's text")
	}
}

// TestFallbackRetainsImagesThePrimaryCannotSee is the other direction: the
// blind primary's request omits the image, but an image-capable fallback must
// still receive it. Primary assembly alone cannot answer this, so the round
// keeps its unfiltered messages and each dispatch target projects its own.
func TestFallbackRetainsImagesThePrimaryCannotSee(t *testing.T) {
	t.Parallel()
	r, client, primary, _ := fallbackMediaProfiles(t,
		registry.ProtocolOpenAIChat, registry.Caps{InputModalities: []string{"text"}},
		registry.ProtocolAnthropic, registry.Caps{InputModalities: []string{"text", "image"}})
	primaryAdapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(llm.Request) error {
			return llm.ErrorFromHTTPStatus("gw", 404, "model not found", nil, nil)
		},
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("unused") },
	}
	fallbackAdapter := &agenttest.ScriptedAdapter{
		Provider:  "gwb",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
	}
	client.Register(primaryAdapter)
	client.Register(fallbackAdapter)
	sess := newSession(t,
		withClient(client),
		withProfile(primary),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"gwb/fallback"},
			ResolveProfile: func(ref string) (*provider.Profile, error) { return provider.Resolve(r, ref) },
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnToolResults, imageToolResultMessage())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	primaryReqs := primaryAdapter.Requests()
	if len(primaryReqs) == 0 || len(toolResultImages(primaryReqs[0])) != 0 {
		t.Fatal("the image-blind primary request carried the image")
	}
	fallbackReqs := fallbackAdapter.Requests()
	if len(fallbackReqs) == 0 {
		t.Fatal("the fallback never ran")
	}
	if got := toolResultImages(fallbackReqs[0]); len(got) != 1 {
		t.Fatalf("image-capable fallback received %d image(s), want 1", len(got))
	}
}

// toolResultText concatenates every tool result's text content.
func toolResultText(messages []llm.Message) string {
	var b strings.Builder
	for _, m := range messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil {
				continue
			}
			if s, ok := p.ToolResult.Content.(string); ok {
				b.WriteString(s)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// userImageMessage is one user input carrying an image the session accepted
// while a vision-capable model was selected.
func userImageMessage(text string) llm.Message {
	return admission.BuildUserInputMessage(text, []admission.InputImage{{
		MediaType: "image/png",
		Data:      []byte("png-bytes"),
	}}, nil)
}

// userMessageImages returns every image payload riding in user messages.
func userMessageImages(req llm.Request) [][]byte {
	var out [][]byte
	for _, m := range req.Messages {
		if m.Role != llm.RoleUser {
			continue
		}
		for _, p := range m.Content {
			if p.Kind == llm.ContentImage && p.Image != nil {
				out = append(out, p.Image.Data)
			}
		}
	}
	return out
}

// userImagesInHistory returns every image payload retained in the live
// history, so a request-side projection can be checked against the transcript
// copy it must not touch.
func userImagesInHistory(history []schema.Turn) [][]byte {
	var out [][]byte
	for _, t := range history {
		if t.Message.Role != llm.RoleUser {
			continue
		}
		for _, p := range t.Message.Content {
			if p.Kind == llm.ContentImage && p.Image != nil {
				out = append(out, p.Image.Data)
			}
		}
	}
	return out
}

func TestRejectedUserImageDoesNotStrandSession(t *testing.T) {
	t.Parallel()
	for _, start := range []string{"same session", "cold resume", "promoted steer", "notification"} {
		t.Run(start, func(t *testing.T) {
			refusal := llm.ErrorFromHTTPStatus("gw", 400, "model does not support image input", nil, nil)
			adapter := &agenttest.ScriptedAdapter{
				Provider: "gw",
				FaultResponder: func(req llm.Request) error {
					if req.Model == "blind-unknown" && len(userMessageImages(req)) > 0 {
						return refusal
					}
					return nil
				},
				Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
			}
			dir := t.TempDir()
			sess := newSession(t, withProfile(newOpenAICompatProfile("gw", "blind-unknown", 0)), withAdapter(adapter), withStateDir(dir))
			ctx := t.Context()
			first := []ImageAttachment{{MediaType: "image/png", Data: agenttest.PNG(t)}}
			var err error
			if start == "promoted steer" || start == "notification" {
				if err := sess.EnqueueWithImages(ctx, "look", first); err != nil {
					t.Fatal(err)
				}
				if err := sess.PromoteQueuedAsSteer(ctx, 0, ""); err != nil {
					t.Fatal(err)
				}
				if start == "notification" {
					_, err = sess.ProcessInputKind(ctx, "", nil, EntryNotification)
				} else {
					_, _, err = sess.ProcessPendingUserInput(ctx, nil)
				}
			} else {
				_, err = sess.ProcessInput(ctx, "look", first)
			}
			if !errors.Is(err, refusal) {
				t.Fatalf("new attachment: %v after %d requests, want provider refusal", err, len(adapter.Requests()))
			}
			if reqs := adapter.Requests(); len(reqs) != 1 || len(userMessageImages(reqs[0])) != 1 {
				t.Fatal("want one request with the original attachment")
			}
			if start == "cold resume" {
				meta := sess.Meta()
				sess.Close()
				restored, err := RestoreSessionFromMetaWithConfig(sess.client, sess.profile, sess.env, meta, RestoreSessionConfig{StateDir: dir})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(restored.Close)
				sess = restored
			}
			if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
				t.Fatalf("text follow-up failed after %d requests: %v", len(adapter.Requests()), err)
			}
			reqs := adapter.Requests()
			if start == "cold resume" {
				if len(reqs) != 3 || len(userMessageImages(reqs[1])) != 1 {
					t.Fatal("cold resume must try the saved image once")
				}
			} else if len(reqs) != 2 {
				t.Fatalf("known refusal cost an extra attempt: %d requests", len(reqs))
			}
			if len(userMessageImages(reqs[len(reqs)-1])) != 0 {
				t.Fatal("text follow-up replayed the rejected attachment")
			}
			before := len(reqs)
			fresh := []ImageAttachment{{MediaType: "image/png", Data: []byte("new-png")}}
			if _, err := sess.ProcessInput(ctx, "look again", fresh); !errors.Is(err, refusal) {
				t.Fatalf("fresh attachment: %v, want provider refusal", err)
			}
			reqs = adapter.Requests()
			if got := userMessageImages(reqs[len(reqs)-1]); len(reqs) != before+1 || len(got) != 1 || !bytes.Equal(got[0], fresh[0].Data) {
				t.Fatalf("want only the new attachment once, got %d images in %d requests", len(got), len(reqs)-before)
			}
			if err := sess.SetModel("", "gw/vision-unknown"); err != nil {
				t.Fatal(err)
			}
			if _, err := sess.ProcessInput(ctx, "inspect both", nil); err != nil {
				t.Fatal(err)
			}
			reqs = adapter.Requests()
			if got := userMessageImages(reqs[len(reqs)-1]); len(got) != 2 || !bytes.Equal(got[0], first[0].Data) || !bytes.Equal(got[1], fresh[0].Data) {
				t.Fatalf("other model received %d images, want both originals", len(got))
			}
		})
	}
}

func TestRejectedUserImageInSteeringFailsThatTurn(t *testing.T) {
	t.Parallel()
	refusal := llm.ErrorFromHTTPStatus("gw", 400, "unsupported image input", nil, nil)
	var sess *Session
	steered := false
	adapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			if len(userMessageImages(req)) > 0 {
				return refusal
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			if steered {
				return agenttest.FinalResponse("ok")
			}
			steered = true
			if sess.consumeSteeringMessage(steeringMessage{Text: "look", Images: []ImageAttachment{{MediaType: "image/png", Data: []byte("steered")}}}) != steeringDelivered {
				t.Error("steering not admitted")
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "round-one", Name: "task_list", Arguments: []byte(`{}`), Type: "function"})
		},
	}
	sess = newSession(t, withProfile(newOpenAICompatProfile("gw", "blind-unknown", 0)), withAdapter(adapter))
	if _, err := sess.ProcessInput(t.Context(), "start", nil); !errors.Is(err, refusal) || len(adapter.Requests()) != 2 {
		t.Fatalf("steered attachment: got %v after %d requests, want refusal on second request", err, len(adapter.Requests()))
	}
	if _, err := sess.ProcessInput(t.Context(), "continue", nil); err != nil || len(adapter.Requests()) != 3 {
		t.Fatalf("follow-up: got %v after %d requests, want success on third request", err, len(adapter.Requests()))
	}
}

func TestRejectedUserImageDuringFallbackToolRecovery(t *testing.T) {
	t.Parallel()
	t.Run("refused", func(t *testing.T) { testSteerDuringToolRecovery(t, []string{"backup"}) })
	t.Run("next model", func(t *testing.T) { testSteerDuringToolRecovery(t, []string{"backup", "vision"}) })
}

func testSteerDuringToolRecovery(t *testing.T, fallbacks []string) {
	t.Helper()
	refusal := llm.ErrorFromHTTPStatus("gw", 400, "unsupported image input", nil, nil)
	var sess *Session
	images := []ImageAttachment{{MediaType: "image/png", Data: agenttest.PNG(t)}}
	adapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			if req.Model == "primary" {
				return llm.ErrorFromHTTPStatus("gw", 404, "primary model unavailable", nil, nil)
			}
			if req.Model == "vision" {
				return nil
			}
			if len(toolResultImages(req)) > 0 {
				if err := sess.SteerFromUserWithImages("look", images); err != nil {
					t.Error(err)
				}
				return refusal
			}
			if len(userMessageImages(req)) > 0 {
				return refusal
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
	}
	sess = newSession(t, withProfile(newOpenAICompatProfile("gw", "primary", 0)), withAdapter(adapter),
		withConfig(SessionConfig{ModelFallbacks: fallbacks}))
	sess.appendTurn(schema.TurnToolResults, imageToolResultMessage())
	_, err := sess.ProcessInput(t.Context(), "start", nil)
	reqs := adapter.Requests()
	if len(fallbacks) == 1 {
		if !errors.Is(err, refusal) || len(reqs) != 3 {
			t.Fatalf("steered attachment after tool recovery: got %v after %d requests, want refusal on third request", err, len(reqs))
		}
	} else if err != nil || len(reqs) != 4 || reqs[3].Model != "vision" {
		t.Fatalf("next fallback: got %v after %d requests, want vision to answer on fourth request", err, len(reqs))
	}
	for _, req := range reqs[2:] {
		if got := userMessageImages(req); len(got) != 1 || !bytes.Equal(got[0], images[0].Data) {
			t.Fatalf("%s: want the original steered attachment, got %d images", req.Model, len(got))
		}
	}
}

func TestRejectedUserImageOnFallbackOnlyFiltersThatModel(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{
		"invalid tool schema",
		"only supported up to 1 image per request",
		"This model does not support more than 1 image per request",
		"Unsupported image format",
		"unsupported_image_format",
	} {
		t.Run(reason, func(t *testing.T) {
			adapter := &agenttest.ScriptedAdapter{
				Provider: "gw",
				FaultResponder: func(req llm.Request) error {
					if req.Model == "primary" {
						return llm.ErrorFromHTTPStatus("gw", 400, reason, nil, nil)
					}
					if len(userMessageImages(req)) > 0 {
						return llm.ErrorFromHTTPStatus("gw", 400, "unsupported image input", nil, nil)
					}
					return nil
				},
				Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
			}
			sess := newSession(t, withProfile(newOpenAICompatProfile("gw", "primary", 0)), withAdapter(adapter),
				withConfig(SessionConfig{ModelFallbacks: []string{"backup"}}))
			sess.appendTurn(schema.TurnUserInput, userImageMessage("first"))
			sess.appendTurn(schema.TurnUserInput, userImageMessage("second"))
			for range 2 {
				if _, err := sess.ProcessInput(t.Context(), "continue", nil); err != nil {
					t.Fatalf("follow-up after %d requests: %v", len(adapter.Requests()), err)
				}
			}
			reqs := adapter.Requests()
			if len(reqs) != 5 {
				t.Fatalf("got %d requests, want two per turn plus one recovery", len(reqs))
			}
			for i, want := range []int{2, 2, 0, 2, 0} {
				if got := len(userMessageImages(reqs[i])); got != want {
					t.Errorf("request %d (%s): got %d images, want %d", i, reqs[i].Model, got, want)
				}
			}
		})
	}
}

// TestImageBlindTargetDropsHistoricalUserImages is #7629: an attachment the
// session accepted earlier must not reach a text-only target at all, even
// though the transcript keeps it for the user and for a later capable model.
func TestImageBlindTargetDropsHistoricalUserImages(t *testing.T) {
	t.Parallel()
	profile := newMiniMaxProfile("MiniMax-M2.7")
	if profile.AcceptsImageInput() {
		t.Fatal("test premise: the MiniMax fixture row must not accept image input")
	}
	adapter := &fakeAdapter{name: "minimax"}
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnUserInput, userImageMessage("what is in this image?"))

	req := runOneTurn(t, sess, adapter)
	if got := userMessageImages(req); len(got) != 0 {
		t.Fatalf("text-only target received %d historical user image(s); the bytes must stay in the transcript", len(got))
	}
	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if got := userImagesInHistory(history); len(got) != 1 {
		t.Fatalf("live history carries %d user image(s), want the original 1: the request projection must not mutate stored turns", len(got))
	}
}

// TestModelSwitchDropsHistoricalUserImagesForImageBlindTarget reproduces the
// reported sequence: a vision model accepted an image, the session switched to
// a text-only model, and the next image-free follow-up must dispatch without
// replaying the old attachment.
func TestModelSwitchDropsHistoricalUserImagesForImageBlindTarget(t *testing.T) {
	t.Parallel()
	vision := newAnthropicProfile("claude-opus-4-6")
	if !vision.AcceptsImageInput() {
		t.Fatal("test premise: the Anthropic fixture row must accept image input")
	}
	blind := newMiniMaxProfile("MiniMax-M2.7")
	if blind.AcceptsImageInput() {
		t.Fatal("test premise: the MiniMax fixture row must not accept image input")
	}
	adapter := &fakeAdapter{name: "minimax"}
	sess := newSession(t,
		withProfile(vision),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withAdapter(adapter),
		withConfig(SessionConfig{
			ResolveProfile: testResolverFull,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnUserInput, userImageMessage("what is in this image?"))
	if err := sess.SetModel("", "minimax/MiniMax-M2.7"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	req := runOneTurn(t, sess, adapter)
	if got := userMessageImages(req); len(got) != 0 {
		t.Fatalf("after switching to a text-only model, the follow-up replayed %d user image(s)", len(got))
	}
	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if got := userImagesInHistory(history); len(got) != 1 {
		t.Fatalf("live history carries %d user image(s) after the switch, want the original 1", len(got))
	}
}

// TestImageBlindTargetKeepsNewUserImage keeps the other half: an image added
// with the current input still reaches the provider, so a provider that
// refuses it answers with its actionable error instead of the attachment
// vanishing silently.
func TestImageBlindTargetKeepsNewUserImage(t *testing.T) {
	t.Parallel()
	profile := newMiniMaxProfile("MiniMax-M2.7")
	if profile.AcceptsImageInput() {
		t.Fatal("test premise: the MiniMax fixture row must not accept image input")
	}
	adapter := &fakeAdapter{name: "minimax"}
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	adapter.setSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "ok")) },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "look at this", []ImageAttachment{{MediaType: "image/png", Data: []byte("new-png")}}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("no provider request recorded")
	}
	req := reqs[len(reqs)-1]
	if got := userMessageImages(req); len(got) != 1 {
		t.Fatalf("the newly added user image reached the request %d time(s), want 1 so the provider can refuse it", len(got))
	}
}

// TestImageCapableTargetKeepsHistoricalUserImages keeps supported routes
// unchanged: a row that accepts image input still sees the transcript's image.
func TestImageCapableTargetKeepsHistoricalUserImages(t *testing.T) {
	t.Parallel()
	profile := newAnthropicProfile("claude-opus-4-6")
	if !profile.AcceptsImageInput() {
		t.Fatal("test premise: the Anthropic fixture row must accept image input")
	}
	adapter := &fakeAdapter{name: "anthropic"}
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnUserInput, userImageMessage("what is in this image?"))

	req := runOneTurn(t, sess, adapter)
	if got := userMessageImages(req); len(got) != 1 {
		t.Fatalf("image-capable target received %d user image(s), want the retained 1", len(got))
	}
}

// TestImageBlindTargetKeepsSteeringImageAdmittedAfterTurnStart reproduces the
// steering defect: the opening prompt carried no image, so ownership keyed on
// the prompt treated everything in history as historical and stripped the
// image a mid-turn steering message had just admitted. That attachment belongs
// to the in-flight turn and must reach the text-only target for its actionable
// refusal, while the older transcript image stays out of the request.
func TestImageBlindTargetKeepsSteeringImageAdmittedAfterTurnStart(t *testing.T) {
	t.Parallel()
	profile := newMiniMaxProfile("MiniMax-M2.7")
	if profile.AcceptsImageInput() {
		t.Fatal("test premise: the MiniMax fixture row must not accept image input")
	}
	adapter := &fakeAdapter{name: "minimax"}
	sess := newSession(t,
		withProfile(profile),
		withAdapter(adapter),
		withStateDir(t.TempDir()),
	)
	sess.appendTurn(schema.TurnUserInput, userImageMessage("what was in the old image?"))

	steeringImage := []byte("steering-png")
	sawSecondRound := false
	adapter.setSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			if got := sess.consumeSteeringMessage(steeringMessage{
				Text:   "look at the new one",
				Images: []ImageAttachment{{MediaType: "image/png", Data: steeringImage}},
			}); got != steeringDelivered {
				t.Errorf("consumeSteeringMessage = %v, want steeringDelivered", got)
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID: "round-one", Name: "task_list", Arguments: []byte(`{}`), Type: "function",
			})
		},
		func(req llm.Request) llm.Response {
			sawSecondRound = true
			got := userMessageImages(req)
			if len(got) != 1 || !bytes.Equal(got[0], steeringImage) {
				t.Errorf("text-only target received %d user image(s), want only the steering attachment admitted after the turn started", len(got))
			}
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "keep going", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !sawSecondRound {
		t.Fatal("the round after the steering admission never ran, so the assertion was vacuous")
	}

	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	baseline := sess.turnBoundaries.InFlight
	sess.mu.Unlock()
	if got := userImagesInHistory(history); len(got) != 2 {
		t.Fatalf("live history carries %d user image(s), want the original plus the steering one: the request projection must not mutate stored turns", len(got))
	}
	steeringAt := -1
	for i, turn := range history {
		if turn.Kind == schema.TurnSteering && replay.MessageHasUserImage(turn.Message) {
			steeringAt = i
		}
	}
	if steeringAt < baseline {
		t.Fatalf("test premise: steering turn index %d is before the in-flight baseline %d", steeringAt, baseline)
	}
}

// TestImageBlindTargetKeepsOpeningPromptAndSteeringImages pins the composition
// of the in-flight turn: the image the opening input carried and the image a
// steering message admitted after the turn started both belong to it, so both
// reach the text-only provider for refusal instead of one displacing the other.
func TestImageBlindTargetKeepsOpeningPromptAndSteeringImages(t *testing.T) {
	t.Parallel()
	profile := newMiniMaxProfile("MiniMax-M2.7")
	if profile.AcceptsImageInput() {
		t.Fatal("test premise: the MiniMax fixture row must not accept image input")
	}
	adapter := &fakeAdapter{name: "minimax"}
	sess := newSession(t,
		withProfile(profile),
		withAdapter(adapter),
		withStateDir(t.TempDir()),
	)
	promptImage := []byte("prompt-png")
	steeringImage := []byte("steering-png")
	sawSecondRound := false
	adapter.setSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			if got := sess.consumeSteeringMessage(steeringMessage{
				Text:   "and this one",
				Images: []ImageAttachment{{MediaType: "image/png", Data: steeringImage}},
			}); got != steeringDelivered {
				t.Errorf("consumeSteeringMessage = %v, want steeringDelivered", got)
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID: "round-one", Name: "task_list", Arguments: []byte(`{}`), Type: "function",
			})
		},
		func(req llm.Request) llm.Response {
			sawSecondRound = true
			got := userMessageImages(req)
			if len(got) != 2 || !bytes.Equal(got[0], promptImage) || !bytes.Equal(got[1], steeringImage) {
				t.Errorf("text-only target received %d user image(s), want the opening prompt's and the steering one", len(got))
			}
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "look at this", []ImageAttachment{{MediaType: "image/png", Data: promptImage}}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !sawSecondRound {
		t.Fatal("the round after the steering admission never ran, so the assertion was vacuous")
	}
}

// TestImageBlindTargetKeepsImageSteeredDuringOpeningPromptHook reproduces the
// opening-hook steering defect: the opening prompt is appended, the
// UserPromptSubmit hook runs, and only then is pending steering drained. A
// steer admitted while that hook blocks is therefore already history when
// round zero records the in-flight boundary, so the image-blind target strips
// it from the first request. The attachment belongs to the in-flight turn and
// must reach the target for its actionable refusal, while the older transcript
// image stays out and the transcript keeps both.
func TestImageBlindTargetKeepsImageSteeredDuringOpeningPromptHook(t *testing.T) {
	t.Parallel()
	steeringImage := []byte("steering-png")
	promptImage := []byte("prompt-png")
	for _, tc := range []struct {
		name        string
		images      []ImageAttachment
		wantImages  [][]byte
		wantHistory int
	}{
		{
			name:        "text-only opening prompt",
			wantImages:  [][]byte{steeringImage},
			wantHistory: 2,
		},
		{
			name:        "opening prompt carries an image",
			images:      []ImageAttachment{{MediaType: "image/png", Data: promptImage}},
			wantImages:  [][]byte{promptImage, steeringImage},
			wantHistory: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := newMiniMaxProfile("MiniMax-M2.7")
			if profile.AcceptsImageInput() {
				t.Fatal("test premise: the MiniMax fixture row must not accept image input")
			}
			dir := t.TempDir()
			entered := filepath.Join(dir, "opening-hook-entered")
			released := filepath.Join(dir, "opening-hook-released")
			hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{
				"UserPromptSubmit": []any{map[string]any{"hooks": []any{map[string]any{
					"type": "command",
					"command": "touch " + shellquote.Literal(entered) +
						"; while [ ! -e " + shellquote.Literal(released) + " ]; do sleep 0.02; done",
				}}}},
			}})
			if err != nil {
				t.Fatalf("encode hooks.json: %v", err)
			}
			pluginDir := writePluginHooks(t, "opening-steer-plugin", string(hooksJSON))
			adapter := &fakeAdapter{name: "minimax"}
			sess := newSession(t,
				withProfile(profile),
				withAdapter(adapter),
				withStateDir(t.TempDir()),
				withConfig(SessionConfig{
					PluginDirs: []string{pluginDir},
					testOnly:   testConfig{skipGitSnapshot: true},
				}),
			)
			if sess.hookRunner == nil {
				t.Fatal("test setup: the plugin's UserPromptSubmit hook did not reach a hook runner")
			}
			sess.appendTurn(schema.TurnUserInput, userImageMessage("what was in the old image?"))

			adapter.setSteps([]func(req llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					got := userMessageImages(req)
					if len(got) != len(tc.wantImages) {
						t.Errorf("first request received %d user image(s), want %d", len(got), len(tc.wantImages))
					}
					for i := range tc.wantImages {
						if i >= len(got) || !bytes.Equal(got[i], tc.wantImages[i]) {
							t.Errorf("first request image %d does not match the in-flight attachment it should carry", i)
						}
					}
					return agenttest.ToolCallResponse(communicateCall("done", "ok"))
				},
			})

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := sess.ProcessInput(ctx, "keep going", tc.images)
				done <- err
			}()
			testwait.Until(t, "the opening UserPromptSubmit hook to block", func() bool {
				_, statErr := os.Stat(entered)
				return statErr == nil
			})
			if ok, err := sess.trySteerWithImages("look at the new one", []ImageAttachment{{MediaType: "image/png", Data: steeringImage}}); err != nil || !ok {
				t.Fatalf("trySteerWithImages = %t, %v; want the steering admitted while the opening hook blocks", ok, err)
			}
			if err := os.WriteFile(released, nil, 0o600); err != nil {
				t.Fatalf("release the opening hook: %v", err)
			}
			if err := <-done; err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if got := len(adapter.Requests()); got == 0 {
				t.Fatal("no provider request recorded")
			}

			sess.mu.Lock()
			history := append([]schema.Turn(nil), sess.history...)
			sess.mu.Unlock()
			if got := userImagesInHistory(history); len(got) != tc.wantHistory {
				t.Fatalf("live history carries %d user image(s), want %d: the request projection must not mutate stored turns", len(got), tc.wantHistory)
			}
			data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
			if err != nil {
				t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
			}
			if got := userImagesInHistory(ResumeHistory(data.Entries)); len(got) != tc.wantHistory {
				t.Fatalf("reloaded history carries %d user image(s), want %d", len(got), tc.wantHistory)
			}
		})
	}
}

// TestImageBlindFallbackKeepsSteeringImageAdmittedAfterTurnStart covers the
// continuation fallback: the round keeps unfiltered turns and each dispatch
// target projects its own copy, so a text-only fallback must keep the steering
// image admitted after the turn started just as the primary does.
func TestImageBlindFallbackKeepsSteeringImageAdmittedAfterTurnStart(t *testing.T) {
	t.Parallel()
	r, client, primary, _ := fallbackMediaProfiles(t,
		registry.ProtocolOpenAIChat, registry.Caps{InputModalities: []string{"text"}},
		registry.ProtocolOpenAIChat, registry.Caps{InputModalities: []string{"text"}})
	if primary.AcceptsImageInput() {
		t.Fatal("test premise: the primary fixture row must not accept image input")
	}
	steeringImage := []byte("steering-png")
	primaryCalls := 0
	steeringAdmitted := false
	var sess *Session
	primaryAdapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(llm.Request) error {
			primaryCalls++
			if primaryCalls == 2 {
				return llm.ErrorFromHTTPStatus("gw", 404, "model not found", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			if !steeringAdmitted {
				steeringAdmitted = true
				if got := sess.consumeSteeringMessage(steeringMessage{
					Text:   "look at the new one",
					Images: []ImageAttachment{{MediaType: "image/png", Data: steeringImage}},
				}); got != steeringDelivered {
					t.Errorf("consumeSteeringMessage = %v, want steeringDelivered", got)
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID: "round-one", Name: "task_list", Arguments: []byte(`{}`), Type: "function",
				})
			}
			return agenttest.FinalResponse("primary")
		},
	}
	sawSteering := false
	fallbackAdapter := &agenttest.ScriptedAdapter{
		Provider: "gwb",
		Responder: func(req llm.Request) llm.Response {
			sawSteering = true
			got := userMessageImages(req)
			if len(got) != 1 || !bytes.Equal(got[0], steeringImage) {
				t.Errorf("text-only fallback received %d user image(s), want only the steering attachment admitted after the turn started", len(got))
			}
			return agenttest.FinalResponse("ok")
		},
	}
	client.Register(primaryAdapter)
	client.Register(fallbackAdapter)
	sess = newSession(t,
		withClient(client),
		withProfile(primary),
		withStateDir(t.TempDir()),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"gwb/fallback"},
			ResolveProfile: func(ref string) (*provider.Profile, error) { return provider.Resolve(r, ref) },
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	sess.appendTurn(schema.TurnUserInput, userImageMessage("what was in the old image?"))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "keep going", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !sawSteering {
		t.Fatal("the fallback never ran, so the assertion was vacuous")
	}
	if got := len(primaryAdapter.Requests()); got != 2 {
		t.Fatalf("primary requests = %d, want 2 so the fault lands after the steering was admitted", got)
	}
}

// TestImageBlindSkillRebuildKeepsSteeringImageAdmittedMidTurn covers the
// mid-turn skill rebuild: an appended skill notification rebuilds the request
// from the history the round already projected, so the steering image admitted
// after the turn started must survive that rebuild while the older transcript
// image stays out.
func TestImageBlindSkillRebuildKeepsSteeringImageAdmittedMidTurn(t *testing.T) {
	t.Parallel()
	profile := newMiniMaxProfile("MiniMax-M2.7")
	if profile.AcceptsImageInput() {
		t.Fatal("test premise: the MiniMax fixture row must not accept image input")
	}
	adapter := &fakeAdapter{name: "minimax"}
	sess := newSession(t,
		withProfile(profile),
		withAdapter(adapter),
		withStateDir(t.TempDir()),
	)
	sess.appendTurn(schema.TurnUserInput, userImageMessage("what was in the old image?"))
	sess.appendTurn(schema.TurnUserInput, admission.BuildUserInputMessage("start", nil, nil))
	steeringImage := []byte("steering-png")
	if got := sess.consumeSteeringMessage(steeringMessage{
		Text:   "look at the new one",
		Images: []ImageAttachment{{MediaType: "image/png", Data: steeringImage}},
	}); got != steeringDelivered {
		t.Fatalf("consumeSteeringMessage = %v, want steeringDelivered", got)
	}
	sess.mu.Lock()
	sess.turnBoundaries.InFlight = len(sess.history) - 1
	sess.turnBoundaries.Image = len(sess.history) - 1
	// One pending delivery obligation whose skill this session cannot follow
	// appends a typed failure notification, so the round rebuilds through
	// rebuildForAppendedSkillTurns.
	sess.skills.Lifecycle().Obligations = append(sess.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
		InvocationID: "inv-steering-image",
		Identity:     schema.SkillContentIdentity{Name: skill.GardeningMemorySkillName},
		Route:        "model_tool",
	})
	sess.skills.Lifecycle().Revision++
	sess.mu.Unlock()
	adapter.setSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var timings events.RoundTimings
	prepared, err := sess.prepareModelRequestWithError(ctx, 1, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	notificationJoined := false
	for _, m := range req.Messages {
		if note, ok := findSystemNotificationPart(m); ok && strings.Contains(note, skill.GardeningMemorySkillName) {
			notificationJoined = true
			break
		}
	}
	if !notificationJoined {
		t.Fatalf("the skill delivery notification for %q never joined the request, so the rebuild path did not run", skill.GardeningMemorySkillName)
	}
	got := userMessageImages(req)
	if len(got) != 1 || !bytes.Equal(got[0], steeringImage) {
		t.Fatalf("rebuilt text-only request received %d user image(s), want the steering attachment admitted after the turn started", len(got))
	}
	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if images := userImagesInHistory(history); len(images) != 2 {
		t.Fatalf("live history carries %d user image(s), want the original plus the steering one", len(images))
	}
}

// quotaWaitImageSwitchResult is the session and retry request produced by
// runQuotaWaitImageSwitch, together with the current-turn image payloads.
type quotaWaitImageSwitchResult struct {
	sess                       *Session
	retry                      llm.Request
	promptImage, steeringImage []byte
}

// runQuotaWaitImageSwitch drives one vision-model turn whose opening prompt
// and mid-turn steering both carry images. Its second round hits a usage limit;
// the user switches to an image-blind model while the call waits. When withOODA
// is true, an orientation marker is seeded before the turn so it sits between
// the image and replay boundaries after the switch. Returns the retry request
// the image-blind target received.
func runQuotaWaitImageSwitch(t *testing.T, withOODA bool) quotaWaitImageSwitchResult {
	t.Helper()
	vision := newAnthropicProfile("claude-opus-4-6")
	if !vision.AcceptsImageInput() {
		t.Fatal("test premise: vision profile must accept image input")
	}
	blind := newMiniMaxProfile("MiniMax-M2.7")
	if blind.AcceptsImageInput() {
		t.Fatal("test premise: blind profile must reject image input")
	}
	oldImage := []byte("old-history-png")
	promptImage := []byte("prompt-png")
	steeringImage := []byte("steering-png")

	var sess *Session
	anthropic := newFakeErrAdapter("anthropic", []func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			if got := sess.consumeSteeringMessage(steeringMessage{
				Text:   "and this one",
				Images: []ImageAttachment{{MediaType: "image/png", Data: steeringImage}},
			}); got != steeringDelivered {
				t.Errorf("consumeSteeringMessage = %v, want steeringDelivered", got)
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID: "round-one", Name: "task_list", Arguments: []byte(`{}`), Type: "function",
			}), nil
		},
		func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, usageLimitError(t, "anthropic", quotaResetAt)
		},
	})
	minimax := newFakeAdapter("minimax", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done", "ok"))
	})
	dir := t.TempDir()
	policy := llm.RetryPolicy{MaxRetries: 0}
	clk := agenttest.NewFakeClock()
	cfg := SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
		ResolveProfile: testResolverFull,
		clock:          clk,
	}
	if withOODA {
		cfg.ContextStrategy = "ooda"
	}
	sess = newSession(t,
		withAdapter(anthropic),
		withAdapter(minimax),
		withProfile(vision),
		withDir(dir),
		withStateDir(dir),
		withConfig(cfg),
	)
	sess.appendTurn(schema.TurnUserInput, admission.BuildUserInputMessage("what was in the old image?", []admission.InputImage{{
		MediaType: "image/png", Data: oldImage,
	}}, nil))
	if withOODA {
		mc, ok := sess.strategy.(*contextmgr.OODAStrategy)
		if !ok {
			t.Fatalf("expected *contextmgr.OODAStrategy, got %T", sess.strategy)
		}
		if err := mc.AfterAction(context.Background(), currentHistory(t, sess), sess.client); err != nil {
			t.Fatalf("AfterAction: %v", err)
		}
	}
	serveSession(t, sess)

	ctx := tripwireCtx(t)
	trip := ctx.Done()
	run := startInput(ctx, sess, "look at this", EntryUserInput, ImageAttachment{MediaType: "image/png", Data: promptImage})
	run.awaitQuotaWait(t, sess)
	if withOODA {
		sess.mu.Lock()
		history := append([]schema.Turn(nil), sess.history...)
		imageBaseline := sess.turnBoundaries.Image
		sess.mu.Unlock()
		markerIdx := indexOfSteeringMarker(history, "[SESSION ORIENTATION]")
		if markerIdx < 0 {
			t.Fatal("ooda orientation marker missing before the quota-wait switch — test setup invalid")
		}
		if markerIdx < imageBaseline {
			t.Fatalf("orientation marker at index %d sits before image baseline %d — test setup invalid", markerIdx, imageBaseline)
		}
	}
	if err := sess.SetModel("", "minimax/MiniMax-M2.7"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	run.awaitEnd(t, trip, "the model switch resumes the call")
	if run.err != nil {
		t.Fatalf("the input after the switch: %v", run.err)
	}

	all := append(append([]llm.Request{}, anthropic.Requests()...), minimax.Requests()...)
	var retry *llm.Request
	for i := range all {
		if all[i].Model == "MiniMax-M2.7" {
			r := all[i]
			retry = &r
		}
	}
	if retry == nil {
		t.Fatalf("no retry request on MiniMax-M2.7; anthropic=%d minimax=%d", len(anthropic.Requests()), len(minimax.Requests()))
	}
	return quotaWaitImageSwitchResult{
		sess:          sess,
		retry:         *retry,
		promptImage:   promptImage,
		steeringImage: steeringImage,
	}
}

// TestQuotaWaitModelSwitchKeepsCurrentTurnUserImages reproduces #7719: an
// opening prompt image plus an in-flight steering image are both current-turn
// attachments when the user switches to a text-only model during a quota wait.
// Moving the replay-provenance baseline past this turn's rounds must not move
// the image-ownership boundary: the retry still carries both current-turn
// images while older history stays projected out, and neither stored history
// nor the transcript loses an attachment.
func TestQuotaWaitModelSwitchKeepsCurrentTurnUserImages(t *testing.T) {
	res := runQuotaWaitImageSwitch(t, false)
	got := userMessageImages(res.retry)
	if len(got) != 2 || !bytes.Equal(got[0], res.promptImage) || !bytes.Equal(got[1], res.steeringImage) {
		t.Fatalf("retry on text-only target received %d user image(s); want both the opening prompt and steering images, with older history projected out", len(got))
	}
	res.sess.mu.Lock()
	history := append([]schema.Turn(nil), res.sess.history...)
	res.sess.mu.Unlock()
	if live := userImagesInHistory(history); len(live) != 3 {
		t.Fatalf("live history carries %d user image(s), want the older historical, opening prompt, and steering images", len(live))
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), res.sess.TranscriptPath(), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	if persisted := userImagesInHistory(ResumeHistory(data.Entries)); len(persisted) != 3 {
		t.Fatalf("persisted history carries %d user image(s), want the older historical, opening prompt, and steering images", len(persisted))
	}
}

// TestQuotaWaitModelSwitchWithOODAMarkerDoesNotMoveImageBaseline reproduces the
// reviewer-found divergence in #7719: when ooda refreshes its orientation
// marker during a full fold, the marker sits between the image-ownership
// boundary (still at the opening prompt) and the replay boundary (moved to
// len(history) by the quota-wait switch). The marker removal shifts the replay
// boundary by one, but must not decrement the image boundary past the opening
// prompt and let an older historical image survive the image-blind retry
// projection.
func TestQuotaWaitModelSwitchWithOODAMarkerDoesNotMoveImageBaseline(t *testing.T) {
	res := runQuotaWaitImageSwitch(t, true)
	got := userMessageImages(res.retry)
	if len(got) != 2 || !bytes.Equal(got[0], res.promptImage) || !bytes.Equal(got[1], res.steeringImage) {
		t.Fatalf("retry on text-only target received %d user image(s): %q; want only the opening prompt and steering images, with older history projected out", len(got), got)
	}
}

// fullLadderProfile returns an OpenAI profile whose effort ladder includes all
// six levels, so the profile clamps nothing away in these tests.
func fullLadderProfile(model string) *provider.Profile {
	return withEffortLevels(provider.NewOpenAIProfile(model), "minimal", "low", "medium", "high", "xhigh", "max")
}

// sessionMaxOnTheWire is what a session configured for "max" effort sends to
// an openai instance. The client shapes every request against its registry
// row before the adapter sees it (spec §7.5) and openai's effort ladder tops
// out at xhigh, so these tests read the clamped value where they mean "the
// session's own effort, unmodified by a task override".
const sessionMaxOnTheWire = "xhigh"

func taskEffortToolCall(id, args string) llm.Response {
	return llm.Response{Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: id, Name: "task_list", Arguments: json.RawMessage(args)},
		}},
	}}
}

func requireTaskEffortSchemaLevel(t *testing.T, req llm.Request, operation, level string) {
	t.Helper()
	for _, def := range req.Tools {
		if def.Name != "task_list" {
			continue
		}
		properties, ok := def.Parameters["properties"].(map[string]any)
		if !ok {
			t.Fatalf("task_list properties = %#v", def.Parameters["properties"])
		}
		operationSchema, ok := properties[operation].(map[string]any)
		if !ok {
			t.Fatalf("task_list %s schema = %#v", operation, properties[operation])
		}
		items, ok := operationSchema["items"].(map[string]any)
		if !ok {
			t.Fatalf("task_list %s items = %#v", operation, operationSchema["items"])
		}
		itemProperties, ok := items["properties"].(map[string]any)
		if !ok {
			t.Fatalf("task_list %s item properties = %#v", operation, items["properties"])
		}
		effortSchema, ok := itemProperties["reasoning_effort"].(map[string]any)
		if !ok {
			t.Fatalf("task_list %s reasoning_effort schema = %#v", operation, itemProperties["reasoning_effort"])
		}
		levels, ok := effortSchema["enum"].([]string)
		if !ok {
			t.Fatalf("task_list %s reasoning_effort enum = %#v", operation, effortSchema["enum"])
		}
		if slices.Contains(levels, level) {
			return
		}
		t.Fatalf("task_list %s reasoning_effort enum = %v, want stale level %q admitted by metadata", operation, levels, level)
	}
	t.Fatal("request has no task_list tool definition")
}

func requireTaskHandlerError(t *testing.T, req llm.Request, callID string) {
	t.Helper()
	for _, message := range req.Messages {
		for _, part := range message.Content {
			if part.ToolResult == nil || part.ToolResult.ToolCallID != callID {
				continue
			}
			if !part.ToolResult.IsError {
				t.Fatalf("task_list result %s is not an error: %#v", callID, part.ToolResult)
			}
			if part.ToolResult.PrevalOnly {
				t.Fatalf("task_list result %s was rejected before the handler: %#v", callID, part.ToolResult)
			}
			return
		}
	}
	t.Fatalf("request has no task_list result for %s", callID)
}

func requestEfforts(t *testing.T, reqs []llm.Request) []string {
	t.Helper()
	out := make([]string, len(reqs))
	for i, r := range reqs {
		if r.ReasoningEffort != nil {
			out[i] = *r.ReasoningEffort
		}
	}
	return out
}

// A per-task reasoning_effort must apply only to the rounds while that task is
// in progress: the wire sequence for a max session working task #1 (low) then
// task #2 (high) is max, max, low, high, then max again once the list is
// done — and the session's configured effort must survive untouched (issue
// #330: the override was written into s.cfg and the launch value was gone
// forever).
func TestSession_TaskEffortOverride_AppliesPerRoundOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return taskEffortToolCall("c1", `{"add":[{"type":"implement","description":"cheap step","prompt":"do cheap thing","reasoning_effort":"low"},{"type":"implement","description":"hard step","prompt":"do hard thing","reasoning_effort":"high"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c2", `{"update":[{"id":1,"status":"in_progress"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c3", `{"update":[{"id":1,"status":"done"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c4", `{"update":[{"id":2,"status":"done"}]}`)
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort: "max",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "work the plan", nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.Requests()
	if len(reqs) != 5 {
		t.Fatalf("expected 5 requests, got %d (efforts=%v)", len(reqs), requestEfforts(t, reqs))
	}
	want := []string{sessionMaxOnTheWire, sessionMaxOnTheWire, "low", "high", sessionMaxOnTheWire}
	got := requestEfforts(t, reqs)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("request efforts = %v, want %v (mismatch at request %d)", got, want, i)
		}
	}
	if effort := sess.ReasoningEffort(); effort != "max" {
		t.Fatalf("session configured effort = %q after tasks, want %q (task effort must not persist into session config)", effort, "max")
	}
}

func TestSession_RestoreTaskEffortMigration_ReachesProviderSafely(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		legacyEffort   string
		wantEffort     string
		wantTaskEffort string
	}{
		{name: "invalid inherits session", legacyEffort: "ultra", wantEffort: sessionMaxOnTheWire, wantTaskEffort: ""},
		{name: "valid override wins", legacyEffort: " HIGH ", wantEffort: "high", wantTaskEffort: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			// The stale level proves restore sanitization does not trust the
			// row's ladder to validate the task override.
			profile := withEffortLevels(provider.NewOpenAIProfile("gpt-5.2"),
				"minimal", "low", "medium", "high", "xhigh", "max", "ultra")

			seedClient := llm.NewClient()
			seedClient.Register(&fakeAdapter{name: "openai"})
			seedProfile := withTestSessionNamer(seedClient, profile)
			seed, err := NewSession(seedClient, seedProfile, execenv.NewLocalExecutionEnvironment(stateDir), SessionConfig{
				StateDir:        stateDir,
				ReasoningEffort: "max",
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			store := seed.getOrCreateTaskStore()
			if _, err := store.Append([]taskpkg.TaskInput{{
				Type:        taskpkg.TaskTypeImplement,
				Description: "persisted task",
				Prompt:      "resume this task",
			}}); err != nil {
				seed.Close()
				t.Fatalf("Append: %v", err)
			}
			if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
				seed.Close()
				t.Fatalf("Update: %v", err)
			}
			meta := seed.Meta()
			seed.Close()

			// Install a legacy file over the real saved task JSON, preserving the
			// task's identity and in-progress state while changing only effort.
			taskPath := filepath.Join(stateDir, "tasks", meta.ID+".json")
			legacyJSON, err := os.ReadFile(taskPath)
			if err != nil {
				t.Fatalf("read saved task JSON: %v", err)
			}
			var legacyTasks []taskpkg.Task
			if err := json.Unmarshal(legacyJSON, &legacyTasks); err != nil {
				t.Fatalf("unmarshal saved task JSON: %v", err)
			}
			legacyTasks[0].ReasoningEffort = tc.legacyEffort
			legacyJSON, err = json.Marshal(legacyTasks)
			if err != nil {
				t.Fatalf("marshal legacy task JSON: %v", err)
			}
			if err := os.WriteFile(taskPath, legacyJSON, 0o644); err != nil {
				t.Fatalf("install legacy task JSON: %v", err)
			}

			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("resumed") })
			client := llm.NewClient()
			client.Register(adapter)
			restoredProfile := withTestSessionNamer(client, profile)
			restored, err := RestoreSessionFromMeta(client, restoredProfile, execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
			if err != nil {
				t.Fatalf("RestoreSessionFromMeta: %v", err)
			}
			defer restored.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := restored.ProcessInput(ctx, "continue the persisted task", nil); err != nil {
				t.Fatalf("ProcessInput after restore: %v", err)
			}
			reqs := adapter.Requests()
			if len(reqs) != 1 {
				t.Fatalf("provider requests = %d, want one; efforts=%v", len(reqs), requestEfforts(t, reqs))
			}
			if got := requestEfforts(t, reqs)[0]; got != tc.wantEffort {
				t.Fatalf("provider effort = %q, want %q", got, tc.wantEffort)
			}
			for _, req := range reqs {
				if req.ReasoningEffort != nil && *req.ReasoningEffort == "ultra" {
					t.Fatal("invalid persisted effort reached provider request")
				}
			}
			tasks := restored.getOrCreateTaskStore().View()
			if len(tasks) != 1 || tasks[0].ID != 1 || tasks[0].Status != taskpkg.TaskInProgress || tasks[0].ReasoningEffort != tc.wantTaskEffort {
				t.Fatalf("restored task = %+v, want preserved identity/status and effort %q", tasks, tc.wantTaskEffort)
			}
		})
	}
}

// An invalid task effort must reject the entire task update before it can
// activate the task. Otherwise the next model request carries the invalid
// override and a provider that rejects it can leave autonomous wakeups retrying
// the same permanently poisoned request.
func TestSession_TaskListRejectsInvalidEffortBeforeActivatingTask(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requireTaskEffortSchemaLevel(t, req, "update", "ultra")
		return taskEffortToolCall("c1", `{"add":[{"type":"implement","description":"first guard","prompt":"keep the first request valid","reasoning_effort":"high"},{"type":"implement","description":"second guard","prompt":"keep the second request valid","reasoning_effort":"low"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c2", `{"update":[{"id":1,"status":"done","reasoning_effort":"max"},{"id":2,"status":"in_progress","reasoning_effort":"ultra"}]}`)
	}, func(req llm.Request) llm.Response {
		requireTaskHandlerError(t, req, "c2")
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	// Model metadata is an external boundary and may advertise a stale level.
	// The task handler must still enforce Evener's canonical vocabulary rather
	// than trusting the schema enum as its only validation.
	profile := withEffortLevels(provider.NewOpenAIProfile("gpt-5.2"),
		"minimal", "low", "medium", "high", "xhigh", "max", "ultra")
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort: "max",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "work the plan", nil); err != nil {
		t.Fatal(err)
	}

	tasks := sess.getOrCreateTaskStore().View()
	if len(tasks) != 2 {
		t.Fatalf("tasks = %#v, want the two valid appended tasks", tasks)
	}
	if tasks[0].Status != taskpkg.TaskOpen || tasks[0].ReasoningEffort != "high" || tasks[1].Status != taskpkg.TaskOpen || tasks[1].ReasoningEffort != "low" {
		t.Fatalf("tasks after rejected update = %#v, want both original open tasks unchanged", tasks)
	}
	if got, want := requestEfforts(t, f.Requests()), []string{sessionMaxOnTheWire, sessionMaxOnTheWire, sessionMaxOnTheWire}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("request efforts = %v, want %v (invalid task effort must not cross the provider boundary)", got, want)
	}
}

func TestSession_TaskListRejectsInvalidEffortBeforeAppendingTask(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requireTaskEffortSchemaLevel(t, req, "add", "ultra")
		return taskEffortToolCall("c1", `{"add":[{"type":"implement","description":"valid step","prompt":"must roll back with the batch","reasoning_effort":"high"},{"type":"implement","description":"poisoned step","prompt":"must not persist","reasoning_effort":"ultra"}]}`)
	}, func(req llm.Request) llm.Response {
		requireTaskHandlerError(t, req, "c1")
		return agenttest.FinalResponse("done")
	})
	c.Register(f)
	profile := withEffortLevels(provider.NewOpenAIProfile("gpt-5.2"),
		"minimal", "low", "medium", "high", "xhigh", "max", "ultra")
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{ReasoningEffort: "max"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "work the plan", nil); err != nil {
		t.Fatal(err)
	}
	if tasks := sess.getOrCreateTaskStore().View(); len(tasks) != 0 {
		t.Fatalf("tasks after rejected append = %#v, want none", tasks)
	}
}

// A task whose reasoning_effort is the "inherit" sentinel (needed because
// OpenAI strict mode force-requires the property, so the model cannot omit it)
// must not override anything: requests while it is in progress stay at the
// session's configured effort.
func TestSession_TaskEffortInherit_KeepsSessionEffort(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return taskEffortToolCall("c1", `{"add":[{"type":"implement","description":"a step","prompt":"do the thing","reasoning_effort":"inherit"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c2", `{"update":[{"id":1,"status":"in_progress"}]}`)
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "work the plan", nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.Requests()
	if len(reqs) != 3 {
		t.Fatalf("expected 3 requests, got %d (efforts=%v)", len(reqs), requestEfforts(t, reqs))
	}
	// The append and start must actually be accepted: "inherit" is a legal
	// enum value, stored as "no override".
	current, ok := sess.getOrCreateTaskStore().CurrentInProgress()
	if !ok || current.ID != 1 {
		t.Fatalf("task 1 is not in progress — a task with reasoning_effort %q must be accepted", "inherit")
	}
	if current.ReasoningEffort != "" {
		t.Fatalf("stored task effort = %q, want %q (inherit normalizes to no-override)", current.ReasoningEffort, "")
	}
	if got := requestEfforts(t, reqs); got[2] != "high" {
		t.Fatalf("request efforts = %v, want final request at session effort %q (inherit must mean no override)", got, "high")
	}
}

// Loop detection steers the model toward a different approach, but it must not
// silently raise the session's reasoning effort. A lower per-task override
// therefore stays in effect for the round after a detection.
func TestSession_LoopDetect_DoesNotEscalateTaskEffort(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return taskEffortToolCall("c1", `{"add":[{"type":"implement","description":"cheap step","prompt":"do cheap thing","reasoning_effort":"low"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c2", `{"update":[{"id":1,"status":"in_progress"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c3", `{"update":[{"id":1,"status":"in_progress"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c4", `{"update":[{"id":1,"status":"in_progress"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c5", `{"update":[{"id":1,"status":"in_progress"}]}`)
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("still working") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort:     "medium",
		LoopDetectionWindow: 4,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "work the plan", nil); err != nil {
		t.Fatal(err)
	}

	// Repeating the same update fires loop detection. It steers, and leaves the
	// configured effort alone.
	sess.mu.Lock()
	detections, effort := sess.loopDetectionCount, sess.cfg.ReasoningEffort
	sess.mu.Unlock()
	if detections != 1 {
		t.Fatalf("loopDetectionCount after repeated update = %d, want 1", detections)
	}
	if effort != "medium" {
		t.Fatalf("ReasoningEffort after loop detection = %q, want %q (no hidden escalation)", effort, "medium")
	}

	if _, err := sess.ProcessInput(ctx, "keep going", nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.Requests()
	if len(reqs) != 7 {
		t.Fatalf("expected 7 requests, got %d (efforts=%v)", len(reqs), requestEfforts(t, reqs))
	}
	got := requestEfforts(t, reqs)
	if got[2] != "low" {
		t.Fatalf("request efforts = %v, want request 2 at task override %q", got, "low")
	}
	if got[3] != "low" {
		t.Fatalf("request efforts = %v, want request 3 at task override %q (loop detection must not escalate effort)", got, "low")
	}
	if got[4] != "low" {
		t.Fatalf("request efforts = %v, want request 4 at task override %q (loop detection must not escalate effort)", got, "low")
	}
	if got[5] != "low" {
		t.Fatalf("request efforts = %v, want request 5 at task override %q (loop detection must not escalate effort)", got, "low")
	}
	if got[6] != "low" {
		t.Fatalf("request efforts = %v, want request 6 at task override %q (loop detection must not escalate effort)", got, "low")
	}
}

func TestEffectiveReasoningEffort(t *testing.T) {
	t.Parallel()
	cases := []struct {
		cfg, override string
		want          string
	}{
		{"max", "", "max"},
		{"max", "low", "low"},
		{"low", "high", "high"},
		{"", "low", "low"},
		{"", "", ""},
	}
	for _, tc := range cases {
		if got := effectiveReasoningEffort(tc.cfg, tc.override); got != tc.want {
			t.Errorf("effectiveReasoningEffort(%q, %q) = %q, want %q", tc.cfg, tc.override, got, tc.want)
		}
	}
}

func TestSession_TaskEffortSurvivesCompaction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort: "max",
		testOnly:        testConfig{contextStrategyOverride: compactionEventStrategy{emitCompaction: true}},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	store := sess.getOrCreateTaskStore()
	if _, err := store.Append([]taskpkg.TaskInput{{
		Type:            taskpkg.TaskTypeImplement,
		Description:     "compact step",
		Prompt:          "do the compact step",
		ReasoningEffort: "low",
	}}); err != nil {
		t.Fatalf("append task: %v", err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start task: %v", err)
	}

	ctx := context.Background()
	if _, err := sess.ProcessInput(ctx, "work through compaction", nil); err != nil {
		t.Fatal(err)
	}
	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected one request, got %d", len(reqs))
	}
	if got := requestEfforts(t, reqs)[0]; got != "low" {
		t.Fatalf("request effort after compaction = %q, want task override %q", got, "low")
	}
	if got := sess.ReasoningEffort(); got != "max" {
		t.Fatalf("session configured effort after compaction = %q, want %q", got, "max")
	}
}

func TestSession_TaskEffortSurvivesResumeWithoutClobberingConfig(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("before resume") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("after resume") })
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(stateDir), SessionConfig{
		ReasoningEffort: "max",
		StateDir:        stateDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	store := sess.getOrCreateTaskStore()
	if _, err := store.Append([]taskpkg.TaskInput{{
		Type:            taskpkg.TaskTypeImplement,
		Description:     "resume step",
		Prompt:          "do the resume step",
		ReasoningEffort: "low",
	}}); err != nil {
		t.Fatalf("append task: %v", err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start task: %v", err)
	}
	ctx := context.Background()
	if _, err := sess.ProcessInput(ctx, "work before resume", nil); err != nil {
		t.Fatal(err)
	}
	if got := sess.ReasoningEffort(); got != "max" {
		t.Fatalf("configured effort before resume = %q, want %q", got, "max")
	}
	sessionID := sess.id
	sess.Close()

	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got := meta.Config.ReasoningEffort; got != "max" {
		t.Fatalf("persisted configured effort = %q, want %q", got, "max")
	}
	restored, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()
	if _, err := restored.ProcessInput(ctx, "continue after resume", nil); err != nil {
		t.Fatal(err)
	}
	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected two requests across resume, got %d (efforts=%v)", len(reqs), requestEfforts(t, reqs))
	}
	if got := requestEfforts(t, reqs)[1]; got != "low" {
		t.Fatalf("resumed request effort = %q, want task override %q", got, "low")
	}
	if got := restored.ReasoningEffort(); got != "max" {
		t.Fatalf("resumed configured effort = %q, want %q", got, "max")
	}
}

func TestSession_LoopDetect_NoEscalationSurvivesResume(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return taskEffortToolCall("c1", `{}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c2", `{}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c3", `{}`)
	}, func(req llm.Request) llm.Response {
		return taskEffortToolCall("c4", `{}`)
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("before escalation") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("after resume") })
	c.Register(f)
	sess, err := NewSession(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(stateDir), SessionConfig{
		ReasoningEffort:     "medium",
		LoopDetectionWindow: 4,
		StateDir:            stateDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	store := sess.getOrCreateTaskStore()
	if _, err := store.Append([]taskpkg.TaskInput{{
		Type:            taskpkg.TaskTypeImplement,
		Description:     "escalation step",
		Prompt:          "do the escalation step",
		ReasoningEffort: "low",
	}}); err != nil {
		t.Fatalf("append task: %v", err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start task: %v", err)
	}
	ctx := context.Background()
	if _, err := sess.ProcessInput(ctx, "work before escalation", nil); err != nil {
		t.Fatal(err)
	}
	sess.mu.Lock()
	detections, effort := sess.loopDetectionCount, sess.cfg.ReasoningEffort
	sess.mu.Unlock()
	if detections != 1 {
		t.Fatalf("loopDetectionCount after repeated task view = %d, want 1", detections)
	}
	if effort != "medium" {
		t.Fatalf("ReasoningEffort after loop detection = %q, want %q (no hidden escalation)", effort, "medium")
	}
	sess.maybeAutoSave()
	sessionID := sess.id
	sess.Close()

	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	restored, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()
	if got := restored.cfg.ReasoningEffort; got != "medium" {
		t.Fatalf("resumed ReasoningEffort = %q, want %q (no sticky escalation)", got, "medium")
	}
	if _, err := restored.ProcessInput(ctx, "continue after escalation", nil); err != nil {
		t.Fatal(err)
	}
	reqs := f.Requests()
	if len(reqs) != 6 {
		t.Fatalf("expected six requests across escalation resume, got %d (efforts=%v)", len(reqs), requestEfforts(t, reqs))
	}
	efforts := requestEfforts(t, reqs)
	if efforts[4] != "low" {
		t.Fatalf("request efforts = %v, want request 4 at task override %q (loop detection must not escalate effort)", efforts, "low")
	}
	if efforts[5] != "low" {
		t.Fatalf("resumed request effort = %q, want the task override %q (loop detection must not escalate effort)", efforts[5], "low")
	}
}

// A plugin agent's template task with its own reasoning_effort must behave the
// same way as a model-authored task: the first request runs at the task's
// effort, but the session's configured effort survives (issue #330 clobber
// site 3: session_init wrote the template's effort into s.cfg).
func TestSession_PluginAgentTemplateTaskEffort_DoesNotClobberSessionEffort(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pluginDir := filepath.Join(root, "plugin")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), `{"name":"eff-plugin","version":"1.0.0"}`)
	write(filepath.Join(pluginDir, "agents", "eff-agent.md"), `---
name: eff-agent
description: effort template test agent
tasks:
  - title: Cheap step
    prompt: do the cheap thing
    reasoning_effort: low
---
EFF_AGENT_ROLE`)

	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, fullLadderProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(root), SessionConfig{
		ReasoningEffort: "max",
		NonInteractive:  true,
		PluginDirs:      []string{pluginDir},
		AgentName:       "eff-plugin:eff-agent",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if effort := sess.ReasoningEffort(); effort != "max" {
		t.Fatalf("session configured effort = %q after template init, want %q", effort, "max")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "work the plan", nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("no requests recorded")
	}
	if reqs[0].ReasoningEffort == nil || *reqs[0].ReasoningEffort != "low" {
		t.Fatalf("first request effort = %#v, want %q (template task override applies per-round)", reqs[0].ReasoningEffort, "low")
	}
	if effort := sess.ReasoningEffort(); effort != "max" {
		t.Fatalf("session configured effort = %q after first round, want %q", effort, "max")
	}
}
