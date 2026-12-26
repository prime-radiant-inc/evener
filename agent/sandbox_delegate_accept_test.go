package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

// A delegate, with or without its own box, whose working directory leads into
// another repository is refused, including one inside the parent's workspace that
// is now a link.
func TestDelegateRefusesAWorkingDirectoryInAnotherRepository(t *testing.T) {
	lane, home := sbxLane(t)
	otherLane, _ := sbxLane(t)
	facts := sbxBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, lane)

	link := filepath.Join(lane, "delegate-dir")
	if err := os.Symlink(otherLane, link); err != nil {
		t.Fatal(err)
	}
	net := true
	own := &sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}
	for _, dir := range []string{otherLane, link} {
		for _, requested := range []*sandbox.SandboxPolicy{nil, own} {
			_, _, err := parent.prepareSubagentEnvironment(dir, requested)
			if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
				t.Errorf("delegate at %s (own box %v) was not refused: %v", dir, requested != nil, err)
			}
		}
	}
	if _, _, err := parent.prepareSubagentEnvironment(lane, own); err != nil {
		t.Errorf("a delegate in the parent's own worktree was refused: %v", err)
	}
}

// A delegate in a workspace whose .git is a link, with or without its own box,
// is refused once the link leads to another repository in the workspace, and
// accepted again when the identical link is back.
func TestDelegateRefusesAChangedGitLink(t *testing.T) {
	work, home := testfs.CanonicalTempDir(t), t.TempDir()
	sbxGit(t, work, "init", "-q", "second")
	sbxGit(t, work, "init", "-q", "real")
	link := filepath.Join(work, ".git")
	relink := func(target string) {
		t.Helper()
		if err := os.RemoveAll(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	relink("real/.git")
	facts := sbxBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, work)

	net := true
	own := &sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}
	for _, requested := range []*sandbox.SandboxPolicy{nil, own} {
		relink("second/.git")
		_, _, err := parent.prepareSubagentEnvironment(work, requested)
		if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
			t.Errorf("a delegate (own box %v) adopted the changed link: %v", requested != nil, err)
		}
		relink("real/.git")
		if _, _, err := parent.prepareSubagentEnvironment(work, requested); err != nil {
			t.Errorf("a delegate (own box %v) was refused with the recorded link back: %v", requested != nil, err)
		}
	}
}

// A cold delegate restore whose saved working directory is now a link into
// another repository is refused, and nothing is written there.
func TestDelegateRestoreRefusesAWorkingDirectoryThatIsNowALink(t *testing.T) {
	lane, home := sbxLane(t)
	otherLane, _ := sbxLane(t)
	facts := sbxBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, lane)

	workdir := filepath.Join(lane, "delegate-dir")
	if err := os.Mkdir(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	childID := identifier.MustNewSessionID()
	descriptor := delegatestore.Descriptor{
		ChildSessionID:    childID,
		TranscriptRef:     encodeRef("", childID),
		OwnerSessionID:    parent.id,
		VisibleSessionID:  parent.id,
		Task:              "work in the delegate directory",
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		FrozenRolePrompt:  defaultSubagentInstructions,
		ToolNameCeiling:   []string{"communicate", "write_file"},
		WorkingDir:        workdir,
		LocalEnvPolicy:    "default",
		Resumable:         true,
	}
	descriptor.Config.AgentName = "subagent"
	saveColdRestorableChild(t, parent.stateDir, schema.SessionMeta{}, childID, parent.id, descriptor.Task, workdir, 1)

	if err := os.Remove(workdir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherLane, workdir); err != nil {
		t.Fatal(err)
	}
	before := dirNames(t, otherLane)
	_, _, err := (delegateRuntime{owner: parent}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: identifier.MustNewDelegateID()},
		ctx:        context.Background(),
		descriptor: descriptor,
	})
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Fatalf("a restore into another repository was not refused: %v", err)
	}
	if after := dirNames(t, otherLane); !slices.Equal(before, after) {
		t.Errorf("the refused restore wrote into the other repository: %v -> %v", before, after)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
