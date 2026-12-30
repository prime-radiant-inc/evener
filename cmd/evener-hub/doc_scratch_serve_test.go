package hub

// Tests for the scratch root the doc routes serve. A session's named scratch
// directory — the tree its meta records, where tools put screenshots and other
// session-local output — is a third served boundary beside the working
// directory and the retained artifacts directory, for absolute paths only. The
// load-bearing requirements are the same ones the artifacts root carries: an
// absolute path inside the session's own scratch is served through the same
// containment and open discipline, a path anywhere else is refused, a relative
// path never retargets to a second root, and a session fenced for deletion
// serves nothing from it.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/rendezvous"
)

// docScratchTestServer seeds a past session whose meta records a scratch temp
// base, creates that session's scratch directory in the base, and returns the
// WebServer, the session's cwd, its id and the scratch directory.
func docScratchTestServer(t *testing.T) (*WebServer, string, string, string) {
	t.Helper()
	root := t.TempDir()
	cwd := t.TempDir()
	// The hub serves scratch from the symlink-resolved base, and a session
	// names its scratch files by that path, so the fixture base is canonical.
	base := testfs.CanonicalTempDir(t)
	proj := filepath.Join(root, "projects", "project-docs-0000000000")
	sessionID := "02wMz5Txv1C3Hut0M8GCeB"
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID: sessionID, UpdatedAt: time.Now(), OriginalPrompt: "scratch session",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: cwd},
		ScratchTempDir: base,
	}); err != nil {
		t.Fatal(err)
	}
	scratch := scratchTreePath(base, sessionID, sessionID)
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: idx})
	return web, cwd, sessionID, scratch
}

// scratchTreePath names a session's scratch directory through the allocator's
// own composer, so the fixture cannot drift from the layout it pins.
func scratchTreePath(base, rootID, sessionID string) string {
	return agentsandbox.SessionScratchDirPath(base, rootID, sessionID)
}

// delegateScratchTestServer seeds a past delegate session with the given meta,
// lays out its scratch tree — the directory owned by servedSessionID, which
// the doc route should serve, and the tree root's own directory, which it must
// fence out — and returns the WebServer, the delegate's id, and both
// directories for the test to plant files in.
func delegateScratchTestServer(t *testing.T, meta schema.SessionMeta, base, treeRoot, servedSessionID string) (*WebServer, string, string, string) {
	t.Helper()
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "project-docs-0000000000")
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, meta); err != nil {
		t.Fatal(err)
	}
	served := scratchTreePath(base, treeRoot, servedSessionID)
	if err := os.MkdirAll(served, 0o700); err != nil {
		t.Fatal(err)
	}
	rootScratch := scratchTreePath(base, treeRoot, treeRoot)
	if err := os.MkdirAll(rootScratch, 0o700); err != nil {
		t.Fatal(err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: idx})
	return web, meta.ID, served, rootScratch
}

func TestDocFile_Raw_ServesSessionScratch(t *testing.T) {
	t.Parallel()
	web, _, session, scratch := docScratchTestServer(t)
	content := []byte("# Scratch notes\n\nsession-local output")
	target := filepath.Join(scratch, "notes.md")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	rec := docRawRequest(t, web, session, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("scratch file should be served, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("body=%q, want %q", rec.Body.Bytes(), content)
	}
}

func TestDocImage_ServesSessionScratchImage(t *testing.T) {
	t.Parallel()
	web, _, session, scratch := docScratchTestServer(t)
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\nIDATx\x9cc\x00\x01\x00\x00\x05\x00\x01\r\n-\xb4\x00\x00\x00\x00IEND\xaeB`\x82")
	target := filepath.Join(scratch, "shot.png")
	if err := os.WriteFile(target, png, 0o644); err != nil {
		t.Fatal(err)
	}
	rec := docImageRequest(t, web, session, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("scratch image should be served, got %d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type=%q, want image/png", ct)
	}
}

func TestDocFile_DownloadServesSessionScratch(t *testing.T) {
	t.Parallel()
	web, _, session, scratch := docScratchTestServer(t)
	content := []byte("whole scratch file")
	target := filepath.Join(scratch, "evidence.log")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	u := "/doc/file?format=download&session=" + session + "&path=" + target
	req := httptest.NewRequest(http.MethodGet, u, nil)
	rec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("scratch download should be served, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("body=%q, want the whole file %q", rec.Body.Bytes(), content)
	}
}

// The scratch root is one more boundary, never a widening of the others: a
// file anywhere else in the temp base — another session's scratch tree, a
// sibling of the session's own directory, or an unrelated temp file — stays
// refused, and no bytes outside the session's scratch can leave the route.
func TestDocFile_ScratchRootDoesNotWidenContainment(t *testing.T) {
	t.Parallel()
	web, _, session, scratch := docScratchTestServer(t)
	base := filepath.Dir(filepath.Dir(scratch))
	other := hubtest.SessionID(t)
	if err := os.MkdirAll(scratchTreePath(base, other, other), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(scratchTreePath(base, other, other), "secret.md")
	if err := os.WriteFile(secret, []byte("OTHER SESSION SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	stranger := filepath.Join(t.TempDir(), "stranger.txt")
	if err := os.WriteFile(stranger, []byte("STRANGER SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{secret, stranger, filepath.Join(filepath.Dir(scratchTreePath(base, session, session)), "sibling.txt")} {
		rec := docRawRequest(t, web, session, path)
		if rec.Code == http.StatusOK {
			t.Fatalf("path %q outside the session's scratch must be refused, got 200", path)
		}
		for _, want := range []string{"OTHER SESSION SECRET", "STRANGER SECRET"} {
			if bytes.Contains(rec.Body.Bytes(), []byte(want)) {
				t.Fatalf("SECURITY: %q served bytes from outside the session's scratch", path)
			}
		}
	}
}

// A relative path keeps resolving against cwd only: a file that exists only in
// scratch is not reachable by its bare name.
func TestDocFile_RelativePathNeverResolvesAgainstScratch(t *testing.T) {
	t.Parallel()
	web, cwd, session, scratch := docScratchTestServer(t)
	if err := os.WriteFile(filepath.Join(scratch, "only-in-scratch.md"), []byte("scratch only"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := docRawRequest(t, web, session, "only-in-scratch.md")
	if rec.Code == http.StatusOK {
		t.Fatalf("a relative path must resolve against cwd only, got 200 body=%q", rec.Body.String())
	}
	if err := os.WriteFile(filepath.Join(cwd, "cwd-file.md"), []byte("cwd file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := docRawRequest(t, web, session, "cwd-file.md"); rec.Code != http.StatusOK {
		t.Fatalf("cwd-relative file must still be served, got %d", rec.Code)
	}
}

// A path inside the session's scratch that names no file is a miss answered as
// not-found, the same classification a missing cwd file gets — not the
// escape refusal, which a client would read as "forbidden document" rather
// than "gone".
func TestDocFile_MissingScratchFileIsNotFound(t *testing.T) {
	t.Parallel()
	web, _, session, scratch := docScratchTestServer(t)
	rec := docRawRequest(t, web, session, filepath.Join(scratch, "never-written.md"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("a missing scratch file should 404, got %d body=%q", rec.Code, rec.Body.String())
	}
}

// A resumed session records the temp base its daemon now runs under, while a
// retained old scratch directory can still exist in a base the hub tries by
// default. The recorded base names the directory the session actually uses,
// so it must win: serving the stale tree would advertise and read files the
// session no longer writes.
func TestDocFile_PrefersTheRecordedScratchBaseOverHubDefaults(t *testing.T) {
	// Not parallel: t.Setenv redirects TMPDIR, which names this process's own
	// default scratch base, for the duration of the test.
	// Scratch bases are recorded by canonical path, and the request names a
	// file the way the session would: under that recorded base.
	recordedBase := testfs.CanonicalTempDir(t)
	defaultBase := t.TempDir()
	t.Setenv("TMPDIR", defaultBase)
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "project-docs-0000000000")
	sessionID := "02wMz5Txv1C3Hut0M8GCeB"
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID: sessionID, UpdatedAt: time.Now(), OriginalPrompt: "resumed session",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: t.TempDir()},
		ScratchTempDir: recordedBase,
	}); err != nil {
		t.Fatal(err)
	}
	stale := agentsandbox.SessionScratchDirPath(defaultBase, sessionID, sessionID)
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stale) })
	if err := os.WriteFile(filepath.Join(stale, "shot.png"), []byte("STALE TREE"), 0o644); err != nil {
		t.Fatal(err)
	}
	current := agentsandbox.SessionScratchDirPath(recordedBase, sessionID, sessionID)
	if err := os.MkdirAll(current, 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte("current tree")
	target := filepath.Join(current, "shot.png")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: idx})
	rec := docRawRequest(t, web, sessionID, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("the recorded base's file should be served, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("body=%q, want the recorded base's %q — the stale tree in a hub default won", rec.Body.Bytes(), content)
	}
}

// An upload stays served after its session starts again, also when a temp base
// ahead of the one that holds it has become usable since.
func TestDocFile_ServesAnUploadFromBeforeAResume(t *testing.T) {
	// Not parallel: t.Setenv redirects TMPDIR, the first temp base.
	first, second := testfs.CanonicalTempDir(t), testfs.CanonicalTempDir(t)
	for _, base := range []string{first, second} {
		if err := os.Chmod(base, 0o777|os.ModeSticky); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", first)
	t.Cleanup(agentsandbox.SetWorldTempBasesForTesting([]string{first, second}))
	blocker := agentsandbox.UserTempDir(first)
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	root, cwd := t.TempDir(), t.TempDir()
	proj := filepath.Join(root, "projects", "project-docs-0000000000")
	sessionID := "02wMz5Txv1C3Hut0M8GCeB"
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	// life runs the session once as far as its scratch and its record of it go.
	life := func(use func(scratch string)) {
		t.Helper()
		env := execenv.NewLocalExecutionEnvironment(cwd)
		env.SetScratchIdentity(sessionID, sessionID)
		scratch, _, err := env.EnsureSessionScratch()
		if err != nil {
			t.Fatal(err)
		}
		use(scratch)
		if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
			ID: sessionID, UpdatedAt: time.Now(), OriginalPrompt: "resumed session",
			EnvInfo:        schema.EnvironmentInfo{WorkingDir: cwd},
			ScratchTempDir: env.SessionScratchBase(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := env.EndSessionScratch(); err != nil {
			t.Fatal(err)
		}
	}
	content := []byte("uploaded before the resume")
	var upload string
	life(func(scratch string) {
		upload = filepath.Join(scratch, "uploads", "note.md")
		if err := os.MkdirAll(filepath.Dir(upload), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(upload, content, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	life(func(string) {})

	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: idx})
	rec := docRawRequest(t, web, sessionID, upload)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), content) {
		t.Errorf("the upload is not served after the resume: %d %q", rec.Code, rec.Body.String())
	}
}

// An upload in an older scratch tree is served at the path its link names, whether
// the session has ended or an older daemon still runs it. The running session keeps
// its tree when it is archived.
func TestDocFile_ServesAnUploadFromAnOlderScratchTree(t *testing.T) {
	web, _, sessionID, current := docScratchTestServer(t)
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	older := filepath.Join(agentsandbox.SessionScratchBaseOf(current), "evener-scratch-"+sessionID, sessionID)
	upload := filepath.Join(older, "uploads", "note.md")
	if err := os.MkdirAll(filepath.Dir(upload), 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte("uploaded to an older tree")
	if err := os.WriteFile(upload, content, 0o600); err != nil {
		t.Fatal(err)
	}
	runDir, now := t.TempDir(), time.Now()
	writeRendezvous(t, runDir, startAliasRecoveryDaemon(t, sessionID, sessionID).entry)
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db")))
	if err := archive.Set("", "session", sessionID, true, now); err != nil {
		t.Fatal(err)
	}
	reconcileArchivedScratch(t.Context(), web.cfg.Past, archive, roster, now)
	live := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: web.cfg.Past, Roster: roster})
	for state, web := range map[string]*WebServer{"ended": web, "running": live} {
		rec := docRawRequest(t, web, sessionID, upload)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), content) {
			t.Errorf("%s: the upload is not served: %d %q", state, rec.Code, rec.Body.String())
		}
	}
}

// A planted tree must not be served. Scratch bases are shared temp dirs: once
// an archived session's real tree is gone, another local user can create the
// same tree and session names and fill them with files. The doc route accepts
// only a scratch the session's own user allocated — a real, symlink-free,
// process-owned tree and directory — the same validation allocation and
// removal apply before touching one.
func TestDocFile_RefusesAPlantedScratchTree(t *testing.T) {
	// Not parallel: t.Setenv redirects TMPDIR, which names this process's own
	// default scratch base, for the duration of the test.
	base := t.TempDir()
	t.Setenv("TMPDIR", base)
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "project-docs-0000000000")
	sessionID := "02wMz5Txv1C3Hut0M8GCeB"
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID: sessionID, UpdatedAt: time.Now(), OriginalPrompt: "archived session",
		EnvInfo: schema.EnvironmentInfo{WorkingDir: t.TempDir()},
	}); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Dir(scratchTreePath(base, sessionID, sessionID))
	if err := os.MkdirAll(filepath.Dir(tree), 0o700); err != nil {
		t.Fatal(err)
	}
	attacker := t.TempDir()
	if err := os.MkdirAll(filepath.Join(attacker, sessionID), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(attacker, sessionID, "shot.png")
	if err := os.WriteFile(target, []byte("ATTACKER TREE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(attacker, tree); err != nil {
		t.Skipf("this host cannot create the planted symlink: %v", err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: idx})
	rec := docRawRequest(t, web, sessionID, target)
	if rec.Code == http.StatusOK || bytes.Contains(rec.Body.Bytes(), []byte("ATTACKER TREE")) {
		t.Fatalf("a scratch tree planted under a session's names must not be served, got %d body=%q", rec.Code, rec.Body.String())
	}
}

// A session whose scratch directory never existed (an old session, a cleaned
// tree) advertises no scratch root and serves none: its scratch-shaped paths
// fall back to the cwd refusal rather than a second root.
func TestDocFile_AbsentScratchDirIsNotServed(t *testing.T) {
	t.Parallel()
	web, cwd, session := docServeTestServer(t)
	missing := filepath.Join(scratchTreePath(t.TempDir(), session, session), "shot.png")
	if err := os.MkdirAll(filepath.Dir(missing), 0o700); err != nil {
		t.Fatal(err)
	}
	rec := docRawRequest(t, web, session, missing)
	if rec.Code == http.StatusOK {
		t.Fatalf("a scratch path no session records must not be served, got 200")
	}
	_ = cwd
}

// A delegate's scratch lives in the tree of the root session that spawned it,
// recorded in its meta; the doc route resolves the delegate's own directory
// through that record without serving anything from the root's scratch.
func TestDocFile_DelegateScratchResolvesThroughTheTreeRoot(t *testing.T) {
	t.Parallel()
	// The hub serves scratch from the symlink-resolved base, and a session
	// names its scratch files by that path, so the fixture base is canonical.
	base := testfs.CanonicalTempDir(t)
	delegate := hubtest.SessionID(t)
	treeRoot := hubtest.SessionID(t)
	web, delegateID, delegateScratch, rootScratch := delegateScratchTestServer(t, schema.SessionMeta{
		ID: delegate, UpdatedAt: time.Now(), OriginalPrompt: "delegate",
		EnvInfo:           schema.EnvironmentInfo{WorkingDir: t.TempDir()},
		ScratchTempDir:    base,
		ScratchTreeRootID: treeRoot,
		IsSubagent:        true,
	}, base, treeRoot, delegate)
	content := []byte("delegate evidence")
	target := filepath.Join(delegateScratch, "report.md")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(rootScratch, "root-secret.md")
	if err := os.WriteFile(secret, []byte("ROOT SESSION SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := docRawRequest(t, web, delegateID, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("delegate scratch file should be served, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("body=%q, want %q", rec.Body.Bytes(), content)
	}
	rec = docRawRequest(t, web, delegateID, secret)
	if rec.Code == http.StatusOK || bytes.Contains(rec.Body.Bytes(), []byte("ROOT SESSION SECRET")) {
		t.Fatalf("the root session's scratch must stay unreachable from the delegate, got %d body=%q", rec.Code, rec.Body.String())
	}
}

func sharedEnvDelegateScratchServer(t *testing.T) (*WebServer, string, string, string) {
	t.Helper()
	// The hub serves scratch from the symlink-resolved base, and a session
	// names its scratch files by that path, so the fixture base is canonical.
	base := testfs.CanonicalTempDir(t)
	delegate := hubtest.SessionID(t)
	treeRoot := hubtest.SessionID(t)
	envOwner := hubtest.SessionID(t)
	return delegateScratchTestServer(t, schema.SessionMeta{
		ID: delegate, UpdatedAt: time.Now(), OriginalPrompt: "shared-env delegate",
		EnvInfo:             schema.EnvironmentInfo{WorkingDir: t.TempDir()},
		ScratchTempDir:      base,
		ScratchTreeRootID:   treeRoot,
		ScratchDirSessionID: envOwner,
		IsSubagent:          true,
	}, base, treeRoot, envOwner)
}

// A delegate that shares its parent's environment writes into the directory of
// the session that owns that environment, which its meta records; the doc route
// resolves the delegate's scratch through that record, still fenced to the
// owner's directory alone.
func TestDocFile_SharedEnvDelegateServesTheEnvOwnerScratch(t *testing.T) {
	t.Parallel()
	web, delegateID, ownerScratch, rootScratch := sharedEnvDelegateScratchServer(t)
	content := []byte("shared env evidence")
	target := filepath.Join(ownerScratch, "report.md")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(rootScratch, "root-secret.md")
	if err := os.WriteFile(secret, []byte("ROOT SESSION SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := docRawRequest(t, web, delegateID, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("shared-env delegate's scratch file should be served, got %d body=%q", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("body=%q, want %q", rec.Body.Bytes(), content)
	}
	rec = docRawRequest(t, web, delegateID, secret)
	if rec.Code == http.StatusOK || bytes.Contains(rec.Body.Bytes(), []byte("ROOT SESSION SECRET")) {
		t.Fatalf("the tree root's scratch must stay unreachable from the delegate, got %d body=%q", rec.Code, rec.Body.String())
	}
}

// A session fenced for deletion serves nothing from its scratch: the fence
// covers the scratch root just as it covers the artifacts root.
func TestDocFile_DeletionFenceRefusesSessionScratch(t *testing.T) {
	t.Parallel()
	web, _, session, scratch := docScratchTestServer(t)
	secret := filepath.Join(scratch, "fenced.md")
	if err := os.WriteFile(secret, []byte("FENCED SESSION SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Begin("project-docs-0000000000", []hubcore.DeletionTarget{{
		Ref:      "local:" + session,
		ThreadID: session,
	}}); err != nil {
		t.Fatal(err)
	}
	web.cfg.DeletionStore = store
	rec := docRawRequest(t, web, session, secret)
	if rec.Code == http.StatusOK || bytes.Contains(rec.Body.Bytes(), []byte("FENCED SESSION SECRET")) {
		t.Fatalf("a fenced session's scratch must not be served, got %d body=%q", rec.Code, rec.Body.String())
	}
}

// The hub announces the scratch directory its doc route serves a session from,
// exactly as it announces the artifacts directory, so a client can bind a
// session-local path into a link the route answers. The test proves the
// announced directory is the one a real scratch file resolves through.
func TestThreadReadAnnouncesTheScratchDirTheDocRouteServes(t *testing.T) {
	t.Parallel()
	web, _, session, scratch := docScratchTestServer(t)
	target := filepath.Join(scratch, "shot.png")
	if err := os.WriteFile(target, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, abs, _, ok := scratchDocTarget(t.Context(), web.cfg, session, target)
	if !ok || root != scratch || abs != target {
		t.Fatalf("doc route resolved (%q, %q, %v), want (%q, %q, true)", root, abs, ok, scratch, target)
	}
	entry, ok := web.cfg.Past.Find(session)
	if !ok {
		t.Fatalf("fixture session %q is missing from the past index", session)
	}
	thread, err := pastEntryThreadForList(t.Context(), web.cfg, entry)
	if err != nil {
		t.Fatal(err)
	}
	got := applyHubCapabilities(web.cfg, thread).Evener.ScratchDir
	if got != root {
		t.Fatalf("ScratchDir = %q, want the root the doc route served from, %q", got, root)
	}
}

// A session with no scratch directory on disk advertises none: the announced
// root and the served one stay the same answer.
func TestThreadReadLeavesScratchDirUnsetWhenNoScratchExists(t *testing.T) {
	t.Parallel()
	web, _, session := docServeTestServer(t)
	entry, ok := web.cfg.Past.Find(session)
	if !ok {
		t.Fatalf("fixture session %q is missing from the past index", session)
	}
	thread, err := pastEntryThreadForList(t.Context(), web.cfg, entry)
	if err != nil {
		t.Fatal(err)
	}
	if got := applyHubCapabilities(web.cfg, thread).Evener.ScratchDir; got != "" {
		t.Fatalf("ScratchDir = %q, want empty for a session with no scratch directory", got)
	}
}

// A saved read whose stable ref followed a Clear to a new live session must
// announce the scratch the doc route serves for that ref — the replacement's
// root — not the predecessor's retained tree, which the doc route refuses.
func TestSavedPredecessorAnnouncesTheScratchItsRefNowServes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	predDir := filepath.Join(root, "projects", "project-predecessor-0000000000")
	replDir := filepath.Join(root, "projects", "project-replacement-0000000000")
	predID, replID := hubtest.SessionID(t), hubtest.SessionID(t)
	now := time.Unix(1700000000, 0).UTC()
	predBase := testfs.CanonicalTempDir(t)
	seedPastJournal(t, predDir, predID, "", schema.SessionMeta{
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: t.TempDir()},
		ScratchTempDir: predBase,
		CreatedAt:      now, UpdatedAt: now,
	}, completedExecution("older"))
	predScratch := agentsandbox.SessionScratchDirPath(predBase, predID, predID)
	if err := os.MkdirAll(predScratch, 0o700); err != nil {
		t.Fatal(err)
	}
	replBase := testfs.CanonicalTempDir(t)
	if err := schema.SaveSessionMeta(replDir, schema.SessionMeta{
		ID:             replID,
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: t.TempDir()},
		ScratchTempDir: replBase,
		CreatedAt:      now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	replScratch := agentsandbox.SessionScratchDirPath(replBase, replID, replID)
	if err := os.MkdirAll(replScratch, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{
		Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")),
		Roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{
			Entry:     rendezvous.Entry{PID: os.Getpid(), Endpoint: "ws://127.0.0.1:1/rpc", Protocol: appwire.ProtocolVersion, SourceID: appwire.LocalSourceID, ThreadID: replID, SessionID: replID, StateDir: replDir, WorkspaceRef: appwire.LocalRef(predID).String()},
			SessionID: replID,
		}),
	}
	entry, ok := cfg.Past.Find(predID)
	if !ok {
		t.Fatal("predecessor is not indexed")
	}
	meta, err := entry.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	thread, err := projectPastEntryThread(t.Context(), cfg, entry, meta, pastEntryThreadProjection{})
	if err != nil {
		t.Fatal(err)
	}
	if thread.Evener.ScratchDir != replScratch {
		t.Fatalf("saved predecessor announced scratch %q, want the ref's current root %q", thread.Evener.ScratchDir, replScratch)
	}
}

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
	web, delegateID, ownerScratch, _ := sharedEnvDelegateScratchServer(t)
	corruptSavedMeta(t, web.cfg.Past, delegateID)
	if got := sessionScratchRoot(t.Context(), web.cfg, "local:"+delegateID); got != ownerScratch {
		t.Fatalf("delegate scratch root = %q, want the env owner's directory %q", got, ownerScratch)
	}
}
