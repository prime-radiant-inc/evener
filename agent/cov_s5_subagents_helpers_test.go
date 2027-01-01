package agent

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/plugin"
)

func TestS5Cov_CloneMaps(t *testing.T) {
	t.Parallel()
	if cloneMap(nil) != nil {
		t.Error("cloneMap(nil) should be nil")
	}
	if cloneShallowMap(nil) != nil {
		t.Error("cloneShallowMap(nil) should be nil")
	}
	in := map[string]any{"a": "x", "n": float64(2)}
	if got := cloneMap(in); !reflect.DeepEqual(got, in) {
		t.Errorf("cloneMap round-trip = %v, want %v", got, in)
	}
	shallow := cloneShallowMap(in)
	if !reflect.DeepEqual(shallow, in) {
		t.Errorf("cloneShallowMap = %v, want %v", shallow, in)
	}
	// Mutating the clone must not touch the original.
	shallow["a"] = "y"
	if in["a"] != "x" {
		t.Error("cloneShallowMap should not alias the source")
	}
}

func TestS5Cov_LocalEnvPolicyName(t *testing.T) {
	t.Parallel()
	cases := map[execenv.EnvVarPolicy]string{
		execenv.EnvPolicyAll:      "all",
		execenv.EnvPolicyNone:     "none",
		execenv.EnvPolicyCoreOnly: "core_only",
		execenv.EnvPolicyDefault:  "default",
	}
	for policy, want := range cases {
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		env.EnvPolicy = policy
		if got := localEnvPolicyName(env); got != want {
			t.Errorf("localEnvPolicyName(%v) = %q, want %q", policy, got, want)
		}
	}
	// A non-local environment has no policy label.
	if got := localEnvPolicyName(nil); got != "" {
		t.Errorf("nil env policy name = %q, want empty", got)
	}
}

func TestS5Cov_RestoreFrozenSkillBodies(t *testing.T) {
	t.Parallel()
	descriptor := delegatestore.Descriptor{}
	// No names, no bodies → (nil, nil).
	if bodies, err := descriptor.RestoreFrozenSkillBodies(); err != nil || bodies != nil {
		t.Errorf("empty → %v, %v", bodies, err)
	}
	// Names without bodies → error.
	descriptor = delegatestore.Descriptor{FrozenSkillNames: []string{"tdd"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("names without bodies should error")
	}
	// Bodies without names → error.
	descriptor = delegatestore.Descriptor{FrozenSkillBodies: []string{"body"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("bodies without names should error")
	}
	// Count mismatch → error.
	descriptor = delegatestore.Descriptor{FrozenSkillNames: []string{"a", "b"}, FrozenSkillBodies: []string{"body"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("count mismatch should error")
	}
	// A blank body → error.
	descriptor = delegatestore.Descriptor{FrozenSkillNames: []string{"a"}, FrozenSkillBodies: []string{"  "}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("blank body should error")
	}
	// Success.
	descriptor = delegatestore.Descriptor{FrozenSkillNames: []string{"a", "b"}, FrozenSkillBodies: []string{"ba", "bb"}}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil || len(bodies) != 2 {
		t.Errorf("success case failed: %v %v", bodies, err)
	}
}

func TestS5Cov_SubagentNeedsCommunicateNudge(t *testing.T) {
	t.Parallel()
	if !subagentNeedsCommunicateNudge(nil) {
		t.Error("nil agent should need the nudge")
	}
	if !subagentNeedsCommunicateNudge(&plugin.Agent{PluginName: "builtin", Name: "subagent"}) {
		t.Error("builtin subagent should need the nudge")
	}
	if subagentNeedsCommunicateNudge(&plugin.Agent{PluginName: "builtin", Name: "explorer"}) {
		t.Error("a named agent should not need the nudge")
	}
}

// uncomparableEnv is an execution environment Go cannot compare with `==`: a
// struct VALUE carrying a map. Nothing calls its methods; the embedded
// interface is there to satisfy the type.
type uncomparableEnv struct {
	execenv.ExecutionEnvironment
	roots map[string]string
}

// Environment ownership is decided by identity — a child settles the
// environment it holds unless that is the very object its live parent works in
// — so the comparison has to answer for any environment a session can run on,
// including a double whose dynamic type `==` refuses to compare.
func TestS5Cov_SameEnvironment(t *testing.T) {
	t.Parallel()
	first := execenv.NewLocalExecutionEnvironment(t.TempDir())
	second := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if !sameEnvironment(first, first) {
		t.Error("an environment is not the same as itself")
	}
	if sameEnvironment(first, second) {
		t.Error("two distinct environments compared equal")
	}
	if sameEnvironment(first, first.WithWorkingDirectory(t.TempDir())) {
		t.Error("a clone compared equal to the environment it was built from")
	}
	if !sameEnvironment(nil, nil) {
		t.Error("two absent environments are not the same")
	}
	if sameEnvironment(first, nil) || sameEnvironment(nil, first) {
		t.Error("an environment compared equal to none at all")
	}
	// `==` would panic on this pair rather than answer.
	one := uncomparableEnv{roots: map[string]string{"a": "b"}}
	if sameEnvironment(one, one) {
		t.Error("an environment nothing can alias compared equal")
	}
	if sameEnvironment(first, one) {
		t.Error("environments of different types compared equal")
	}
}
