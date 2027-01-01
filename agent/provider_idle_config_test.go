package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func newProviderIdleSession(t *testing.T, adapter llm.ProviderAdapter, profile *provider.Profile, cfg SessionConfig) *Session {
	t.Helper()
	sess := newSession(t, withAdapter(adapter), withProfile(profile), withConfig(cfg))
	drainSessionEvents(sess)
	return sess
}

func providerIdleConfig(t *testing.T, value string) SessionConfig {
	t.Helper()
	var cfg SessionConfig
	if err := json.Unmarshal([]byte(`{"provider_idle_timeout":"`+value+`"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestProviderIdleConfigPersistsAndBuildsRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{{"", 10 * time.Minute}, {"45s", 45 * time.Second}} {
		cfg := providerIdleConfig(t, tc.value)
		cfg.applyDefaults()
		restored := configFromSnapshot(cfg.toSnapshot())
		s := &Session{cfg: restored}
		req := s.buildModelRequest(NewOpenAIProfile("gpt-5.2"), "sys", nil, nil, "", 0)
		if req.AdapterTimeout.Request != 0 {
			t.Errorf("total deadline=%v, want disabled", req.AdapterTimeout.Request)
		}
		if req.AdapterTimeout.StreamRead != tc.want {
			t.Errorf("idle for %q=%v, want %v", tc.value, req.AdapterTimeout.StreamRead, tc.want)
		}
	}
}

func TestProviderIdleConfigRejectsInvalidDuration(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"-1s", "0s", "forever", "999999999999999999999h"} {
		cfg := providerIdleConfig(t, value)
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err == nil {
			s.Close()
			t.Errorf("accepted invalid idle duration %q", value)
		}
	}
}

func TestProviderIdleConfigResumeAndFrozenDelegate(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	frozen := SessionConfig{ProviderIdleTimeout: "45s"}.toSnapshot()
	child := subagentConfigFromFrozenDescriptor(frozen, SessionConfig{ProviderIdleTimeout: "2m"})
	if child.ProviderIdleTimeout != "45s" {
		t.Fatalf("frozen delegate timeout=%q", child.ProviderIdleTimeout)
	}
	for _, override := range []string{"", "2m", "-1s"} {
		meta := schema.SessionMeta{ID: "idle-resume", ProfileID: "openai", Model: "gpt-5.2", Config: frozen}
		restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{ProviderIdleTimeout: override, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}})
		if override == "-1s" {
			if err == nil {
				restored.Close()
				t.Fatal("restore accepted invalid duration")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		want := "45s"
		if override != "" {
			want = override
		}
		if got := restored.cfg.ProviderIdleTimeout; got != want {
			t.Errorf("restored idle=%q, want %q", got, want)
		}
		restored.Close()
	}
}

func TestProviderIdleCompactionFallbackUsesSessionPolicy(t *testing.T) {
	t.Parallel()
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model == "gpt-4.1-nano" {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "bad request", nil, nil)
		}
		return llm.Response{Message: llm.Assistant("summary")}, nil
	}
	sess := newProviderIdleSession(t, adapter, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"), SessionConfig{ProviderIdleTimeout: "45s"})
	if _, err := sess.contextMgr.ElicitNote(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	requests := adapter.Requests()
	if len(requests) != 2 || requests[0].Model != "gpt-4.1-nano" || requests[1].Model != "gpt-5.2" {
		t.Fatalf("expected cheap then session-model requests, got %+v", requests)
	}
	for _, req := range requests {
		if req.AdapterTimeout == nil || req.AdapterTimeout.StreamRead != 45*time.Second || req.AdapterTimeout.Request != 0 {
			t.Errorf("model %s timeout = %+v, want 45s idle and no total", req.Model, req.AdapterTimeout)
		}
	}
}

type visionIdleCaptureAdapter struct {
	fakeAdapter
	deadline bool
	request  llm.Request
}

func (a *visionIdleCaptureAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_, a.deadline = ctx.Deadline()
	a.request = req
	return llm.Response{Message: llm.Assistant("description")}, nil
}
func TestProviderIdleVisionUsesSessionPolicyWithoutTotalDeadline(t *testing.T) {
	t.Parallel()
	adapter := &visionIdleCaptureAdapter{name: "openai"}
	// The fixture is the text-only gpt-5.2-codex row: a session model that
	// sees tool-result images natively skips image descriptions by default,
	// and this test is about the idle policy the request carries.
	sess := newProviderIdleSession(t, adapter, NewOpenAIProfile("gpt-5.2-codex"), SessionConfig{ProviderIdleTimeout: "45s"})
	sess.describeImageCall(context.Background(), tool.ExecResult{ImageData: []byte("png"), ImageMediaType: "image/png"})
	if adapter.request.AdapterTimeout == nil {
		t.Fatal("vision request not captured")
	}
	if adapter.deadline {
		t.Error("vision request adds a default total context deadline")
	}
	if adapter.request.AdapterTimeout.Request != 0 {
		t.Errorf("vision total timeout=%v, want disabled", adapter.request.AdapterTimeout.Request)
	}
	if adapter.request.AdapterTimeout.StreamRead != 45*time.Second {
		t.Errorf("vision idle=%v, want configured 45s", adapter.request.AdapterTimeout.StreamRead)
	}
}

func TestProviderIdleAuxiliarySessionRequests(t *testing.T) {
	for _, value := range []string{"", "45s"} {
		for _, path := range []string{"compaction", "cheap caller", "naming", "prompt hook"} {
			t.Run(value+"/"+path, func(t *testing.T) {
				want := 10 * time.Minute
				if value != "" {
					want = 45 * time.Second
				}
				var captured []llm.Request
				adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
					captured = append(captured, req)
					return llm.Response{Message: llm.Assistant(`{"name":"Test Session"}`)}
				})
				sess := newProviderIdleSession(t, adapter, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"), SessionConfig{ProviderIdleTimeout: value, PluginDirs: []string{t.TempDir()}})
				sess.client.SetDefaultProvider("openai")
				ctx := context.Background()
				var err error
				switch path {
				case "compaction":
					_, err = sess.contextMgr.ElicitNote(ctx, nil, nil)
				case "cheap caller":
					_, err = sess.auxLLM.Complete(ctx, sess.currentProfile(), singlecall.CompleteRequest{
						Messages: []llm.Message{llm.User("summarize")},
					})
				case "prompt hook":
					sess.hookRunner.Add(plugin.HookUserPromptSubmit, plugin.RegisteredHook{Type: "prompt", Prompt: "check request"})
					sess.hookRunner.RunUserPromptSubmit(ctx, hooks.Input{})
				case "naming":
					err = sess.nameSessionFromText(ctx, naming.SourcePrompt, "test the session")
				}
				if err != nil {
					t.Fatal(err)
				}
				if len(captured) != 1 {
					t.Fatalf("captured %d requests, want 1", len(captured))
				}
				for _, req := range captured {
					if req.AdapterTimeout == nil {
						t.Fatal("auxiliary request omitted session timeout")
					}
					if req.AdapterTimeout.StreamRead != want {
						t.Errorf("idle = %v, want %v", req.AdapterTimeout.StreamRead, want)
					}
					if req.AdapterTimeout.Request != 0 {
						t.Errorf("total = %v, want disabled", req.AdapterTimeout.Request)
					}
				}
			})
		}
	}
}
