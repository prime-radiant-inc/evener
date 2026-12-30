package agent

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestAddSessionURLDedupsCanonically(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	a, err := s.addSessionURL("docs/x.md", "first")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	b, err := s.addSessionURL("./docs/x.md", "second")
	if err != nil {
		t.Fatalf("re-add: %v", err)
	}
	if a.ID != b.ID || b.Label != "second" {
		t.Fatalf("dedup = %+v vs %+v, want same id with updated label", a, b)
	}
	if n := len(s.sessionURLsForTest()); n != 1 {
		t.Fatalf("list length = %d, want 1", n)
	}
}

func TestAddSessionURLRejectsOverCapAndBadScheme(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	if _, err := s.addSessionURL("gopher://x.test/y", ""); err == nil {
		t.Fatalf("bad scheme accepted")
	}
	for i := range 50 {
		if _, err := s.addSessionURL(fmt.Sprintf("https://x.test/%d", i), ""); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	if _, err := s.addSessionURL("https://x.test/overflow", ""); err == nil {
		t.Fatalf("51st URL accepted")
	}
}

func TestRemoveSessionURLByID(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	a, err := s.addSessionURL("https://x.test/y", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if !s.removeSessionURL(a.ID) {
		t.Fatalf("remove of %q returned false", a.ID)
	}
	if len(s.sessionURLsForTest()) != 0 {
		t.Fatalf("list not empty after remove")
	}
	if s.removeSessionURL(a.ID) {
		t.Fatalf("second remove returned true")
	}
	if s.removeSessionURL("nonexistent") {
		t.Fatalf("remove of unknown id returned true")
	}
}

// A live session's URL add accepts file links in the retained artifacts and
// scratch roots the hub serves beside its working directory, and refuses a
// symlink that leaves those roots.
func TestSessionURLAddAcceptsServedRoots(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	outside := t.TempDir()
	s := newTestNotesSession(t, cwd)
	s.stateDir = t.TempDir()
	s.id = "034MXwo6BpPH0QQCgdICSf"
	artifacts, err := schema.SessionArtifactsDir(s.stateDir, s.id)
	if err != nil {
		t.Fatalf("SessionArtifactsDir: %v", err)
	}
	if le, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
		le.SetScratchIdentity(s.id, s.id)
	}
	scratch := sessionScratchDir(t, s)
	t.Cleanup(func() {
		if le, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
			_ = le.EndSessionScratch()
		}
	})
	artifactPath := filepath.Join(artifacts, "report.md")
	scratchPath := filepath.Join(scratch, "shot.png")
	outsidePath := filepath.Join(outside, "secret.md")
	for _, p := range []string{artifactPath, scratchPath, outsidePath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	escape := filepath.Join(artifacts, "escape.md")
	if err := os.Symlink(outsidePath, escape); err != nil {
		t.Fatal(err)
	}
	fileURL := func(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

	for _, raw := range []string{fileURL(artifactPath), fileURL(scratchPath)} {
		entry, err := s.addSessionURL(raw, "")
		if err != nil {
			t.Fatalf("add %q: %v", raw, err)
		}
		if entry.URL != raw {
			t.Fatalf("add %q stored %q, want %q", raw, entry.URL, raw)
		}
	}
	for _, raw := range []string{fileURL(outsidePath), fileURL(escape)} {
		if got, err := s.addSessionURL(raw, ""); err == nil {
			t.Fatalf("add %q = %q; want refusal", raw, got.URL)
		}
	}
}

// A disposable scratch directory is not the session's named scratch the hub
// advertises and serves, so links inside it are refused like any other path
// outside the served roots.
func TestSessionURLAddRefusesDisposableScratch(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, t.TempDir())
	s.stateDir = t.TempDir()
	s.id = "034MXwo6BpPH0QQCgdICSf"
	scratch := sessionScratchDir(t, s)
	t.Cleanup(func() {
		if le, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
			_ = le.EndSessionScratch()
		}
	})
	target := filepath.Join(scratch, "shot.png")
	if err := os.WriteFile(target, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw := (&url.URL{Scheme: "file", Path: target}).String()
	if got, err := s.addSessionURL(raw, ""); err == nil {
		t.Fatalf("add %q = %q; want refusal for disposable scratch", raw, got.URL)
	}
}

func TestAddSessionURLRejectsOverLength(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	longURL := "https://x.test/" + strings.Repeat("a", 2048)
	if _, err := s.addSessionURL(longURL, ""); err == nil {
		t.Fatalf("over-length URL accepted")
	}
	if _, err := s.addSessionURL("https://x.test/ok", strings.Repeat("l", 281)); err == nil {
		t.Fatalf("over-length label accepted")
	}
}

func TestAddSessionURLDedupKeepsIdentity(t *testing.T) {
	t.Parallel()
	s := newTestNotesSession(t, "/tmp/proj")
	a, err := s.addSessionURL("https://x.test/y", "first")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if a.ID == "" || a.AddedBy != "agent" || a.AddedAt == 0 {
		t.Fatalf("entry missing server fields: %+v", a)
	}
	b, err := s.addSessionURL("https://x.test/y#other", "second")
	if err != nil {
		t.Fatalf("re-add: %v", err)
	}
	if b.ID != a.ID || b.AddedBy != a.AddedBy || b.AddedAt != a.AddedAt {
		t.Fatalf("re-add changed identity: %+v vs %+v", a, b)
	}
}

// Filename delimiters (#, ?, %) must round-trip as path bytes so a bare path
// and its canonical file:/// URL refer to the same entry.
func TestCanonicalFilePathEscapesDelimiters(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"docs/a#b.md", "docs/a?b.md", "docs/a%b.md"} {
		s := newTestNotesSession(t, "/tmp/proj")
		a, err := s.addSessionURL(name, "")
		if err != nil {
			t.Fatalf("add %q: %v", name, err)
		}
		got := a.URL
		parsed, err := url.Parse(got)
		if err != nil {
			t.Fatalf("parse canonical %q: %v", got, err)
		}
		if parsed.Fragment != "" || parsed.RawQuery != "" {
			t.Fatalf("canonical %q split into fragment/query: path=%q frag=%q query=%q", got, parsed.Path, parsed.Fragment, parsed.RawQuery)
		}
		wantPath := "/tmp/proj/" + name
		if parsed.Path != wantPath {
			t.Fatalf("canonical %q decodes to path %q, want %q", got, parsed.Path, wantPath)
		}
		// The canonical file:/// URL re-adds to the same entry (dedup).
		b, err := s.addSessionURL(got, "")
		if err != nil {
			t.Fatalf("re-add %q: %v", got, err)
		}
		if a.ID != b.ID || a.URL != b.URL {
			t.Fatalf("dedup mismatch: bare %q -> %+v vs canonical %q -> %+v", name, a, got, b)
		}
	}
}

// TestRemoveSessionURLDaemonPath verifies the daemon URL-remove path removes
// by id and emits EventUrlsUpdated with the same shape the agent tools emit.
func TestRemoveSessionURLDaemonPath(t *testing.T) {
	s := newNotesToolSession(t)
	a, err := s.addSessionURL("https://x.test/y", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	removed, err := s.RemoveSessionURL("outer-rm-1", a.ID)
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v; want true, nil", removed, err)
	}
	if removed, _ := s.RemoveSessionURL("outer-unknown", "nonexistent"); removed {
		t.Fatalf("remove of unknown id returned true")
	}
	if _, ok := nextNotesEvent(t, s, events.EventUrlsUpdated).(events.UrlsUpdatedData); !ok {
		t.Fatal("URLS_UPDATED payload has wrong type")
	}
	if got := s.sessionURLsForTest(); len(got) != 0 {
		t.Fatalf("url list after remove = %+v, want empty", got)
	}
}

// TestRemoveSessionURLRetryReplaysSuccess verifies a repeated urls/remove
// with the same outer ID and entry id returns success (replay) instead of an
// unknown-ID error, even though the entry is gone.
func TestRemoveSessionURLRetryReplaysSuccess(t *testing.T) {
	s := newNotesToolSession(t)
	entry, err := s.addSessionURL("https://x.test/y", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	removed, err := s.RemoveSessionURL("outer-rm-1", entry.ID)
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v; want true, nil", removed, err)
	}
	if _, ok := nextNotesEvent(t, s, events.EventUrlsUpdated).(events.UrlsUpdatedData); !ok {
		t.Fatal("URLS_UPDATED payload has wrong type")
	}
	replayed, err := s.RemoveSessionURL("outer-rm-1", entry.ID)
	if err != nil || !replayed {
		t.Fatalf("retry remove = %v, %v; want true, nil (success replay)", replayed, err)
	}
	if got := s.sessionURLsForTest(); len(got) != 0 {
		t.Fatalf("url list after replay = %+v, want empty", got)
	}
}

// TestRemoveSessionURLReusedIDWithDifferentInputConflicts verifies a reused
// outer ID naming a different entry id conflicts without removing anything.
func TestRemoveSessionURLReusedIDWithDifferentInputConflicts(t *testing.T) {
	s := newNotesToolSession(t)
	a, err := s.addSessionURL("https://x.test/a", "")
	if err != nil {
		t.Fatalf("add a: %v", err)
	}
	b, err := s.addSessionURL("https://x.test/b", "")
	if err != nil {
		t.Fatalf("add b: %v", err)
	}
	if removed, err := s.RemoveSessionURL("outer-rm-1", a.ID); err != nil || !removed {
		t.Fatalf("remove a = %v, %v; want true, nil", removed, err)
	}
	nextNotesEvent(t, s, events.EventUrlsUpdated)
	if _, err := s.RemoveSessionURL("outer-rm-1", b.ID); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("reused ID with different entry err = %v, want mismatch", err)
	}
	got := s.sessionURLsForTest()
	if len(got) != 1 || got[0].ID != b.ID {
		t.Fatalf("url list after conflict = %+v, want only b", got)
	}
}

// A failed metadata save restores the entry. A retry removes it and emits the update.
func TestFailedURLRemoveRetryDelivers(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	entry, err := s.addSessionURL("https://x.test/g2", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	injected := errors.New("injected meta save failure")
	s.cfg.testOnly.notesAutoSaveFault = func() error { return injected }
	if _, err := s.RemoveSessionURL("outer-g2b", entry.ID); !errors.Is(err, injected) {
		t.Fatalf("remove err = %v, want injected failure", err)
	}
	if got := s.sessionURLsForTest(); len(got) != 1 {
		t.Fatalf("url list after failed remove = %+v, want the entry restored", got)
	}
	drainNotesEvents(s)
	s.cfg.testOnly.notesAutoSaveFault = nil
	removed, err := s.RemoveSessionURL("outer-g2b", entry.ID)
	if err != nil || !removed {
		t.Fatalf("retry remove = %v, %v; want true, nil", removed, err)
	}
	if _, ok := nextNotesEvent(t, s, events.EventUrlsUpdated).(events.UrlsUpdatedData); !ok {
		t.Fatal("retry emitted no URLS_UPDATED")
	}
	if got := s.sessionURLsForTest(); len(got) != 0 {
		t.Fatalf("url list after retry = %+v, want empty", got)
	}
}

func TestURLRemoveReservationCrashUnknownTarget(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fault := errors.New("reservation interrupted")
	s.clientMutations.Faults.AfterReservation = func() error { return fault }
	removed, err := s.RemoveSessionURL("remove-unknown", "never-existed")
	var wire appwire.WireError
	interruptedOrRejected := errors.Is(err, fault) || (errors.As(err, &wire) && wire.Code == appwire.CodeInvalidParams)
	if removed || !interruptedOrRejected {
		t.Fatalf("initial unknown removal = %v, %v; want rejection or injected interruption", removed, err)
	}
	reloadHumanNoteStore(t, s)
	for range 2 {
		removed, err = s.RemoveSessionURL("remove-unknown", "never-existed")
		if removed || !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Fatalf("retried unknown removal = %v, %v; want false and InvalidParams", removed, err)
		}
		reloadHumanNoteStore(t, s)
	}
}

func TestURLRemoveExistingTargetRecovery(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"none", "reservation", "receipt"} {
		t.Run(boundary, func(t *testing.T) {
			s := newDurableHumanNoteSession(t)
			entry, err := s.addSessionURL("https://example.test/target", "target")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.persistNotesMeta(); err != nil {
				t.Fatal(err)
			}
			fault := errors.New("removal interrupted")
			switch boundary {
			case "reservation":
				s.clientMutations.Faults.AfterReservation = func() error { return fault }
			case "receipt":
				s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return fault }
			}
			removed, err := s.RemoveSessionURL("remove-existing", entry.ID)
			if boundary == "none" {
				if !removed || err != nil {
					t.Fatalf("initial removal = %v, %v", removed, err)
				}
			} else if removed != (boundary == "receipt") || err == nil {
				t.Fatalf("interrupted removal = %v, %v; want removed=%v and an error", removed, err, boundary == "receipt")
			}
			wantURLs := 0
			if boundary == "reservation" {
				wantURLs = 1
			}
			if got := len(s.snapshotSessionURLsLocked()); got != wantURLs {
				t.Fatalf("URLs at %s = %d, want %d", boundary, got, wantURLs)
			}
			disk, err := schema.LoadSessionMeta(s.stateDir, s.ID())
			if err != nil {
				t.Fatal(err)
			}
			if len(disk.SessionURLs) != wantURLs || (wantURLs == 1 && disk.SessionURLs[0].ID != entry.ID) {
				t.Fatalf("durable URLs at %s = %+v, want %d entries", boundary, disk.SessionURLs, wantURLs)
			}
			s.notesUpdateMu.Lock()
			s.restoreSessionURLsLocked(disk.SessionURLs)
			s.notesUpdateMu.Unlock()
			reloadHumanNoteStore(t, s)
			for range 2 {
				if removed, err := s.RemoveSessionURL("remove-existing", entry.ID); !removed || err != nil {
					t.Fatalf("recovered removal = %v, %v; want success", removed, err)
				}
				if urls := s.snapshotSessionURLsLocked(); len(urls) != 0 {
					t.Fatalf("removed entry returned: %+v", urls)
				}
				reloadHumanNoteStore(t, s)
			}
		})
	}
}
