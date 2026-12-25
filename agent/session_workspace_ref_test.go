package agent

import (
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A claim counts once it is saved. A withdrawal counts at once: a save that
// succeeds later must not bring the claim back.
func TestSetWorkspaceRefWhileTheDiskRefusesWrites(t *testing.T) {
	dir := t.TempDir()
	s, err := NewSession(llm.NewClient(), provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{StateDir: dir, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	refuse := func(ref string) {
		t.Helper()
		s.cfg.testOnly.metaFS = afero.NewReadOnlyFs(afero.NewOsFs())
		defer func() { s.cfg.testOnly.metaFS = nil }()
		if err := s.SetWorkspaceRef(ref); err == nil {
			t.Fatal("a refused save reported success")
		}
	}
	saved := func() string {
		t.Helper()
		if err := s.Rename("a later save"); err != nil {
			t.Fatal(err)
		}
		meta, err := schema.LoadSessionMeta(dir, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		return meta.WorkspaceRef
	}

	refuse("local:opened")
	if got := saved(); got != "" {
		t.Errorf("an unsaved claim was saved later as %q", got)
	}
	if err := s.SetWorkspaceRef("local:opened"); err != nil {
		t.Fatal(err)
	}
	refuse("")
	if got := saved(); got != "" {
		t.Errorf("a withdrawn claim came back as %q", got)
	}
}
