package hub

import (
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/testfs"
)

// corruptSavedMeta breaks the metadata file of an already-indexed session
// while leaving its transcript, sidecar, and any retained directories intact.
func corruptSavedMeta(t *testing.T, index *hubcore.PastIndex, session string) {
	t.Helper()
	entry, ok := index.FindIndexed(session)
	if !ok {
		t.Fatalf("fixture session %q is missing from the past index", session)
	}
	if err := os.WriteFile(schema.SessionMetaPath(entry.StateDir, session), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The scratch root resolves from the indexed session and its recorded
// identity, so a stopped session whose metadata file cannot be read keeps the
// directory its tools wrote into.
func TestScratchDocRootSurvivesAnUnreadableMeta(t *testing.T) {
	web, _, session, scratch := docScratchTestServer(t)
	corruptSavedMeta(t, web.cfg.Past, session)
	if got := sessionScratchRoot(t.Context(), web.cfg, "local:"+session); got != scratch {
		t.Fatalf("scratch root = %q, want the retained directory %q", got, scratch)
	}
}

// A delegate that shares its parent's environment resolves its scratch through
// the tree and owner identities its meta records; those identity fields are
// resident row facts, so the owner's directory stays reachable when the
// delegate's metadata file cannot be read.
func TestScratchDocRootUsesTheRowsDelegateIdentityWhenMetaIsUnreadable(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	delegate := hubtest.SessionID(t)
	treeRoot := hubtest.SessionID(t)
	envOwner := hubtest.SessionID(t)
	web, delegateID, ownerScratch, _ := delegateScratchTestServer(t, schema.SessionMeta{
		ID: delegate, UpdatedAt: time.Now(), OriginalPrompt: "shared-env delegate",
		EnvInfo:             schema.EnvironmentInfo{WorkingDir: t.TempDir()},
		ScratchTempDir:      base,
		ScratchTreeRootID:   treeRoot,
		ScratchDirSessionID: envOwner,
		IsSubagent:          true,
	}, base, treeRoot, envOwner)
	corruptSavedMeta(t, web.cfg.Past, delegateID)
	if got := sessionScratchRoot(t.Context(), web.cfg, "local:"+delegateID); got != ownerScratch {
		t.Fatalf("delegate scratch root = %q, want the env owner's directory %q", got, ownerScratch)
	}
}
