package agent

import (
	"strings"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

// When the primary fails over to a same-provider fallback whose model supports
// FEWER effort levels, the fallback request must clamp to the FALLBACK model's
// levels — not the primary's. WithModel keeps the primary's levels for anthropic,
// so the clamp consults the catalog for the fallback model.
//
// Primary claude-opus-4-6 supports "max"; the fallbacks top out at "high" (per
// the embedded catalog), so a "max" request must reach each fallback as "high".
// The cases also exercise the [1m] 1M-context suffix (stripped before catalog
// lookup) and a date-versioned ID (inherits the family's catalog levels).
func TestFallbackChain_ClampsToFallbackModelLevels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		fallback      string
		sessionEffort string
		want          string
		wantEffortMsg string
	}{
		{
			name:          "PlainFallbackModel",
			fallback:      "claude-opus-4-5",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to the fallback model's catalog levels)",
		},
		{
			name:          "1MSuffix",
			fallback:      "claude-opus-4-5[1m]",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to opus-4-5 catalog levels after stripping [1m])",
		},
		{
			name:          "DatedFallbackToFamilyLevels",
			fallback:      "claude-opus-4-5-20251101[1m]",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to the opus-4-5 family levels for the dated [1m] fallback)",
		},
		{
			// The fallback applies the same rule as the primary path: with
			// no effort configured, a reasoning model gets the default,
			// clamped to its own levels, rather than a reasoning-less request.
			name:          "UnsetGetsDefault",
			fallback:      "claude-opus-4-5",
			sessionEffort: "",
			want:          "medium",
			wantEffortMsg: "fallback effort = %q, want medium (the default, within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredLow",
			fallback:      "claude-opus-4-5",
			sessionEffort: "low",
			want:          "low",
			wantEffortMsg: "fallback effort = %q, want low (a configured low effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredMedium",
			fallback:      "claude-opus-4-5",
			sessionEffort: "medium",
			want:          "medium",
			wantEffortMsg: "fallback effort = %q, want medium (a configured medium effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredHigh",
			fallback:      "claude-opus-4-5",
			sessionEffort: "high",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (a configured high effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredXhighClamps",
			fallback:      "claude-opus-4-5",
			sessionEffort: "xhigh",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (xhigh clamped to opus-4-5's levels)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := llm.NewClient()
			var fbEffort string
			fbInvoked := false
			permErr := llm.ErrorFromHTTPStatus("anthropic", 403, "primary denied", nil, nil)

			f := &agenttest.ModelTrackingAdapter{
				Provider: "anthropic",
				Respond: func(req llm.Request) (llm.Response, error) {
					switch req.Model {
					case "claude-opus-4-6":
						return llm.Response{}, permErr
					case tc.fallback:
						fbInvoked = true
						if req.ReasoningEffort != nil {
							fbEffort = *req.ReasoningEffort
						}
						return agenttest.FinalResponse("fallback answered"), nil
					}
					t.Errorf("unexpected model %q", req.Model)
					return llm.Response{}, nil
				},
			}
			c.Register(f)

			policy := llm.RetryPolicy{MaxRetries: 0}
			sess, err := NewSession(c, withTestSessionNamer(c, newAnthropicProfile("claude-opus-4-6")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
				StateDir:        dir,
				LLMRetryPolicy:  &policy,
				ModelFallbacks:  []string{tc.fallback},
				ReasoningEffort: tc.sessionEffort,
				testOnly:        testConfig{metaFS: afero.NewMemMapFs()},
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			defer sess.Close()
			go func() {
				for range sess.Events() {
				}
			}()

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
				t.Fatalf("ProcessInput: %v (fallback should succeed)", err)
			}
			if !fbInvoked {
				t.Fatal("fallback model was not invoked")
			}
			if fbEffort != tc.want {
				t.Fatalf(tc.wantEffortMsg, fbEffort)
			}
		})
	}
}

// A fallback carrying both a dated snapshot and the "[1m]" suffix
// ("claude-opus-4-5-20251101[1m]") must still resolve the opus-4-5 family's
// effort ladder — the registry folds the dated suffix onto the base row and
// the "[1m]" row is an alias of it — otherwise a "max" request reaches the
// 4.5 fallback unclamped.
func TestFallbackChain_ClampsQualifiedDatedFallbackToFamilyLevels(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	var fbEffort, fbModel string
	fbInvoked := false
	permErr := llm.ErrorFromHTTPStatus("anthropic", 403, "primary denied", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "anthropic",
		Respond: func(req llm.Request) (llm.Response, error) {
			if strings.Contains(req.Model, "opus-4-6") {
				return llm.Response{}, permErr
			}
			fbInvoked = true
			fbModel = req.Model
			if req.ReasoningEffort != nil {
				fbEffort = *req.ReasoningEffort
			}
			return agenttest.FinalResponse("fallback answered"), nil
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, newAnthropicProfile("claude-opus-4-6"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:        dir,
		LLMRetryPolicy:  &policy,
		ModelFallbacks:  []string{"claude-opus-4-5-20251101[1m]"},
		ReasoningEffort: "max",
		testOnly:        testConfig{metaFS: afero.NewMemMapFs()},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !fbInvoked {
		t.Fatal("fallback model was not invoked")
	}
	if fbEffort != "high" {
		t.Fatalf("fallback effort = %q for model %q, want high (max clamped to the opus-4-5 family the dated/[1m] ref resolves to)", fbEffort, fbModel)
	}
}
