package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm/registry"
)

// While a turn runs, the protocol layer must NOT refuse a model switch: the
// session's SetModel queues it for the turn boundary (the composer's pick-
// mid-turn contract), so the handler relays to the hook and succeeds. The
// session owns the now-versus-boundary decision.
func TestHandleAppThreadModelSet_WhileProcessingReachesTheHook(t *testing.T) {
	s := NewServer(ServerConfig{})
	called := false
	s.SetModelFunc(func(string, string) error { called = true; return nil })
	s.SetProcessing(true)

	if _, err := s.handleAppThreadModelSet(context.Background(), appwire.ThreadModelSetParams{Model: "claude-x"}); err != nil {
		t.Fatalf("a mid-turn switch must not error at the protocol layer: %v", err)
	}
	if !called {
		t.Fatal("model hook must be invoked while a turn is active")
	}
}

func TestHandleAppThreadModelSet_HookErrorSurfacesAsWireError(t *testing.T) {
	s := NewServer(ServerConfig{})
	hookErr := errors.New("unknown instance: nope")
	s.SetModelFunc(func(string, string) error { return hookErr })

	_, err := s.handleAppThreadModelSet(context.Background(), appwire.ThreadModelSetParams{Model: "claude-x"})
	if err == nil {
		t.Fatal("expected an error from the hook")
	}
	if !strings.Contains(err.Error(), hookErr.Error()) {
		t.Fatalf("wire error should carry the hook message, got: %v", err)
	}
	if _, ok := errors.AsType[appwire.WireError](err); !ok {
		t.Fatalf("expected a structured appwire.WireError, got %T: %v", err, err)
	}
}

func TestHandleAppThreadModelSet_SuccessReturnsEmptyResponse(t *testing.T) {
	s := NewServer(ServerConfig{})
	var gotProvider, gotModel string
	called := false
	s.SetModelFunc(func(provider, model string) error { gotProvider, gotModel = provider, model; called = true; return nil })

	resp, err := s.handleAppThreadModelSet(context.Background(), appwire.ThreadModelSetParams{Model: "claude-x"})
	if err != nil {
		t.Fatalf("handleAppThreadModelSet: %v", err)
	}
	if resp != (appwire.EmptyResponse{}) {
		t.Fatalf("expected EmptyResponse, got %#v", resp)
	}
	if !called || gotModel != "claude-x" {
		t.Fatalf("hook not called as expected: called=%v got=%q", called, gotModel)
	}
	if gotProvider != "" {
		t.Fatalf("hook got provider %q for a ref-only request, want an empty provider", gotProvider)
	}
}

// The model id may itself contain slashes (an OpenRouter row is
// "anthropic/claude-opus-5"), so the provider the picker named must reach the
// session as its own argument. Folding the pair into one ref would let the
// resolver read the model's first segment as the instance and keep OpenRouter
// when the reader picked the direct Anthropic row.
func TestHandleAppThreadModelSet_PassesProviderAndSlashedModelApart(t *testing.T) {
	s := NewServer(ServerConfig{})
	var gotProvider, gotModel string
	s.SetModelFunc(func(provider, model string) error { gotProvider, gotModel = provider, model; return nil })

	if _, err := s.handleAppThreadModelSet(context.Background(), appwire.ThreadModelSetParams{
		ModelProvider: "openrouter",
		Model:         "anthropic/claude-x",
	}); err != nil {
		t.Fatalf("handleAppThreadModelSet: %v", err)
	}
	if gotProvider != "openrouter" || gotModel != "anthropic/claude-x" {
		t.Fatalf("hook got provider %q model %q, want the two halves unjoined", gotProvider, gotModel)
	}
}

func TestHandleAppThreadModelSet_ThreadReadReflectsNewModelWithNoInterveningTurn(t *testing.T) {
	s := NewServer(ServerConfig{})
	seedStatus(s, StatusInfo{SessionID: "s1", Model: "gpt-5.4", Profile: "openai"})
	s.SetModelFunc(func(provider, model string) error {
		// Mirrors serve.go: the hook itself refreshes the cached session info
		// synchronously after a successful switch, rather than waiting for the
		// next EventSessionStart (which never fires again mid-session). It
		// samples both halves off the committed profile, so the model is the
		// bare id and the instance is the profile, the way thread/read and the
		// cost lookup read them.
		s.UpdateSessionInfo("s1", model, provider)
		return nil
	})

	conn := newAppWireTestConn(t, s)
	appWireResponse(t, conn, appwire.MethodThreadModelSet, appwire.ThreadModelSetParams{ModelProvider: "anthropic", Model: "claude-opus-4-6"})
	thread := readThreadOverWire(t, s, "")
	if thread.ModelProvider != "claude-opus-4-6" || thread.Evener.Profile != "anthropic" {
		t.Fatalf("thread/read = %q on profile %q, want claude-opus-4-6 on anthropic with no intervening turn",
			thread.ModelProvider, thread.Evener.Profile)
	}
}

// A queued pick's acceptance must reach the status cache the same way a
// committed switch does: the model/set hook installs the pick synchronously
// for its own reply window, but a pick queued outside an RPC in flight (the
// deferred-failure retraction, a compact-at switch) has only the bridge's
// event effect. Without it, thread/read keeps naming the previous model with
// no corrective event behind it, which reads to a subscriber as the pick
// silently flipping back.
func TestSessionEventStatus_NextModelChangedRefreshesSessionInfo(t *testing.T) {
	s := NewServer(ServerConfig{})
	seedStatus(s, StatusInfo{SessionID: "s1", Model: "gpt-initial", Profile: "openai"})

	s.applySessionEventStatus(events.SessionEvent{
		Kind:      events.EventNextModelChanged,
		SessionID: "s1",
		Data:      events.NextModelChangedData{Provider: "openai", Model: "gpt-queued"},
	})

	thread := readThreadOverWire(t, s, "")
	if thread.ModelProvider != "gpt-queued" || thread.Evener.Profile != "openai" {
		t.Fatalf("thread/read = %q on profile %q, want the accepted pick gpt-queued on openai",
			thread.ModelProvider, thread.Evener.Profile)
	}
}

// A queued pick rewrites the pair thread/read returns for display, but the
// usage it reports was spent on the committed model, so the cost must price
// at the committed model's rates until the switch actually commits - not
// reprice the session's whole meter at a model that has not served a token.
func TestThreadReadPricesUsageAtTheCommittedModelWhileAPickIsAdvertised(t *testing.T) {
	s := NewServer(ServerConfig{})
	s.SetCostLookupFunc(func(ref string) *registry.Cost {
		switch ref {
		case "openai/gpt-5.2":
			return &registry.Cost{Input: 1, Output: 1}
		case "openai/gpt-5.4":
			return &registry.Cost{Input: 10, Output: 10}
		}
		return nil
	})
	seedStatus(s, StatusInfo{SessionID: "s1", Model: "gpt-5.2", Profile: "openai"})
	setEnvelope(s, func(e *stubThreadEnvelopeSource) {
		e.usage = &appwire.EvenerUsage{InputTokens: 100_000, OutputTokens: 100_000, TotalTokens: 200_000}
	})

	s.applySessionEventStatus(events.SessionEvent{
		Kind:      events.EventNextModelChanged,
		SessionID: "s1",
		Data:      events.NextModelChangedData{Provider: "openai", Model: "gpt-5.4"},
	})

	thread := readThreadOverWire(t, s, "")
	if thread.ModelProvider != "gpt-5.4" {
		t.Fatalf("thread/read model = %q, want the advertised pick gpt-5.4", thread.ModelProvider)
	}
	// 100_000/1e6*1 + 100_000/1e6*1 = $0.20 at the committed gpt-5.2's rates;
	// the same tokens at the queued gpt-5.4's rates would read ~$2.00.
	if thread.Evener.Cost != "~$0.20" {
		t.Fatalf("usage cost = %q, want ~$0.20: already-used tokens must stay priced at the committed model's rates", thread.Evener.Cost)
	}

	// Once the switch commits, both the display pair and the pricing pair move.
	s.applySessionEventStatus(events.SessionEvent{
		Kind:      events.EventModelChanged,
		SessionID: "s1",
		Data:      events.ModelChangedData{NewProvider: "openai", NewModel: "gpt-5.4"},
	})
	thread = readThreadOverWire(t, s, "")
	if thread.Evener.Cost != "~$2.00" {
		t.Fatalf("usage cost after the commit = %q, want ~$2.00 at the applied model's rates", thread.Evener.Cost)
	}
}

func TestHandleAppThreadVisionModelSet_RejectsWhileProcessing(t *testing.T) {
	s := NewServer(ServerConfig{})
	called := false
	s.SetVisionModelFunc(func(string) error { called = true; return nil })
	s.SetProcessing(true)

	if _, err := s.handleAppThreadVisionModelSet(context.Background(), appwire.ThreadVisionModelSetParams{VisionModel: "off"}); err == nil {
		t.Fatal("expected an error while a turn is processing")
	}
	if called {
		t.Fatal("vision-model hook must not be invoked while a turn is active")
	}
}

func TestHandleAppThreadVisionModelSet_HookReceivesTheSetting(t *testing.T) {
	s := NewServer(ServerConfig{})
	var got string
	s.SetVisionModelFunc(func(v string) error { got = v; return nil })

	if _, err := s.handleAppThreadVisionModelSet(context.Background(), appwire.ThreadVisionModelSetParams{VisionModel: "anthropic/claude-x"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	if got != "anthropic/claude-x" {
		t.Fatalf("hook got %q, want the ref unchanged", got)
	}
}

func TestHandleAppThreadVisionModelSet_HookErrorSurfacesAsWireError(t *testing.T) {
	s := NewServer(ServerConfig{})
	s.SetVisionModelFunc(func(string) error { return errors.New("vision model provider \"nope\" is not configured") })

	if _, err := s.handleAppThreadVisionModelSet(context.Background(), appwire.ThreadVisionModelSetParams{VisionModel: "nope/m"}); err == nil {
		t.Fatal("hook error must surface")
	}
}

func TestServerAppWireThreadModelSet(t *testing.T) {
	hookErr := errors.New("unknown instance: nope")
	for _, tc := range []struct {
		name         string
		processing   bool
		provider     string
		model        string
		hook         func(gotProvider, gotModel *string, called *bool) error
		wantErr      bool
		wantMessage  string
		checkEmpty   bool
		wantCalled   bool
		checkModel   bool
		wantProvider string
		wantModel    string
	}{
		{
			name:       "while processing reaches the hook",
			processing: true,
			model:      "claude-x",
			hook: func(_, gotModel *string, called *bool) error {
				*called = true
				return nil
			},
			wantCalled: true,
		},
		{
			name:        "hook error surfaces as wire error",
			model:       "claude-x",
			hook:        func(_, _ *string, _ *bool) error { return hookErr },
			wantErr:     true,
			wantMessage: hookErr.Error(),
		},
		{
			name:  "success returns empty response",
			model: "claude-x",
			hook: func(gotProvider, gotModel *string, called *bool) error {
				*called = true
				*gotProvider, *gotModel = "", "claude-x"
				return nil
			},
			checkEmpty: true,
			wantCalled: true,
			checkModel: true,
			wantModel:  "claude-x",
		},
		{
			name:     "provider and slashed model stay apart",
			provider: "openrouter",
			model:    "anthropic/claude-x",
			hook: func(gotProvider, gotModel *string, _ *bool) error {
				*gotProvider, *gotModel = "openrouter", "anthropic/claude-x"
				return nil
			},
			checkModel:   true,
			wantProvider: "openrouter",
			wantModel:    "anthropic/claude-x",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(ServerConfig{})
			var gotProvider, gotModel string
			called := false
			s.SetModelFunc(func(provider, model string) error {
				return tc.hook(&gotProvider, &gotModel, &called)
			})
			s.SetProcessing(tc.processing)
			conn := newAppWireTestConn(t, s)
			params := appwire.ThreadModelSetParams{ModelProvider: tc.provider, Model: tc.model}
			if tc.wantErr {
				werr := appWireCallError(t, conn, appwire.MethodThreadModelSet, params)
				if tc.wantMessage != "" && !strings.Contains(werr.Message, tc.wantMessage) {
					t.Fatalf("wire error should carry %q, got: %+v", tc.wantMessage, werr)
				}
				return
			}
			out := appWireCall[appwire.EmptyResponse](t, conn, appwire.MethodThreadModelSet, params)
			if tc.checkEmpty && out != (appwire.EmptyResponse{}) {
				t.Fatalf("expected EmptyResponse, got %#v", out)
			}
			if tc.wantCalled && !called {
				t.Fatal("model hook was not called")
			}
			if tc.checkModel && (gotProvider != tc.wantProvider || gotModel != tc.wantModel) {
				t.Fatalf("hook got provider %q model %q, want %q and %q", gotProvider, gotModel, tc.wantProvider, tc.wantModel)
			}
		})
	}
}

func TestServerAppWireThreadVisionModelSet(t *testing.T) {
	for _, tc := range []struct {
		name       string
		processing bool
		setting    string
		hook       func(got *string, called *bool) error
		wantErr    bool
		wantCalled bool
		wantGot    string
	}{
		{
			name:       "rejects while processing",
			processing: true,
			setting:    "off",
			hook: func(_ *string, called *bool) error {
				*called = true
				return nil
			},
			wantErr: true,
		},
		{
			name:    "hook receives the setting",
			setting: "anthropic/claude-x",
			hook: func(got *string, called *bool) error {
				*called = true
				*got = "anthropic/claude-x"
				return nil
			},
			wantCalled: true,
			wantGot:    "anthropic/claude-x",
		},
		{
			name:    "hook error surfaces as wire error",
			setting: "nope/m",
			hook: func(_ *string, _ *bool) error {
				return errors.New("vision model provider \"nope\" is not configured")
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(ServerConfig{})
			var got string
			called := false
			s.SetVisionModelFunc(func(setting string) error {
				return tc.hook(&got, &called)
			})
			s.SetProcessing(tc.processing)
			conn := newAppWireTestConn(t, s)
			params := appwire.ThreadVisionModelSetParams{VisionModel: tc.setting}
			if tc.wantErr {
				appWireCallError(t, conn, appwire.MethodThreadVisionModelSet, params)
				if called {
					t.Fatal("vision-model hook must not run on a rejected request")
				}
				return
			}
			appWireResponse(t, conn, appwire.MethodThreadVisionModelSet, params)
			if tc.wantCalled && !called {
				t.Fatal("vision-model hook was not called")
			}
			if tc.wantCalled && got != tc.wantGot {
				t.Fatalf("hook got %q, want %q", got, tc.wantGot)
			}
		})
	}
}
