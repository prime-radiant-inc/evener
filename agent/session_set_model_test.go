package agent

import (
	"bytes"
	"context"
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

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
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

// TestUnrepresentableContentKinds_ProtocolTable pins the per-protocol policy so
// the switch preflight and the request builders cannot drift: every protocol
// whose builder hard-errors or silently drops a kind must be named here.
func TestUnrepresentableContentKinds_ProtocolTable(t *testing.T) {
	t.Parallel()
	doc := llm.ContentDocument
	aud := llm.ContentAudio
	both := map[llm.ContentKind]bool{doc: true, aud: true}
	audioOnly := map[llm.ContentKind]bool{aud: true}
	cases := []struct {
		protocol string
		want     map[llm.ContentKind]bool
	}{
		{registry.ProtocolAnthropic, audioOnly},
		{registry.ProtocolGoogle, both},
		{registry.ProtocolOpenAIChat, both},
		{registry.ProtocolOpenAIResponses, audioOnly},
		{"some-future-protocol", nil},
	}
	for _, tc := range cases {
		got := unrepresentableContentKinds(tc.protocol)
		if len(got) != len(tc.want) {
			t.Errorf("unrepresentableContentKinds(%q) = %v, want %v", tc.protocol, got, tc.want)
			continue
		}
		for k, v := range tc.want {
			if got[k] != v {
				t.Errorf("unrepresentableContentKinds(%q)[%v] = %v, want %v", tc.protocol, k, got[k], v)
			}
		}
	}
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

// TestUnrepresentableHistoryKinds_UnknownProtocol covers the early return
// when unrepresentableContentKinds returns nil for a protocol with no
// restricted kinds.
func TestUnrepresentableHistoryKinds_UnknownProtocol(t *testing.T) {
	t.Parallel()
	history := newSetModelHistoryWithContent(llm.ContentDocument)
	got := unrepresentableHistoryKinds(history, "unknown-protocol")
	if got != nil {
		t.Fatalf("expected nil for an unknown protocol, got %v", got)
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

// Helper: create a history with a specific content kind.
func newSetModelHistoryWithContent(kind llm.ContentKind) []schema.Turn {
	return []schema.Turn{
		{
			Message: llm.Message{
				Role: llm.RoleUser,
				Content: []llm.ContentPart{
					{Kind: kind, Text: "test"},
				},
			},
		},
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
