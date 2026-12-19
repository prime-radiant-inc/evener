package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// The personal AGENTS.md a resumed session reads belongs to whoever restores
// it: a hub passes its own concrete config root on resume exactly as it does
// on spawn, while the snapshot carries whatever was true when the session was
// created — nothing at all for a pre-feature session, a stale root for one
// whose hub moved. An empty override is the restorer's own answer too, not a
// request to keep the snapshot's: a hub with no resolvable config root reads no
// personal doc on resume, matching what Settings reports and what its fresh
// sessions do, and never a path a departed hub left behind.
func TestRestoreSessionAppliesTheAgentsDocOverride(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	persisted := SessionConfig{AgentsDocPath: "/old/AGENTS.md"}.toSnapshot()
	for _, tc := range []struct{ override, want string }{
		{override: "", want: ""},
		{override: "/new/AGENTS.md", want: "/new/AGENTS.md"},
	} {
		meta := schema.SessionMeta{ID: "agents-doc-resume", ProfileID: "openai", Model: "gpt-5.2", Config: persisted}
		restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{AgentsDocPath: tc.override, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}})
		if err != nil {
			t.Fatal(err)
		}
		if got := restored.cfg.AgentsDocPath; got != tc.want {
			t.Errorf("restored AgentsDocPath for override %q = %q, want %q", tc.override, got, tc.want)
		}
		restored.Close()
	}
}

// A stable delegate restarted from its frozen descriptor reads the personal
// doc of whoever is running the tree now, not the one named when it was
// frozen: after a resume through a hub whose config root moved, a root session
// and its delegates would otherwise load different personal instructions.
func TestFrozenDescriptorTakesTheAgentsDocPathFromTheLiveParent(t *testing.T) {
	t.Parallel()
	frozen := SessionConfig{AgentsDocPath: "/old/AGENTS.md"}.toSnapshot()
	got := subagentConfigFromFrozenDescriptor(frozen, SessionConfig{AgentsDocPath: "/hub/AGENTS.md"})
	if got.AgentsDocPath != "/hub/AGENTS.md" {
		t.Fatalf("frozen-descriptor AgentsDocPath = %q, want the live parent's %q (frozen was %q)", got.AgentsDocPath, "/hub/AGENTS.md", "/old/AGENTS.md")
	}
}

// A frozen-descriptor delegate shares the host-local MCP OAuth credential
// store of the process hosting the tree now, just like StateDir: the snapshot
// cannot carry a runtime root, and a direct CLI delegate must not fall back to
// a different store than its parent.
func TestFrozenDescriptorTakesMCPOAuthStoreRootFromTheLiveParent(t *testing.T) {
	t.Parallel()
	frozen := SessionConfig{MCPOAuthStoreRoot: "/old/mcp-oauth"}.toSnapshot()
	got := subagentConfigFromFrozenDescriptor(frozen, SessionConfig{MCPOAuthStoreRoot: "/live/mcp-oauth"})
	if got.MCPOAuthStoreRoot != "/live/mcp-oauth" {
		t.Fatalf("frozen-descriptor MCPOAuthStoreRoot = %q, want the live parent's %q", got.MCPOAuthStoreRoot, "/live/mcp-oauth")
	}
}

// The third path into a child's config, and the one the two rules above do not
// cover: a stable delegate restarted from its committed descriptor, whose
// snapshot names the path that was true when the delegate was frozen. A hub
// whose config root moved between runs would otherwise leave a resumed root
// session and the delegates it restores on different personal instructions.
func TestRestoredDelegateTakesTheAgentsDocPathFromTheLiveParent(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.AgentsDocPath = "/old/AGENTS.md"
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	root.cfg.AgentsDocPath = "/hub/AGENTS.md"

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()

	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	defer sub.sess.discardRestoredCandidate()
	if got := sub.sess.cfg.AgentsDocPath; got != "/hub/AGENTS.md" {
		t.Fatalf("restored delegate AgentsDocPath = %q, want the live parent's %q (the descriptor froze %q)", got, "/hub/AGENTS.md", "/old/AGENTS.md")
	}
}
