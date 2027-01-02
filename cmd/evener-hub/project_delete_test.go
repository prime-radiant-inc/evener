package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	_ "modernc.org/sqlite"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

const webTestSessionID = "02wMz5Txv1C3Hut0M8GCeB"

var projectDeleteCanonicalSessionIDs = []string{
	"02wMz5Txv1C3Hut0M8GCeB",
	"02wMz5Txv2enqVTitaig6F",
	"02wMz5Txv5aIxgf9yVdd0N",
	"02wMz5Txv733WHFsVy66SR",
}

func TestProjectDeleteRejectsRecomputedIDMismatchAndNoProject(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	web := NewWebServer(hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries()})
	for name, params := range map[string]appwire.ProjectDeleteParams{
		"mismatch":   {Key: project.ID, WorkingDir: filepath.Join(root, "other")},
		"no-project": {Key: "no-project", WorkingDir: projectDir},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := dispatchProjectDelete(t, web, params)
			var wireErr appwire.WireError
			if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
				t.Fatalf("error = %v, want AppWire invalid params", err)
			}
		})
	}
}

// Project deletion is local-only: a request that names a host is refused before
// anything is resolved or removed, so a remote row can never be answered with a
// controller-local deletion — including when a remote project shares the local
// project's ID and path. "local" and an absent source still address the
// controller's own project.
func TestProjectDeleteRefusesNonLocalSource(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true}, webTestSessionID)
	web := NewWebServer(hubcore.WebConfig{
		Past:             f.past,
		Roster:           hubcore.NewRosterWithEntries(),
		Archive:          f.archive,
		RemoteHosts:      []hostreg.Host{{Name: "host-a"}},
		RemoteHostClient: unusedRemoteHostClient,
	})

	for name, tc := range map[string]struct {
		params  appwire.ProjectDeleteParams
		unknown bool
	}{
		// A configured host is a source this hub cannot delete from...
		"configured": {appwire.ProjectDeleteParams{Key: f.project.ID, WorkingDir: f.project.CanonicalPath, Source: "host-a"}, false},
		// ... an unconfigured one is unknown, never silently a local delete.
		"unknown": {appwire.ProjectDeleteParams{Key: f.project.ID, WorkingDir: f.project.CanonicalPath, Source: "host-b"}, true},
		// The refusal precedes resolution: the target is never even inspected.
		"unresolvable": {appwire.ProjectDeleteParams{Key: "not-a-project", WorkingDir: "/nonexistent", Source: "host-a"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := dispatchProjectDelete(t, web, tc.params)
			var wireErr appwire.WireError
			if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
				t.Fatalf("error = %v, want an AppWire InvalidParams refusal", err)
			}
			if errors.Is(err, errUnknownDecisionSource) != tc.unknown {
				t.Fatalf("error = %q, want the unknown-source refusal: %v", err, tc.unknown)
			}
		})
	}

	// The refused requests removed nothing and scrubbed no decision.
	for _, suffix := range []string{".transcript.jsonl", ".log.jsonl"} {
		if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+suffix)); err != nil {
			t.Fatalf("refused delete removed %s: %v", suffix, err)
		}
	}
	decisions, err := f.archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if !decisions[hubcore.ArchiveKey{Kind: "session", ID: webTestSessionID}] ||
		!decisions[hubcore.ArchiveKey{Kind: "project", ID: f.project.ID}] {
		t.Fatalf("refused delete scrubbed decisions: %v", decisions)
	}

	// A local or absent source is the controller's own: the request passes the
	// gate and fails on the target instead, so local deletion is unchanged.
	for name, source := range map[string]string{"empty": "", "local": "local", "padded": "  local  "} {
		t.Run("local-"+name, func(t *testing.T) {
			_, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
				Key: "not-a-project", WorkingDir: "/nonexistent", Source: source,
			})
			if err == nil {
				t.Fatal("want a target validation error for a nonexistent project")
			}
			if strings.Contains(err.Error(), "local-only") {
				t.Fatalf("local source %q was refused as remote: %v", source, err)
			}
		})
	}
}

// A bare delete must not answer a merged project. The rail refuses a project
// that also has a host's rows before the confirmation dialog opens, and the
// wire agrees here instead of deleting the controller's half of a project the
// host still holds. Navigation merges the host's rows into the controller's
// row when they share a repository in the same catalog: a clone of it in
// another directory, or the same directory under the same repository. A
// project the controller has no sessions in belongs to whichever host's thread
// carries its identity.
func TestProjectDeleteRefusesBareDeleteOfMergedProject(t *testing.T) {
	const repository = "github.com/owner/tool"
	fresh := time.Now().Unix()
	for name, tc := range map[string]struct {
		threads            []appwire.Thread
		controllerSessions bool
	}{
		// The same directory project under the same repository: the tree folds
		// the host's sessions into the controller's row.
		"same directory and repository": {
			controllerSessions: true,
			threads: []appwire.Thread{{
				ID: "remote-1", SessionID: "remote-1", Source: "host-a", CreatedAt: fresh, UpdatedAt: fresh,
				CWD:         "<project>",
				ProjectID:   "<id>",
				ProjectPath: "<project>",
				GitInfo:     &appwire.GitInfo{Repository: repository},
			}},
		},
		// A clone of the repository in another directory on the host: the rail
		// coalesces the two rows by repository.
		"same repository elsewhere": {
			controllerSessions: true,
			threads: []appwire.Thread{{
				ID: "remote-2", SessionID: "remote-2", Source: "host-a", CreatedAt: fresh, UpdatedAt: fresh,
				CWD:         "/elsewhere/tool",
				ProjectID:   "elsewhere-tool-0123456789",
				ProjectPath: "/elsewhere/tool",
				GitInfo:     &appwire.GitInfo{Repository: repository},
			}},
		},
		// The controller's sessions live in another directory: the host's rows
		// are the project, and nothing here could be deleted from it.
		"no controller sessions": {
			threads: []appwire.Thread{{
				ID: "remote-3", SessionID: "remote-3", Source: "host-a", CreatedAt: fresh, UpdatedAt: fresh,
				CWD:         "<project>",
				ProjectID:   "<id>",
				ProjectPath: "<project>",
			}},
		},
		// The controller's sessions live in another directory, and the host's
		// row of this directory coalesces with a clone of its repository on
		// another host: the rail keys the merged row by the repository, and
		// lists this directory among the row's members.
		"no controller sessions, coalesced with a clone": {
			threads: []appwire.Thread{
				{
					ID: "remote-3", SessionID: "remote-3", Source: "host-a", CreatedAt: fresh, UpdatedAt: fresh,
					CWD:         "<project>",
					ProjectID:   "<id>",
					ProjectPath: "<project>",
					GitInfo:     &appwire.GitInfo{Repository: repository},
				},
				{
					ID: "remote-4", SessionID: "remote-4", Source: "host-b", CreatedAt: fresh, UpdatedAt: fresh,
					CWD:         "/elsewhere/tool",
					ProjectID:   "elsewhere-tool-0123456789",
					ProjectPath: "/elsewhere/tool",
					GitInfo:     &appwire.GitInfo{Repository: repository},
				},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			opts := projectDeleteFixtureOptions{noWeb: true, sessionWorkDirs: map[string]string{webTestSessionID: "other"}}
			if tc.controllerSessions {
				opts.sessionWorkDirs = nil
				opts.prepare = func(f *projectDeleteFixture) {
					recordOrigin(t, f.stateDir, "git@github.com:owner/tool.git")
				}
			}
			f := newProjectDeleteFixtureWithOptions(t, opts, webTestSessionID)
			unarchiveFixtureProject(t, f)
			threads := slices.Clone(tc.threads)
			for i := range threads {
				threads[i].CWD = strings.ReplaceAll(threads[i].CWD, "<project>", f.project.CanonicalPath)
				threads[i].ProjectID = strings.ReplaceAll(threads[i].ProjectID, "<id>", f.project.ID)
				threads[i].ProjectPath = strings.ReplaceAll(threads[i].ProjectPath, "<project>", f.project.CanonicalPath)
			}
			cache := &hubcore.RemoteThreadCache{}
			cache.Store(hubcore.RemoteThreadSnapshot{Threads: threads}, nil)
			web := NewWebServer(hubcore.WebConfig{
				Past:              f.past,
				Roster:            hubcore.NewRosterWithEntries(),
				Archive:           f.archive,
				RemoteThreadCache: cache,
				RemoteHosts:       []hostreg.Host{{Name: "host-a"}, {Name: "host-b"}},
				RemoteHostClient:  unusedRemoteHostClient,
			})
			_, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
				Key:        f.project.ID,
				WorkingDir: f.project.CanonicalPath,
			})
			var wireErr appwire.WireError
			if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
				t.Fatalf("error = %v, want an AppWire InvalidParams refusal", err)
			}
			if !strings.Contains(err.Error(), "local-only") || !strings.Contains(err.Error(), "host-a") {
				t.Fatalf("error = %q, want the local-only refusal naming host-a", err)
			}
			// The refusal removed nothing and scrubbed no decision.
			for _, suffix := range []string{".transcript.jsonl", ".log.jsonl"} {
				if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+suffix)); err != nil {
					t.Fatalf("refused delete removed %s: %v", suffix, err)
				}
			}
			decisions, err := f.archive.Decisions()
			if err != nil {
				t.Fatal(err)
			}
			if _, kept := decisions[hubcore.ArchiveKey{Kind: "session", ID: webTestSessionID}]; !kept {
				t.Fatalf("refused delete scrubbed the session decision: %v", decisions)
			}
			if _, kept := decisions[hubcore.ArchiveKey{Kind: "project", ID: f.project.ID}]; !kept {
				t.Fatalf("refused delete scrubbed the project decision: %v", decisions)
			}
		})
	}
}

// A directory path is not one project across hosts. When the host's sessions
// in the controller's directory record another repository, navigation keeps
// the host's row apart and the controller's row lists only its own sessions,
// so the rail offers Delete and the wire deletes the controller's sessions
// rather than refusing a project the host does not share.
func TestProjectDeleteAllowsSplitProjectAnotherRepositorySharesPath(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true, prepare: func(f *projectDeleteFixture) {
		recordOrigin(t, f.stateDir, "git@github.com:owner/tool.git")
	}}, webTestSessionID)
	unarchiveFixtureProject(t, f)
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(hubcore.RemoteThreadSnapshot{Threads: []appwire.Thread{{
		ID: "remote-1", SessionID: "remote-1", Source: "host-a",
		CWD:         f.project.CanonicalPath,
		ProjectID:   f.project.ID,
		ProjectPath: f.project.CanonicalPath,
		GitInfo:     &appwire.GitInfo{Repository: "github.com/owner/other"},
	}}}, nil)
	web := NewWebServer(hubcore.WebConfig{
		Past:              f.past,
		Roster:            hubcore.NewRosterWithEntries(),
		Archive:           f.archive,
		RemoteThreadCache: cache,
		RemoteHosts:       []hostreg.Host{{Name: "host-a"}},
		RemoteHostClient:  unusedRemoteHostClient,
	})
	resp, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("dispatch project delete: %v", err)
	}
	if len(resp.Deleted) != 1 || len(resp.Skipped) != 0 {
		t.Fatalf("delete response = %+v, want the controller's one session deleted and none skipped", resp)
	}
	for _, suffix := range []string{".transcript.jsonl", ".log.jsonl"} {
		if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+suffix)); !os.IsNotExist(err) {
			t.Fatalf("session file %s still present after delete: %v", suffix, err)
		}
	}
}

// A host's row of the controller's directory that records another repository
// may coalesce with a clone of that repository on another host: the merged row
// lists the controller's directory among its members while the controller's
// sessions keep a row of their own. The controller's row is still deletable.
func TestProjectDeleteAllowsProjectTheControllerOwnsApartFromAHostsCoalescedRow(t *testing.T) {
	const other = "github.com/owner/other"
	fresh := time.Now().Unix()
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true, prepare: func(f *projectDeleteFixture) {
		recordOrigin(t, f.stateDir, "git@github.com:owner/tool.git")
	}}, webTestSessionID)
	unarchiveFixtureProject(t, f)
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(hubcore.RemoteThreadSnapshot{Threads: []appwire.Thread{
		{
			ID: "remote-1", SessionID: "remote-1", Source: "host-a", CreatedAt: fresh, UpdatedAt: fresh,
			CWD:         f.project.CanonicalPath,
			ProjectID:   f.project.ID,
			ProjectPath: f.project.CanonicalPath,
			GitInfo:     &appwire.GitInfo{Repository: other},
		},
		{
			ID: "remote-2", SessionID: "remote-2", Source: "host-b", CreatedAt: fresh, UpdatedAt: fresh,
			CWD:         "/elsewhere/other",
			ProjectID:   "elsewhere-other-0123456789",
			ProjectPath: "/elsewhere/other",
			GitInfo:     &appwire.GitInfo{Repository: other},
		},
	}}, nil)
	web := NewWebServer(hubcore.WebConfig{
		Past:              f.past,
		Roster:            hubcore.NewRosterWithEntries(),
		Archive:           f.archive,
		RemoteThreadCache: cache,
		RemoteHosts:       []hostreg.Host{{Name: "host-a"}, {Name: "host-b"}},
		RemoteHostClient:  unusedRemoteHostClient,
	})
	resp, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("dispatch project delete: %v", err)
	}
	if len(resp.Deleted) != 1 || len(resp.Skipped) != 0 {
		t.Fatalf("delete response = %+v, want the controller's one session deleted and none skipped", resp)
	}
}

// A host's hold on a repository that navigation keeps in a row of its own does
// not make the controller's project shared: a clone that has aged into the
// archived catalog is a separate row, and a delegate never joins a project
// row. The rail offers Delete on the controller's row, and the wire deletes
// the controller's sessions.
func TestProjectDeleteAllowsProjectAHostHoldsInASeparateRow(t *testing.T) {
	fresh := time.Now().Unix()
	for name, thread := range map[string]appwire.Thread{
		"archived remote clone": {
			ID: "remote-1", SessionID: "remote-1", Source: "host-a",
			CreatedAt: fresh - 30*24*3600, UpdatedAt: fresh - 30*24*3600,
			CWD:         "/elsewhere/tool",
			ProjectID:   "elsewhere-tool-0123456789",
			ProjectPath: "/elsewhere/tool",
			GitInfo:     &appwire.GitInfo{Repository: "github.com/owner/tool"},
		},
		"remote delegate": {
			ID: "remote-child", SessionID: "remote-child", Source: "host-a", CreatedAt: fresh, UpdatedAt: fresh,
			CWD:         "/elsewhere/tool",
			ProjectID:   "elsewhere-tool-0123456789",
			ProjectPath: "/elsewhere/tool",
			GitInfo:     &appwire.GitInfo{Repository: "github.com/owner/tool"},
			Evener:      appwire.EvenerThread{Ref: "host-a:remote-child", Kind: "subagent", ParentRef: "host-a:remote-root"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true, prepare: func(f *projectDeleteFixture) {
				recordOrigin(t, f.stateDir, "git@github.com:owner/tool.git")
			}}, webTestSessionID)
			unarchiveFixtureProject(t, f)
			cache := &hubcore.RemoteThreadCache{}
			cache.Store(hubcore.RemoteThreadSnapshot{Threads: []appwire.Thread{thread}}, nil)
			web := NewWebServer(hubcore.WebConfig{
				Past:              f.past,
				Roster:            hubcore.NewRosterWithEntries(),
				Archive:           f.archive,
				RemoteThreadCache: cache,
				RemoteHosts:       []hostreg.Host{{Name: "host-a"}},
				RemoteHostClient:  unusedRemoteHostClient,
			})
			resp, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
				Key:        f.project.ID,
				WorkingDir: f.project.CanonicalPath,
			})
			if err != nil {
				t.Fatalf("dispatch project delete: %v", err)
			}
			if len(resp.Deleted) != 1 || len(resp.Skipped) != 0 {
				t.Fatalf("delete response = %+v, want the controller's one session deleted and none skipped", resp)
			}
		})
	}
}

// recordOrigin gives the fixture's one session a git origin, so its project
// carries the normalized repository the tree and the rail coalesce by.
func recordOrigin(t *testing.T, stateDir, originURL string) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, webTestSessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta.EnvInfo.GitOriginURL = originURL
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
}

// The rail keeps a repository's rows apart when their coalesced row would not
// fit the catalog's response budget, so the controller's row shows without a
// remote owner and offers Delete. The wire decides ownership with the same
// budget: the controller's sessions are deleted while the host keeps its own.
func TestProjectDeleteAllowsProjectTheRailKeepsApartForTheCatalogBudget(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true, prepare: func(f *projectDeleteFixture) {
		recordOrigin(t, f.stateDir, "git@github.com:owner/tool.git")
	}}, webTestSessionID)
	unarchiveFixtureProject(t, f)
	fresh := time.Now().Unix()
	// Clones of one repository on the host under long working directories make
	// the coalesced member list outgrow the catalog budget.
	long := "/elsewhere/" + strings.Repeat("x", 4000)
	threads := make([]appwire.Thread, 0, 128)
	for i := range 128 {
		dir := fmt.Sprintf("%s/tool-%03d", long, i)
		threads = append(threads, appwire.Thread{
			ID: fmt.Sprintf("remote-%03d", i), SessionID: fmt.Sprintf("remote-%03d", i), Source: "host-a", CreatedAt: fresh, UpdatedAt: fresh,
			CWD: dir, ProjectID: fmt.Sprintf("elsewhere-tool-%03d-0123456789", i), ProjectPath: dir,
			GitInfo: &appwire.GitInfo{Repository: "github.com/owner/tool"},
		})
	}
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(hubcore.RemoteThreadSnapshot{Threads: threads}, nil)
	web := NewWebServer(hubcore.WebConfig{
		Past:              f.past,
		Roster:            hubcore.NewRosterWithEntries(),
		Archive:           f.archive,
		RemoteThreadCache: cache,
		RemoteHosts:       []hostreg.Host{{Name: "host-a"}},
		RemoteHostClient:  unusedRemoteHostClient,
	})
	// The precondition the budget relies on: coalesced without the budget, the
	// repository's one row does not fit the catalog.
	snapshot := web.navigationSnapshotInputs(t.Context())
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, web.archiveDecisions(), snapshot.sessionProjects())
	coalesced, err := navigationCoalesceRepositoryProjectsContext(t.Context(), tree.Projects, navigationResourceProjects, nil)
	if err != nil {
		t.Fatal(err)
	}
	var merged *hubcore.TreeProject
	for at := range coalesced {
		if coalesced[at].Repository == "github.com/owner/tool" && len(coalesced[at].Members) > 1 {
			merged = &coalesced[at]
		}
	}
	if merged == nil {
		t.Fatalf("the repository's rows did not coalesce without the budget: %+v", coalesced)
	}
	if navigationProjectRowFitsCatalog(navigationResourceProjects, *merged) {
		t.Fatalf("the coalesced row of %d members fits the catalog budget; the fixture no longer separates the rows", len(merged.Members))
	}
	resp, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("dispatch project delete: %v", err)
	}
	if len(resp.Deleted) != 1 || len(resp.Skipped) != 0 {
		t.Fatalf("delete response = %+v, want the controller's one session deleted and none skipped", resp)
	}
}

// unarchiveFixtureProject files the fixture's project and its session as
// active, so the controller's row sits in the projects catalog the rail shows
// beside the archived one, where an aged remote clone is a row of its own.
func unarchiveFixtureProject(t *testing.T, f *projectDeleteFixture) {
	t.Helper()
	if err := f.archive.Set("", "session", webTestSessionID, false, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.archive.Set("", "project", f.project.ID, false, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
}

func writeSession(t *testing.T, stateDir, id, wd string) {
	t.Helper()
	m := schema.SessionMeta{ID: id, UpdatedAt: time.Unix(1_700_000_000, 0), EnvInfo: schema.EnvironmentInfo{WorkingDir: wd}}
	if err := schema.SaveSessionMeta(stateDir, m); err != nil {
		t.Fatal(err)
	}
	sess := filepath.Join(stateDir, "sessions")
	for _, suffix := range []string{".transcript.jsonl", ".log.jsonl", ".api.jsonl", ".future-artifact"} {
		contents := []byte("x\n")
		if suffix == ".api.jsonl" {
			contents = nil
		}
		if err := os.WriteFile(filepath.Join(sess, id+suffix), contents, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(sess, id), 0o755); err != nil {
		t.Fatal(err)
	}
}

type failingMkdirAllFS struct {
	afero.Fs
	err error
}

func (f failingMkdirAllFS) MkdirAll(string, os.FileMode) error {
	return f.err
}

func readFavoriteDecisionRows(t *testing.T, dbPath string) map[hubcore.ArchiveKey]bool {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query("SELECT kind, id, favorited FROM favorite")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	decisions := make(map[hubcore.ArchiveKey]bool)
	for rows.Next() {
		var kind, id string
		var favorited int
		if err := rows.Scan(&kind, &id, &favorited); err != nil {
			t.Fatal(err)
		}
		decisions[hubcore.ArchiveKey{Kind: kind, ID: id}] = favorited == 1
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return decisions
}

func seedProjectDeleteDecisions(t *testing.T, archive *hubcore.ArchiveStore, favorite *hubcore.FavoriteStore, projectID string, sessionIDs ...string) {
	t.Helper()
	for _, id := range sessionIDs {
		if err := archive.Set("", "session", id, true, timeNowForTest()); err != nil {
			t.Fatal(err)
		}
		if err := favorite.Set("", "session", id, true, timeNowForTest()); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Set("", "project", projectID, true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := favorite.Set("", "project", projectID, true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
}

func TestProjectDeleteReportsPinStoreCleanupError(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noStores: true, noWeb: true}, webTestSessionID)
	pins := closeOnCleanup(t, hubcore.NewPinSectionStore(f.dbPath))
	if _, _, err := pins.CreateOrReuseAndAssign("Research", "", webTestSessionID, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	pins.SetFs(failingMkdirAllFS{Fs: afero.NewOsFs(), err: errors.New("forced pin cleanup failure")})
	f.web = NewWebServer(hubcore.WebConfig{Past: f.past, PinSections: pins, Roster: hubcore.NewRosterWithEntries()})
	_, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInternalError || !strings.Contains(wireErr.Message, "pin section store error: forced pin cleanup failure") {
		t.Fatalf("cleanup failure = %v, want AppWire internal error", err)
	}
}

func assertProjectDeleteDecisionPresent(t *testing.T, dbPath string, kind, id string, want bool) {
	t.Helper()
	favorites := readFavoriteDecisionRows(t, dbPath)
	got, ok := favorites[hubcore.ArchiveKey{Kind: kind, ID: id}]
	if !ok || got != want {
		t.Fatalf("favorite decision (%s, %s) = (%v, %v), want present=%v value=%v", kind, id, got, ok, true, want)
	}
}

func assertProjectDeleteDecisionAbsent(t *testing.T, dbPath string, kind, id string) {
	t.Helper()
	if _, ok := readFavoriteDecisionRows(t, dbPath)[hubcore.ArchiveKey{Kind: kind, ID: id}]; ok {
		t.Fatalf("favorite decision (%s, %s) should be absent", kind, id)
	}
}

func assertArchiveDecisionPresent(t *testing.T, archive *hubcore.ArchiveStore, kind, id string, want bool) {
	t.Helper()
	decisions, err := archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := decisions[hubcore.ArchiveKey{Kind: kind, ID: id}]
	if !ok || got != want {
		t.Fatalf("archive decision (%s, %s) = (%v, %v), want present=%v value=%v", kind, id, got, ok, true, want)
	}
}

func assertArchiveDecisionAbsent(t *testing.T, archive *hubcore.ArchiveStore, kind, id string) {
	t.Helper()
	decisions, err := archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := decisions[hubcore.ArchiveKey{Kind: kind, ID: id}]; ok {
		t.Fatalf("archive decision (%s, %s) should be absent", kind, id)
	}
}

// projectDeleteFixture is one resolved project with its session state, past
// index, seeded archive and favorite decisions, and web server. The default
// layout is the project deletion fixture: a "project" directory under a temp
// root and the neutral "project-delete-0123456789" state directory.
type projectDeleteFixture struct {
	root     string
	project  identifier.Project
	stateDir string
	dbPath   string
	past     *hubcore.PastIndex
	archive  *hubcore.ArchiveStore
	favorite *hubcore.FavoriteStore
	web      *WebServer
}

// projectDeleteFixtureOptions overrides a projectDeleteFixture field or setup
// step for a test whose copy differed from the default fixture.
type projectDeleteFixtureOptions struct {
	// projectDir is the resolved project directory name under the temp root;
	// empty means "project".
	projectDir string
	// stateInProject places the state directory at projects/<project.ID>
	// instead of projects/project-delete-0123456789.
	stateInProject bool
	// memoryPast builds the past index without the shared sqlite database.
	memoryPast bool
	// noStores skips the archive and favorite stores and their seeded decisions.
	noStores bool
	// noWeb skips the default web server for a test that supplies its own.
	noWeb bool
	// sessionWorkDirs overrides the working directory written for a session;
	// a relative path resolves under the temp root. Unlisted sessions use the
	// project's canonical path.
	sessionWorkDirs map[string]string
	// hubStateRoot points WebConfig.HubStateRoot and StateDir at the temp root.
	hubStateRoot bool
	// stateDirRoot points WebConfig.StateDir at the temp root without moving
	// HubStateRoot.
	stateDirRoot bool
	// prepare runs after sessions are written and before the past index rebuilds.
	prepare func(*projectDeleteFixture)
}

func newProjectDeleteFixture(t *testing.T, sessionIDs ...string) *projectDeleteFixture {
	t.Helper()
	return newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{}, sessionIDs...)
}

func newProjectDeleteFixtureWithOptions(t *testing.T, opts projectDeleteFixtureOptions, sessionIDs ...string) *projectDeleteFixture {
	t.Helper()
	if len(sessionIDs) == 0 {
		sessionIDs = []string{webTestSessionID}
	}
	f := &projectDeleteFixture{root: t.TempDir()}
	dirName := opts.projectDir
	if dirName == "" {
		dirName = "project"
	}
	projectDir := filepath.Join(f.root, dirName)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	f.project = project
	if opts.stateInProject {
		f.stateDir = filepath.Join(f.root, "projects", project.ID)
	} else {
		f.stateDir = filepath.Join(f.root, "projects", "project-delete-0123456789")
	}
	for _, id := range sessionIDs {
		wd := project.CanonicalPath
		if override, ok := opts.sessionWorkDirs[id]; ok {
			wd = override
			if !filepath.IsAbs(wd) {
				wd = filepath.Join(f.root, wd)
			}
		}
		writeSession(t, f.stateDir, id, wd)
	}
	if opts.prepare != nil {
		opts.prepare(f)
	}
	f.dbPath = filepath.Join(f.root, "index.db")
	if opts.memoryPast {
		f.past = closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(f.root, "projects", "*")))
	} else {
		f.past = closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(f.root, "projects", "*"), f.dbPath))
	}
	if _, err := f.past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if !opts.noStores {
		f.archive = closeOnCleanup(t, hubcore.NewArchiveStore(f.dbPath))
		f.favorite = closeOnCleanup(t, hubcore.NewFavoriteStore(f.dbPath))
		seedProjectDeleteDecisions(t, f.archive, f.favorite, project.ID, sessionIDs...)
	}
	if !opts.noWeb {
		cfg := hubcore.WebConfig{Past: f.past, Roster: hubcore.NewRosterWithEntries()}
		if !opts.noStores {
			cfg.Archive = f.archive
			cfg.Favorite = f.favorite
		}
		if opts.hubStateRoot {
			cfg.HubStateRoot = f.root
			cfg.StateDir = f.root
		} else if opts.stateDirRoot {
			cfg.StateDir = f.root
		}
		f.web = NewWebServer(cfg)
	}
	return f
}

func (f *projectDeleteFixture) delete(t *testing.T) appwire.ProjectDeleteResponse {
	t.Helper()
	resp, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("dispatch project delete: %v", err)
	}
	return resp
}

func (f *projectDeleteFixture) requireDecisions(t *testing.T, kind, id string, present bool) {
	t.Helper()
	if present {
		assertArchiveDecisionPresent(t, f.archive, kind, id, true)
		assertProjectDeleteDecisionPresent(t, f.dbPath, kind, id, true)
		return
	}
	assertArchiveDecisionAbsent(t, f.archive, kind, id)
	assertProjectDeleteDecisionAbsent(t, f.dbPath, kind, id)
}

func TestProjectDeleteRemovesFilesAndScrubs(t *testing.T) {
	f := newProjectDeleteFixture(t, webTestSessionID)
	sessionsDir := filepath.Join(f.stateDir, "sessions")
	otherSessionArtifact := filepath.Join(sessionsDir, projectDeleteCanonicalSessionIDs[1]+".api.jsonl")
	prefixCollision := filepath.Join(sessionsDir, webTestSessionID+"-notes.txt")
	unrelatedArtifact := filepath.Join(sessionsDir, "operator-notes.txt")
	for _, path := range []string{otherSessionArtifact, prefixCollision, unrelatedArtifact} {
		if err := os.WriteFile(path, []byte("keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	prefixedDirectory := filepath.Join(sessionsDir, webTestSessionID+".directory")
	if err := os.Mkdir(prefixedDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.archive.Set("", "session", "unrelated-session", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.favorite.Set("", "session", "unrelated-session", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.archive.Set("", "project", "unrelated-project", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.favorite.Set("", "project", "unrelated-project", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}

	resp := f.delete(t)
	if len(resp.Deleted) != 1 {
		t.Fatalf("want 1 deleted ref, got %+v", resp)
	}
	if resp.Skipped == nil || len(resp.Skipped) != 0 {
		t.Fatalf("successful deletion must return an empty skipped array, got %#v", resp.Skipped)
	}
	for _, suffix := range []string{".meta.json", ".transcript.jsonl", ".log.jsonl", ".api.jsonl", ".future-artifact"} {
		if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+suffix)); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed", suffix)
		}
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID)); !os.IsNotExist(err) {
		t.Fatal("per-session dir should be removed")
	}
	for _, path := range []string{otherSessionArtifact, prefixCollision, unrelatedArtifact, prefixedDirectory} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("unrelated path %s was touched: %v", path, err)
		}
	}
	f.requireDecisions(t, "session", webTestSessionID, false)
	f.requireDecisions(t, "project", f.project.ID, false)
	f.requireDecisions(t, "session", "unrelated-session", true)
	f.requireDecisions(t, "project", "unrelated-project", true)
}

func TestRemoveFlatProjectSessionArtifactsRejectsInvalidSessionID(t *testing.T) {
	sessionsDir := t.TempDir()
	artifact := filepath.Join(sessionsDir, "invalid.future-artifact")
	if err := os.WriteFile(artifact, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := removeFlatProjectSessionArtifacts(sessionsDir, "invalid"); err == nil {
		t.Fatal("invalid session ID must be rejected")
	}
	if _, err := os.Stat(artifact); err != nil {
		t.Fatalf("invalid session ID removed an artifact: %v", err)
	}
}

func TestProjectDeleteRemovesCanonicalProjectMembers(t *testing.T) {
	ids := projectDeleteCanonicalSessionIDs
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		projectDir:     "main",
		stateInProject: true,
		memoryPast:     true,
		noStores:       true,
		sessionWorkDirs: map[string]string{
			ids[0]: "main",
			ids[1]: "linked",
			ids[2]: "main/nested",
			ids[3]: "alias",
		},
		prepare: func(f *projectDeleteFixture) {
			mainDir := filepath.Join(f.root, "main")
			initProjectDeleteRepo(t, mainDir)
			linkedDir := filepath.Join(f.root, "linked")
			runProjectDeleteGit(t, mainDir, "worktree", "add", "-q", linkedDir, "-b", "feature")
			nestedDir := filepath.Join(mainDir, "nested")
			if err := os.MkdirAll(nestedDir, 0o755); err != nil {
				t.Fatal(err)
			}
			aliasDir := filepath.Join(f.root, "alias")
			if err := os.Symlink(linkedDir, aliasDir); err != nil {
				t.Fatal(err)
			}
		},
	}, ids...)
	paths := []string{
		filepath.Join(f.root, "main"),
		filepath.Join(f.root, "linked"),
		filepath.Join(f.root, "main", "nested"),
		filepath.Join(f.root, "alias"),
	}
	resp := f.delete(t)
	if len(resp.Deleted) != len(paths) {
		t.Fatalf("deleted=%v, want main, linked worktree, nested, and symlink sessions", resp.Deleted)
	}
	for i, id := range ids {
		metaPath := filepath.Join(f.stateDir, "sessions", id+".meta.json")
		if _, err := os.Stat(metaPath); !os.IsNotExist(err) {
			t.Fatalf("session %d (%s) meta survived canonical project deletion: %v", i, paths[i], err)
		}
	}
}

func TestProjectDeleteTreatsMissingHomeAsProjectMember(t *testing.T) {
	ids := projectDeleteCanonicalSessionIDs
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		stateInProject: true,
		memoryPast:     true,
		noStores:       true,
		sessionWorkDirs: map[string]string{
			ids[1]: "missing",
		},
	}, ids[0], ids[1])
	resp := f.delete(t)
	if len(resp.Deleted) != 2 {
		t.Fatalf("deleted=%v, want both sessions", resp.Deleted)
	}
	for i := range 2 {
		metaPath := filepath.Join(f.stateDir, "sessions", ids[i]+".meta.json")
		if _, err := os.Stat(metaPath); !os.IsNotExist(err) {
			t.Fatalf("session %d meta survived deletion: %v", i, err)
		}
	}
}

func TestProjectDeleteMissingHomeInAnotherProjectDoesNotBlock(t *testing.T) {
	sessionA := projectDeleteCanonicalSessionIDs[0]
	sessionB := projectDeleteCanonicalSessionIDs[1]
	var stateDirA string
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		projectDir:     "project-b",
		stateInProject: true,
		memoryPast:     true,
		noStores:       true,
		prepare: func(f *projectDeleteFixture) {
			projectADir := filepath.Join(f.root, "project-a")
			if err := os.MkdirAll(projectADir, 0o755); err != nil {
				t.Fatal(err)
			}
			projectA, err := identifier.ResolveProject(projectADir)
			if err != nil {
				t.Fatal(err)
			}
			stateDirA = filepath.Join(f.root, "projects", projectA.ID)
			writeSession(t, stateDirA, sessionA, filepath.Join(f.root, "missing-home"))
		},
	}, sessionB)
	resp := f.delete(t)
	if len(resp.Deleted) != 1 || resp.Deleted[0] != sessionB {
		t.Fatalf("deleted=%v, want only %s", resp.Deleted, sessionB)
	}
	for _, suffix := range []string{".meta.json", ".transcript.jsonl"} {
		sessionFile := filepath.Join(stateDirA, "sessions", sessionA+suffix)
		if _, err := os.Stat(sessionFile); err != nil {
			t.Fatalf("project A session file %s was not left intact: %v", sessionFile, err)
		}
	}
	metaB := filepath.Join(f.stateDir, "sessions", sessionB+".meta.json")
	if _, err := os.Stat(metaB); !os.IsNotExist(err) {
		t.Fatalf("project B session meta survived deletion: %v", err)
	}
}

func TestProjectDeleteResolutionFailureDoesNotPartiallyDelete(t *testing.T) {
	ids := projectDeleteCanonicalSessionIDs
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		stateInProject: true,
		memoryPast:     true,
		noStores:       true,
		sessionWorkDirs: map[string]string{
			ids[1]: "not-a-directory",
		},
		prepare: func(f *projectDeleteFixture) {
			if err := os.WriteFile(filepath.Join(f.root, "not-a-directory"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}, ids[0], ids[1])
	_, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInternalError {
		t.Fatalf("error = %v, want AppWire internal resolution failure", err)
	}
	metaPath := filepath.Join(f.stateDir, "sessions", ids[0]+".meta.json")
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("valid project session was partially deleted: %v", err)
	}
}

func initProjectDeleteRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runProjectDeleteGit(t, filepath.Dir(dir), "init", "-q", filepath.Base(dir))
	runProjectDeleteGit(t, dir, "-c", "user.name=evener-test", "-c", "user.email=evener-test@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
}

func runProjectDeleteGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestProjectDeleteRejectsKeyWorkingDirMismatch(t *testing.T) {
	f := newProjectDeleteFixture(t, webTestSessionID)
	wrongDir := filepath.Join(f.root, "wrong")
	if err := os.MkdirAll(wrongDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{Key: f.project.ID, WorkingDir: wrongDir})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("mismatch error = %v, want AppWire invalid params", err)
	}
	f.requireDecisions(t, "session", webTestSessionID, true)
	f.requireDecisions(t, "project", f.project.ID, true)
}

func TestProjectDeleteRefusesWhenLive(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true}, webTestSessionID)
	roster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{SessionID: webTestSessionID, Status: "active"})
	f.web = NewWebServer(hubcore.WebConfig{Past: f.past, Archive: f.archive, Favorite: f.favorite, Roster: roster})
	_, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeConflict {
		t.Fatalf("error = %v, want AppWire conflict", err)
	}
	data, ok := wireErr.Data.(appwire.ProjectDeleteConflictData)
	if !ok || len(data.Live) != 1 || data.Live[0] != hubcore.ShortID(webTestSessionID) {
		t.Fatalf("conflict data = %#v, want live session details", wireErr.Data)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+".meta.json")); os.IsNotExist(err) {
		t.Fatal("nothing should be removed when refused")
	}
	f.requireDecisions(t, "session", webTestSessionID, true)
	f.requireDecisions(t, "project", f.project.ID, true)
}

// TestProjectDeleteRemovesCrashedSessionAndStaleRendezvous is kata 8at6's
// core regression: a retained crash marker (LiveEntry.Crashed=true, written
// when Roster.Refresh confirms the daemon's PID is gone but its rendezvous
// file survived - see hubcore.Roster.Refresh) is historical error state, not
// a live daemon. Project deletion must still be able to acquire ownership and
// clean the session, including the stale rendezvous record the dead daemon
// left behind.
func TestProjectDeleteRemovesCrashedSessionAndStaleRendezvous(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true}, webTestSessionID)

	runDir := filepath.Join(f.root, "run")
	staleEntry := rendezvous.Entry{
		PID:       4242,
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws://127.0.0.1:1/rpc",
		SourceID:  "local",
		ThreadID:  webTestSessionID,
		SessionID: webTestSessionID,
	}
	writeRendezvous(t, runDir, staleEntry)
	roster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:     staleEntry,
		SessionID: webTestSessionID,
		Status:    "errored",
		Crashed:   true,
	})
	f.web = NewWebServer(hubcore.WebConfig{
		Past: f.past, Archive: f.archive, Favorite: f.favorite, Roster: roster, RunDir: runDir,
	})

	resp, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("dispatch project delete with retained crash marker: %v", err)
	}
	if len(resp.Deleted) != 1 || resp.Deleted[0] != webTestSessionID || len(resp.Skipped) != 0 {
		t.Fatalf("crashed session must be deleted outright: %+v", resp)
	}
	for _, suffix := range []string{".meta.json", ".transcript.jsonl", ".log.jsonl", ".api.jsonl", ".future-artifact"} {
		if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+suffix)); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed", suffix)
		}
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID)); !os.IsNotExist(err) {
		t.Fatal("per-session dir should be removed")
	}
	f.requireDecisions(t, "session", webTestSessionID, false)
	if _, ok := f.past.Find(webTestSessionID); ok {
		t.Fatal("past index row should be removed")
	}
	entries, err := rendezvous.List(runDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.SessionID == webTestSessionID || e.ThreadID == webTestSessionID {
			t.Fatalf("stale rendezvous record for %s should be removed, found %+v", webTestSessionID, e)
		}
	}
}

// TestProjectDeleteRefusesLiveSessionWhoseProbeTransientlyFails covers the
// other half of kata 8at6's predicate: a live PID whose /status probe merely
// timed out must NOT be mistaken for a crash. hubcore.Roster.Refresh carries
// the previous (non-crashed) entry forward whenever a probe fails but the
// PID is still alive (see its "keep-alive fallback" comment), so this drives
// a real Roster through that exact path with a fake Prober rather than
// asserting against a hand-built LiveEntry - the thing under test is that
// the crash-vs-live distinction survives the roster's own transient-failure
// handling, not just that projectSessionLive reads a Crashed field.
func TestProjectDeleteRefusesLiveSessionWhoseProbeTransientlyFails(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		memoryPast: true,
		noStores:   true,
		noWeb:      true,
	}, webTestSessionID)

	runDir := filepath.Join(f.root, "run")
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID:       os.Getpid(),
		ThreadID:  webTestSessionID,
		SessionID: webTestSessionID,
	})
	prober := &fakeProber{sessionID: webTestSessionID, status: "active"}
	roster := liveClaimRoster(runDir, prober)
	roster.Refresh()
	if entry, ok := roster.Find(webTestSessionID); !ok || entry.Crashed {
		t.Fatalf("precondition: session must be live and not crashed after the first refresh, ok=%v crashed=%v", ok, entry.Crashed)
	}

	prober.shouldFail = true
	roster.Refresh() // the probe now fails, but the PID (this test process) is still alive
	if entry, ok := roster.Find(webTestSessionID); !ok || entry.Crashed {
		t.Fatalf("precondition: a transient probe failure on a live PID must not mark Crashed, ok=%v crashed=%v", ok, entry.Crashed)
	}

	f.web = NewWebServer(hubcore.WebConfig{Past: f.past, Roster: roster})
	_, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeConflict {
		t.Fatalf("error = %v, want AppWire conflict for a live session whose probe merely timed out", err)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+".meta.json")); os.IsNotExist(err) {
		t.Fatal("nothing should be removed when refused")
	}
}

// TestProjectDeleteRefreshesRosterAndBustsTreeMemo pins the post-delete
// freshness contract: a successful project delete must (1) refresh the
// in-memory roster BEFORE poking the attention watcher, so the immediate
// follow-up navigation read issued by the frontend is served from a roster that
// already dropped the deleted sessions instead of ghost rows until the next
// 5s tick, and (2) bump the shared InputsVersion so the tree memo is busted
// even when the past-index rebuild reports no delta.
func TestProjectDeleteRefreshesRosterAndBustsTreeMemo(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		memoryPast: true,
		noStores:   true,
		noWeb:      true,
	}, webTestSessionID)

	// A retained crash marker unblocks deletion (kata 8at6) while still being
	// listed by the roster snapshot the tree is built from.
	roster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:     rendezvous.Entry{PID: 4242, ThreadID: webTestSessionID, SessionID: webTestSessionID},
		SessionID: webTestSessionID,
		Status:    "errored",
		Crashed:   true,
	})

	var events []string
	prevRefresh := hubRosterRefresh
	hubRosterRefresh = func(ctx context.Context, r *hubcore.Roster) error {
		events = append(events, "roster-refresh")
		return prevRefresh(ctx, r)
	}
	t.Cleanup(func() { hubRosterRefresh = prevRefresh })

	inputs := &hubcore.InputsVersion{}
	f.web = NewWebServer(hubcore.WebConfig{
		Past: f.past, Roster: roster, Inputs: inputs,
		PokeAttention: func() { events = append(events, "poke") },
	})
	before := inputs.Load()

	f.delete(t)

	if _, ok := roster.Find(webTestSessionID); ok {
		t.Fatal("deleted session must be gone from the roster snapshot right after the delete response")
	}
	if got := inputs.Load(); got <= before {
		t.Fatalf("InputsVersion=%d, want a bump past %d so the tree memo is busted", got, before)
	}
	if len(events) < 2 || events[0] != "roster-refresh" || events[1] != "poke" {
		t.Fatalf("events=%v, want the roster refreshed before PokeAttention", events)
	}
}

// TestProjectDeleteFailureSkipsSessionAndPreservesDecisions injects one failure
// at each deletion stage and asserts the target is skipped with its artifact
// set and decisions left exactly where that stage requires for a retry.
func TestProjectDeleteFailureSkipsSessionAndPreservesDecisions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inject    func(t *testing.T, f *projectDeleteFixture) func(t *testing.T)
		remaining []string
		gone      []string
	}{
		{
			name: "session becomes live after entry probe",
			inject: func(t *testing.T, f *projectDeleteFixture) func(t *testing.T) {
				checks := 0
				oldProjectSessionLive := projectSessionLive
				projectSessionLive = func(*hubcore.Roster, string) bool {
					checks++
					return checks > 1
				}
				t.Cleanup(func() { projectSessionLive = oldProjectSessionLive })
				return nil
			},
			remaining: []string{".meta.json"},
		},
		{
			name: "session reserved after liveness probe",
			inject: func(t *testing.T, f *projectDeleteFixture) func(t *testing.T) {
				resumeLogger, err := llm.NewSessionAPILogger(f.stateDir)
				if err != nil {
					t.Fatalf("NewSessionAPILogger: %v", err)
				}
				t.Cleanup(func() { _ = resumeLogger.Close() })
				var reserveErr error
				checks := 0
				oldProjectSessionLive := projectSessionLive
				projectSessionLive = func(*hubcore.Roster, string) bool {
					checks++
					if checks == 1 {
						reserveErr = resumeLogger.ReserveSession(webTestSessionID)
					}
					return false
				}
				t.Cleanup(func() { projectSessionLive = oldProjectSessionLive })
				return func(t *testing.T) {
					if reserveErr != nil {
						t.Fatalf("resume reservation: %v", reserveErr)
					}
				}
			},
			remaining: []string{".meta.json", ".transcript.jsonl", ".log.jsonl", ".api.jsonl", ".future-artifact", ""},
		},
		{
			name: "flat artifact removal fails",
			inject: func(t *testing.T, f *projectDeleteFixture) func(t *testing.T) {
				oldRemove := removeProjectSessionFile
				removeProjectSessionFile = func(path string) error {
					if filepath.Base(path) == webTestSessionID+".future-artifact" {
						return errors.New("flat-file removal failed")
					}
					return oldRemove(path)
				}
				t.Cleanup(func() { removeProjectSessionFile = oldRemove })
				return nil
			},
			remaining: []string{".meta.json"},
		},
		{
			name: "session directory removal fails",
			inject: func(t *testing.T, f *projectDeleteFixture) func(t *testing.T) {
				oldRemove := removeProjectSessionDir
				removeProjectSessionDir = func(string) error { return errors.New("session directory removal failed") }
				t.Cleanup(func() { removeProjectSessionDir = oldRemove })
				return nil
			},
			remaining: []string{".api.jsonl"},
		},
		{
			name: "API log removal fails",
			inject: func(t *testing.T, f *projectDeleteFixture) func(t *testing.T) {
				oldRemove := removeProjectSessionFile
				removeProjectSessionFile = func(path string) error {
					if filepath.Base(path) == webTestSessionID+".api.jsonl" {
						return errors.New("API log removal failed")
					}
					return oldRemove(path)
				}
				t.Cleanup(func() { removeProjectSessionFile = oldRemove })
				return nil
			},
			remaining: []string{".api.jsonl"},
			gone:      []string{".meta.json", ".transcript.jsonl", ".log.jsonl", ".future-artifact", ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProjectDeleteFixture(t, webTestSessionID)
			check := tc.inject(t, f)
			response, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{
				Key:        f.project.ID,
				WorkingDir: f.project.CanonicalPath,
			})
			if check != nil {
				check(t)
			}
			if err != nil {
				t.Fatalf("dispatch project delete: %v", err)
			}
			if len(response.Deleted) != 0 || len(response.Skipped) != 1 || response.Skipped[0].ID != webTestSessionID {
				t.Fatalf("injected failure must only skip the session: %+v", response)
			}
			f.requireDecisions(t, "session", webTestSessionID, true)
			f.requireDecisions(t, "project", f.project.ID, true)
			for _, suffix := range tc.remaining {
				if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+suffix)); err != nil {
					t.Fatalf("artifact %q must remain after the failure: %v", suffix, err)
				}
			}
			for _, suffix := range tc.gone {
				if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+suffix)); !os.IsNotExist(err) {
					t.Fatalf("artifact %q should already be gone before the failure, err=%v", suffix, err)
				}
			}
		})
	}
}

func TestProjectDeleteRemovesAPILogOnlyAfterResumeArtifacts(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		memoryPast: true,
		noStores:   true,
	}, webTestSessionID)

	oldRemove := removeProjectSessionFile
	removeProjectSessionFile = func(path string) error {
		if err := oldRemove(path); err != nil {
			return err
		}
		if filepath.Base(path) != webTestSessionID+".api.jsonl" {
			return nil
		}
		contender, err := llm.NewSessionAPILogger(f.stateDir)
		if err != nil {
			t.Fatalf("NewSessionAPILogger after API unlink: %v", err)
		}
		defer contender.Close() //nolint:errcheck
		if err := contender.ReserveSession(webTestSessionID); err != nil {
			t.Fatalf("ReserveSession after API unlink: %v", err)
		}
		metaPath := filepath.Join(f.stateDir, "sessions", webTestSessionID+".meta.json")
		if _, err := os.Stat(metaPath); !os.IsNotExist(err) {
			t.Fatalf("metadata still visible after API unlink: %v", err)
		}
		transcriptPath := filepath.Join(f.stateDir, "sessions", webTestSessionID+".transcript.jsonl")
		if _, err := os.Stat(transcriptPath); !os.IsNotExist(err) {
			t.Fatalf("transcript still visible after API unlink: %v", err)
		}
		return nil
	}
	t.Cleanup(func() { removeProjectSessionFile = oldRemove })

	f.delete(t)
}

// TestCleanupProjectDeletionTargetRollsBackTombstoneOnSweepFailure pins the
// failed-deletion boundary: when the artifact sweep fails while the metadata
// survives, the tombstone must be rolled back so the still-resumable session
// stays writable (autosave, rename, observer appends) instead of being fenced
// forever with ErrSessionDeleted.
func TestCleanupProjectDeletionTargetRollsBackTombstoneOnSweepFailure(t *testing.T) {
	stateDir := t.TempDir()
	writeSession(t, stateDir, webTestSessionID, "/tmp/del-project")

	oldRemove := removeProjectSessionFile
	removeProjectSessionFile = func(path string) error {
		if filepath.Base(path) == webTestSessionID+".future-artifact" {
			return errors.New("forced sweep failure before metadata removal")
		}
		return oldRemove(path)
	}
	t.Cleanup(func() { removeProjectSessionFile = oldRemove })

	runDir := filepath.Join(stateDir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, Roster: hubcore.NewRosterWithEntries()})
	if err := web.cleanupProjectDeletionTarget(stateDir, webTestSessionID); err == nil {
		t.Fatal("expected the forced sweep failure to surface")
	}
	sessionsDir := filepath.Join(stateDir, "sessions")
	if _, err := os.Stat(filepath.Join(sessionsDir, webTestSessionID+".meta.json")); err != nil {
		t.Fatalf("metadata must survive a pre-metadata sweep failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionsDir, webTestSessionID+schema.SessionMetaTombstoneSuffix)); !os.IsNotExist(err) {
		t.Fatalf("tombstone must be rolled back when the metadata survives: %v", err)
	}
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: webTestSessionID, Name: "still writable"}); err != nil {
		t.Fatalf("metadata survived but the session is not writable: %v", err)
	}
}

// TestCleanupProjectDeletionTargetRemovesMetaLockOnSuccess pins the residue fix:
// once a deletion completes, the per-session lock file is unlinked. The tombstone
// remains as the resurrection fence, so the lock preserved during the sweep does
// not need to outlive a successful deletion.
func TestCleanupProjectDeletionTargetRemovesMetaLockOnSuccess(t *testing.T) {
	stateDir := t.TempDir()
	writeSession(t, stateDir, webTestSessionID, "/tmp/del-project")
	runDir := filepath.Join(stateDir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, Roster: hubcore.NewRosterWithEntries()})
	if err := web.cleanupProjectDeletionTarget(stateDir, webTestSessionID); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	sessionsDir := filepath.Join(stateDir, "sessions")
	if _, err := os.Stat(filepath.Join(sessionsDir, webTestSessionID+".meta.json.lock")); !os.IsNotExist(err) {
		t.Fatalf("completed deletion left a meta lock file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionsDir, webTestSessionID+schema.SessionMetaTombstoneSuffix)); err != nil {
		t.Fatalf("the tombstone fence must remain after a completed deletion: %v", err)
	}
}

// TestCleanupProjectDeletionTargetIgnoresMetaLockRemovalFailure pins the low
// finding: once the sweep has succeeded and the metadata is gone, a failure to
// unlink the now-obsolete lock file must not fail the deletion — that would
// report the dead session as "skipped" and retain its archive/favorite/pin
// decisions. The lock has no functional role after the tombstone is in place.
func TestCleanupProjectDeletionTargetIgnoresMetaLockRemovalFailure(t *testing.T) {
	stateDir := t.TempDir()
	writeSession(t, stateDir, webTestSessionID, "/tmp/del-project")
	runDir := filepath.Join(stateDir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldRemove := removeProjectSessionFile
	removeProjectSessionFile = func(path string) error {
		if filepath.Base(path) == webTestSessionID+".meta.json.lock" {
			return errors.New("lock unlink failed")
		}
		return oldRemove(path)
	}
	t.Cleanup(func() { removeProjectSessionFile = oldRemove })

	web := NewWebServer(hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, Roster: hubcore.NewRosterWithEntries()})
	deleted, skip, _ := web.cleanupProjectDeletionTargetAndDecisions(stateDir, webTestSessionID)
	if !deleted || skip != nil {
		t.Fatalf("a lock-unlink failure must not fail the deletion: deleted=%v skip=%+v", deleted, skip)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "sessions", webTestSessionID+".meta.json")); !os.IsNotExist(err) {
		t.Fatalf("metadata must be removed by the successful sweep: %v", err)
	}
}

// TestCleanupProjectDeletionTargetDoesNotRecreateAbsentStateDir pins the medium
// at the hub boundary: deleting an already-removed session must not recreate the
// project's state dir, which the PastIndex projects/* glob would surface as a
// live project.
func TestCleanupProjectDeletionTargetDoesNotRecreateAbsentStateDir(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "projects", "project-x-0123456789")
	runDir := filepath.Join(base, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{StateDir: base, RunDir: runDir, Roster: hubcore.NewRosterWithEntries()})
	if err := web.cleanupProjectDeletionTarget(stateDir, webTestSessionID); err != nil {
		t.Fatalf("cleanup of an already-removed session = %v, want nil", err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("cleanup recreated the deleted state dir: %v", err)
	}
}

// TestSessionMetaFilePresentTreatsNonNotExistErrorAsPresent pins the low: only a
// confirmed absence may count as "metadata absent", so a transient stat error
// cannot skip the tombstone rollback and fence a live, resumable session.
func TestSessionMetaFilePresentTreatsNonNotExistErrorAsPresent(t *testing.T) {
	base := t.TempDir()
	// A regular file where a directory is expected makes any child stat fail with
	// ENOTDIR — a non-IsNotExist error.
	blocker := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !sessionMetaFilePresent(blocker, webTestSessionID) {
		t.Fatal("a non-IsNotExist stat error must read as metadata present")
	}
	if sessionMetaFilePresent(filepath.Join(base, "missing"), webTestSessionID) {
		t.Fatal("a confirmed absence must read as metadata absent")
	}
}

func TestProjectDeleteDeletionStateResumesAfterRestart(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		projectDir:     "work",
		stateInProject: true,
		memoryPast:     true,
		noStores:       true,
		hubStateRoot:   true,
	}, webTestSessionID)

	injected := errors.New("stop deletion after durable fence")
	oldRemove := removeProjectSessionFile
	removeProjectSessionFile = func(path string) error {
		if filepath.Base(path) == webTestSessionID+".future-artifact" {
			return injected
		}
		return oldRemove(path)
	}
	t.Cleanup(func() { removeProjectSessionFile = oldRemove })

	if _, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	}); err != nil {
		t.Fatalf("first project delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+".meta.json")); err != nil {
		t.Fatalf("failed cleanup removed later session state: %v", err)
	}
	deletionStatePath := filepath.Join(f.root, "deletions", "state.json")
	raw, err := os.ReadFile(deletionStatePath)
	if err != nil {
		t.Fatalf("read durable deleting state: %v", err)
	}
	if !strings.Contains(string(raw), `"state":"deleting"`) {
		t.Fatalf("durable state after cleanup failure = %s, want deleting", raw)
	}

	removeProjectSessionFile = oldRemove
	restoredPast := newRebuiltPastIndex(t, filepath.Join(f.root, "projects", "*"))
	_ = NewWebServer(hubcore.WebConfig{
		HubStateRoot: f.root,
		StateDir:     f.root,
		Past:         restoredPast,
		Roster:       hubcore.NewRosterWithEntries(),
	})
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+".meta.json")); !os.IsNotExist(err) {
		t.Fatalf("startup did not resume deleting target cleanup: %v", err)
	}
	raw, err = os.ReadFile(deletionStatePath)
	if err != nil {
		t.Fatalf("read durable deleted state: %v", err)
	}
	if !strings.Contains(string(raw), `"state":"deleted"`) {
		t.Fatalf("durable state after resumed cleanup = %s, want deleted", raw)
	}
}

func TestProjectDeleteRequestResumesCommittedDeletionWithoutPastEntry(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		projectDir:     "work",
		stateInProject: true,
		memoryPast:     true,
		noStores:       true,
		hubStateRoot:   true,
	}, webTestSessionID)
	oldRemoveDir := removeProjectSessionDir
	removeProjectSessionDir = func(string) error {
		return errors.New("stop after flat session cleanup")
	}
	t.Cleanup(func() { removeProjectSessionDir = oldRemoveDir })

	params := appwire.ProjectDeleteParams{Key: f.project.ID, WorkingDir: f.project.CanonicalPath}
	if _, err := dispatchProjectDelete(t, f.web, params); err != nil {
		t.Fatalf("first project delete: %v", err)
	}
	if _, err := f.past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.past.Find(webTestSessionID); ok {
		t.Fatal("flat cleanup left deleted session in Past")
	}

	removeProjectSessionDir = oldRemoveDir
	if _, err := dispatchProjectDelete(t, f.web, params); err != nil {
		t.Fatalf("retry project delete: %v", err)
	}
	store, err := hubcore.NewDeletionStore(f.root)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := store.TargetState(localAppRef(webTestSessionID), webTestSessionID)
	if !ok || state != hubcore.DeletionStateDeleted {
		t.Fatalf("retry deletion state = %q, %v, want deleted", state, ok)
	}
}

func TestProjectDeleteDeletionStateResumesEveryCleanupArtifact(t *testing.T) {
	for _, step := range []string{
		"session-directory",
		"mutation",
		"queue",
		"task",
		"rendezvous",
		"api-log",
		"past-index",
	} {
		t.Run(step, func(t *testing.T) {
			var runDir string
			f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
				projectDir:     "work",
				stateInProject: true,
				memoryPast:     true,
				noStores:       true,
				noWeb:          true,
				hubStateRoot:   true,
				prepare: func(f *projectDeleteFixture) {
					for _, kind := range []string{"mutations", "queues", "tasks"} {
						if err := os.MkdirAll(filepath.Join(f.stateDir, kind), 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(f.stateDir, kind, webTestSessionID+".json"), []byte("{}\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					runDir = filepath.Join(f.root, "run")
					writeRendezvous(t, runDir, rendezvous.Entry{
						PID:       4242,
						Protocol:  appwire.ProtocolVersion,
						Endpoint:  "ws://127.0.0.1:1/rpc",
						SourceID:  "local",
						ThreadID:  webTestSessionID,
						SessionID: webTestSessionID,
					})
				},
			}, webTestSessionID)

			oldRemoveFile := removeProjectSessionFile
			oldRemoveDir := removeProjectSessionDir
			oldRemoveRendezvous := removeProjectSessionRendezvousEntry
			oldRebuildPast := rebuildProjectDeletionPast
			t.Cleanup(func() {
				removeProjectSessionFile = oldRemoveFile
				removeProjectSessionDir = oldRemoveDir
				removeProjectSessionRendezvousEntry = oldRemoveRendezvous
				rebuildProjectDeletionPast = oldRebuildPast
			})
			failStep := true
			injected := errors.New("stop deletion at " + step)
			removeProjectSessionFile = func(path string) error {
				if failStep {
					switch step {
					case "mutation":
						if path == filepath.Join(f.stateDir, "mutations", webTestSessionID+".json") {
							return injected
						}
					case "queue":
						if path == filepath.Join(f.stateDir, "queues", webTestSessionID+".json") {
							return injected
						}
					case "task":
						if path == filepath.Join(f.stateDir, "tasks", webTestSessionID+".json") {
							return injected
						}
					case "api-log":
						if path == filepath.Join(f.stateDir, "sessions", webTestSessionID+".api.jsonl") {
							return injected
						}
					}
				}
				return oldRemoveFile(path)
			}
			removeProjectSessionDir = func(path string) error {
				if failStep && step == "session-directory" {
					return injected
				}
				return oldRemoveDir(path)
			}
			removeProjectSessionRendezvousEntry = func(dir string, entry rendezvous.Entry) error {
				if failStep && step == "rendezvous" {
					return injected
				}
				return oldRemoveRendezvous(dir, entry)
			}
			rebuildProjectDeletionPast = func(past *hubcore.PastIndex) (bool, error) {
				if failStep && step == "past-index" {
					return false, injected
				}
				return oldRebuildPast(past)
			}

			cfg := hubcore.WebConfig{
				HubStateRoot: f.root,
				StateDir:     f.root,
				RunDir:       runDir,
				Past:         f.past,
				Roster:       hubcore.NewRosterWithEntries(),
			}
			web := NewWebServer(cfg)
			_, deleteErr := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
				Key:        f.project.ID,
				WorkingDir: f.project.CanonicalPath,
			})
			if step == "past-index" {
				var wireErr appwire.WireError
				if !errors.As(deleteErr, &wireErr) || wireErr.Code != appwire.CodeInternalError {
					t.Fatalf("first delete error = %v, want AppWire internal error", deleteErr)
				}
			} else if deleteErr != nil {
				t.Fatalf("first project delete: %v", deleteErr)
			}
			store, err := hubcore.NewDeletionStore(f.root)
			if err != nil {
				t.Fatal(err)
			}
			if state, ok := store.TargetState(localAppRef(webTestSessionID), webTestSessionID); !ok || state != hubcore.DeletionStateDeleting {
				t.Fatalf("failed %s cleanup state = %q, %v, want deleting", step, state, ok)
			}

			failStep = false
			restoredPast := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(f.root, "projects", "*")))
			if _, err := restoredPast.Rebuild(); err != nil {
				t.Fatal(err)
			}
			_ = NewWebServer(hubcore.WebConfig{
				HubStateRoot: f.root,
				StateDir:     f.root,
				RunDir:       runDir,
				Past:         restoredPast,
				Roster:       hubcore.NewRosterWithEntries(),
			})
			store, err = hubcore.NewDeletionStore(f.root)
			if err != nil {
				t.Fatal(err)
			}
			if state, ok := store.TargetState(localAppRef(webTestSessionID), webTestSessionID); !ok || state != hubcore.DeletionStateDeleted {
				t.Fatalf("resumed %s cleanup state = %q, %v, want deleted", step, state, ok)
			}
		})
	}
}

func TestProjectDeleteRetainsSkippedDecisionsAndRemovesOnlyDeletedDecisions(t *testing.T) {
	t.Run("resumed live", func(t *testing.T) {
		checkProjectDeleteSkippedDecisions(t, func(f *projectDeleteFixture, skippedID string) {
			checks := 0
			oldProjectSessionLive := projectSessionLive
			projectSessionLive = func(_ *hubcore.Roster, id string) bool {
				checks++
				return checks > 2 && id == skippedID
			}
			t.Cleanup(func() { projectSessionLive = oldProjectSessionLive })
		})
	})
	t.Run("unreadable admission", func(t *testing.T) {
		checkProjectDeleteSkippedDecisions(t, func(f *projectDeleteFixture, skippedID string) {
			if err := os.Mkdir(filepath.Join(schema.SessionsDir(f.stateDir), "."+skippedID+".history-lock"), 0o700); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func checkProjectDeleteSkippedDecisions(t *testing.T, prepare func(*projectDeleteFixture, string)) {
	t.Helper()
	deletedID := projectDeleteCanonicalSessionIDs[0]
	skippedID := projectDeleteCanonicalSessionIDs[1]
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true}, deletedID, skippedID)
	pins := closeOnCleanup(t, hubcore.NewPinSectionStore(f.dbPath))
	section, _, err := pins.CreateOrReuseAndAssign("Research", "", deletedID, timeNowForTest())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pins.Assign(section.ID, "", skippedID, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	f.web = NewWebServer(hubcore.WebConfig{
		Past:        f.past,
		Archive:     f.archive,
		Favorite:    f.favorite,
		PinSections: pins,
		Roster:      hubcore.NewRosterWithEntries(),
	})
	if err := f.archive.Set("", "session", "unrelated-session", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.favorite.Set("", "session", "unrelated-session", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.archive.Set("", "project", "unrelated-project", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.favorite.Set("", "project", "unrelated-project", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}

	prepare(f, skippedID)
	response := f.delete(t)
	if len(response.Deleted) != 1 || response.Deleted[0] != deletedID || len(response.Skipped) != 1 || response.Skipped[0].ID != skippedID {
		t.Fatalf("partial deletion response=%+v", response)
	}
	f.requireDecisions(t, "session", deletedID, false)
	f.requireDecisions(t, "session", skippedID, true)
	f.requireDecisions(t, "project", f.project.ID, true)
	f.requireDecisions(t, "session", "unrelated-session", true)
	f.requireDecisions(t, "project", "unrelated-project", true)
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", deletedID+".meta.json")); !os.IsNotExist(err) {
		t.Fatalf("successfully deleted session metadata survived, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", skippedID+".meta.json")); err != nil {
		t.Fatalf("skipped session metadata was removed: %v", err)
	}
	assignments, err := pins.Assignments()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := assignments[hubcore.SessionPinKey("", deletedID)]; ok {
		t.Fatalf("deleted assignment survived: %+v", assignments)
	}
	if _, ok := assignments[hubcore.SessionPinKey("", skippedID)]; !ok {
		t.Fatalf("skipped assignment removed: %+v", assignments)
	}
}

func TestProjectDeleteReportsFavoriteStoreFailureAfterArtifactRemoval(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		hubStateRoot: true,
		noWeb:        true,
	}, webTestSessionID)
	f.favorite.SetFs(failingMkdirAllFS{Fs: afero.NewOsFs(), err: errors.New("favorite delete setup failure")})
	pokes := 0
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{
		HubStateRoot:  f.root,
		StateDir:      f.root,
		Past:          f.past,
		Archive:       f.archive,
		Favorite:      f.favorite,
		Roster:        hubcore.NewRosterWithEntries(),
		PokeAttention: func() { pokes++ },
	})
	defer hub.Close()
	f.past.SetOnRootChange(func() { web.navigation.Invalidate(navigationChangeHint{}) })
	client := dialHubRPCInitialized(t, hub)

	_, err := appwiretest.ProjectDelete(context.Background(), client, appwire.ProjectDeleteParams{
		Key:        f.project.ID,
		WorkingDir: f.project.CanonicalPath,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInternalError || !strings.Contains(wireErr.Message, "favorite store error: favorite delete setup failure") {
		t.Fatalf("favorite store failure = %v, want AppWire internal error", err)
	}
	if pokes != 1 {
		t.Fatalf("PokeAttention calls=%d, want exactly one after physical deletion", pokes)
	}
	for _, suffix := range []string{".meta.json", ".transcript.jsonl", ".log.jsonl", ".api.jsonl", ".future-artifact"} {
		if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID+suffix)); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed before reporting the store failure, err=%v", suffix, err)
		}
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", webTestSessionID)); !os.IsNotExist(err) {
		t.Fatalf("session directory should be removed before reporting the store failure, err=%v", err)
	}
	// Read the original database through a new store-independent SQL path: the
	// failing FavoriteStore must not make the retained row disappear or pretend
	// that the removed artifact was restored.
	assertProjectDeleteDecisionPresent(t, f.dbPath, "session", webTestSessionID, true)
	assertProjectDeleteDecisionPresent(t, f.dbPath, "project", f.project.ID, true)

	f.favorite.SetFs(afero.NewOsFs())
	if err := web.resumeProjectDeletions(); err != nil {
		t.Fatalf("resume deletion after favorite recovery: %v", err)
	}
	store, err := hubcore.NewDeletionStore(f.root)
	if err != nil {
		t.Fatal(err)
	}
	if state, ok := store.TargetState(localAppRef(webTestSessionID), webTestSessionID); !ok || state != hubcore.DeletionStateDeleted {
		t.Fatalf("decision retry state = %q, %v, want deleted", state, ok)
	}
	assertProjectDeleteDecisionAbsent(t, f.dbPath, "session", webTestSessionID)
	assertProjectDeleteDecisionAbsent(t, f.dbPath, "project", f.project.ID)
}

func TestProjectDeleteDoesNotScrubProjectRowsWhenPastIndexNoLongerHasTheSessions(t *testing.T) {
	sessionID := projectDeleteCanonicalSessionIDs[0]
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{noWeb: true}, sessionID)
	if err := f.archive.Set("", "session", "unrelated-session", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.favorite.Set("", "session", "unrelated-session", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.archive.Set("", "project", "unrelated-project", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	if err := f.favorite.Set("", "project", "unrelated-project", true, timeNowForTest()); err != nil {
		t.Fatal(err)
	}

	inputs := &hubcore.InputsVersion{}
	f.past.SetOnRootChange(inputs.Bump)
	// The session's metadata is removed and the index rebuilt after the
	// project was last seen, so the delete set is empty.
	if err := os.Remove(filepath.Join(f.stateDir, "sessions", sessionID+".meta.json")); err != nil {
		t.Fatalf("remove session metadata: %v", err)
	}
	if _, err := f.past.Rebuild(); err != nil {
		t.Fatalf("rebuild past index: %v", err)
	}

	f.web = NewWebServer(hubcore.WebConfig{
		Past:     f.past,
		Archive:  f.archive,
		Favorite: f.favorite,
		Roster:   hubcore.NewRosterWithEntries(),
		Inputs:   inputs,
	})
	f.delete(t)
	f.requireDecisions(t, "session", sessionID, true)
	f.requireDecisions(t, "project", f.project.ID, true)
	f.requireDecisions(t, "session", "unrelated-session", true)
	f.requireDecisions(t, "project", "unrelated-project", true)
	for _, suffix := range []string{".transcript.jsonl", ".log.jsonl", ".api.jsonl", ".future-artifact"} {
		if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", sessionID+suffix)); err != nil {
			t.Fatalf("remaining session artifact %s was touched: %v", suffix, err)
		}
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", sessionID)); err != nil {
		t.Fatalf("remaining session directory was touched: %v", err)
	}
}

// TestProjectDeleteDoesNotBroadcastWhenNothingRemoved covers a deletion that
// skips every session, before or after it commits its deletion record: nothing
// left the tree, so no client is told to read it again.
func TestProjectDeleteDoesNotBroadcastWhenNothingRemoved(t *testing.T) {
	for _, tc := range []struct {
		name string
		skip func(*testing.T)
	}{
		{"session becomes live", func(t *testing.T) {
			checks := 0
			old := projectSessionLive
			projectSessionLive = func(*hubcore.Roster, string) bool {
				checks++
				return checks > 1
			}
			t.Cleanup(func() { projectSessionLive = old })
		}},
		{"files cannot be removed", func(t *testing.T) {
			oldFile, oldDir := removeProjectSessionFile, removeProjectSessionDir
			refuse := func(string) error { return errors.New("injected removal failure") }
			removeProjectSessionFile, removeProjectSessionDir = refuse, refuse
			t.Cleanup(func() { removeProjectSessionFile, removeProjectSessionDir = oldFile, oldDir })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
				noStores: true,
				noWeb:    true,
			}, webTestSessionID)
			inputs := &hubcore.InputsVersion{}
			f.web = NewWebServer(testWebConfig(t, hubcore.WebConfig{Past: f.past, Roster: hubcore.NewRosterWithEntries(), Inputs: inputs}))
			web := f.web
			if _, err := web.navigation.Refresh(t.Context(), navigationChangeHint{}); err != nil {
				t.Fatal(err)
			}
			web.navigation.DrainPublications()
			// Navigation has not read this session yet, so any refresh the deletion
			// makes has a change to publish.
			writeSession(t, filepath.Join(f.root, "projects", "unread-0123456789"), projectDeleteCanonicalSessionIDs[1], t.TempDir())
			if _, err := f.past.Rebuild(); err != nil {
				t.Fatal(err)
			}
			f.past.SetOnRootChange(func() { web.navigation.Invalidate(navigationChangeHint{}) })
			sequence, version := web.navigation.Capability().Sequence, inputs.Load()
			tc.skip(t)

			got, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{Key: f.project.ID, WorkingDir: f.project.CanonicalPath})
			if err != nil {
				t.Fatalf("project delete: %v", err)
			}
			if got.Deleted == nil || len(got.Deleted) != 0 || len(got.Skipped) != 1 {
				t.Fatalf("deleted=%#v skipped=%+v, want an empty array and one skip", got.Deleted, got.Skipped)
			}
			if web.navigation.invalidationPending() || inputs.Load() != version {
				t.Fatalf("a deletion that removed nothing marked navigation stale (inputs version %d -> %d)", version, inputs.Load())
			}
			if sent := web.navigation.DrainPublications(); len(sent) != 0 || len(got.Navigation.Targets) != 0 || web.navigation.Capability().Sequence != sequence {
				t.Fatalf("a deletion that removed nothing published %+v and answered %+v", sent, got.Navigation)
			}
		})
	}
}

func TestProjectDeleteResumesAfterRemovingDelegateParent(t *testing.T) {
	parentID, childID := projectDeleteCanonicalSessionIDs[0], projectDeleteCanonicalSessionIDs[1]
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		projectDir:     "work",
		stateInProject: true,
		memoryPast:     true,
		noStores:       true,
		hubStateRoot:   true,
		prepare: func(f *projectDeleteFixture) {
			meta, err := schema.LoadSessionMeta(f.stateDir, childID)
			if err != nil {
				t.Fatal(err)
			}
			meta.ParentSessionID, meta.JobTreeRootSessionID, meta.IsSubagent = parentID, parentID, true
			if err := schema.SaveSessionMeta(f.stateDir, meta); err != nil {
				t.Fatal(err)
			}
		},
	}, parentID, childID)
	oldRemove := removeProjectSessionFile
	t.Cleanup(func() { removeProjectSessionFile = oldRemove })
	removeProjectSessionFile = func(path string) error {
		if filepath.Base(path) == childID+".future-artifact" {
			return errors.New("interrupted child cleanup")
		}
		return oldRemove(path)
	}
	if _, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{Key: f.project.ID, WorkingDir: f.project.CanonicalPath}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", parentID+".meta.json")); !os.IsNotExist(err) {
		t.Fatalf("parent not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", childID+".meta.json")); err != nil {
		t.Fatalf("child not retained: %v", err)
	}
	removeProjectSessionFile = oldRemove
	restored := newRebuiltPastIndex(t, filepath.Join(f.root, "projects", "*"))
	_ = NewWebServer(hubcore.WebConfig{HubStateRoot: f.root, StateDir: f.root, Past: restored, Roster: hubcore.NewRosterWithEntries()})
	if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", childID+".meta.json")); !os.IsNotExist(err) {
		t.Fatalf("recovery retained child: %v", err)
	}
}

func TestDeletionPreservesSuccessWhenPostCleanupRosterScanFails(t *testing.T) {
	for _, wholeProject := range []bool{false, true} {
		t.Run(fmt.Sprint("project=", wholeProject), func(t *testing.T) {
			id := projectDeleteCanonicalSessionIDs[0]
			f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
				projectDir:     "work",
				stateInProject: true,
				memoryPast:     true,
				noStores:       true,
				noWeb:          true,
				hubStateRoot:   true,
			}, id)
			runDir := filepath.Join(f.root, "run")
			if err := os.MkdirAll(runDir, 0755); err != nil {
				t.Fatal(err)
			}
			roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
			roster.Refresh()
			f.web = NewWebServer(hubcore.WebConfig{HubStateRoot: f.root, StateDir: f.root, Past: f.past, Roster: roster})
			web := f.web
			oldRemove := removeProjectSessionFile
			t.Cleanup(func() { removeProjectSessionFile = oldRemove })
			removeProjectSessionFile = func(path string) error {
				if err := oldRemove(path); err != nil {
					return err
				}
				if filepath.Base(path) == id+".meta.json" {
					if err := os.Remove(runDir); err != nil {
						return err
					}
					return os.WriteFile(runDir, []byte("not a directory"), 0600)
				}
				return nil
			}
			var deleted []string
			if wholeProject {
				response, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{Key: f.project.ID, WorkingDir: f.project.CanonicalPath})
				if err != nil {
					t.Errorf("completed project deletion failed: %v", err)
				}
				deleted = response.Deleted
				if _, deleting := web.cfg.DeletionStore.DeletingProject(f.project.ID); deleting {
					t.Error("completed cleanup left deletion in progress")
				}
			} else {
				response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(id)})
				if err != nil {
					t.Errorf("completed session deletion failed: %v", err)
				}
				deleted = response.Deleted
			}
			if len(deleted) != 1 || deleted[0] != id {
				t.Errorf("deleted=%v", deleted)
			}
			if roster.OwnershipError() == nil {
				t.Error("fixture did not preserve roster scan failure")
			}
			if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", id+".meta.json")); !os.IsNotExist(err) {
				t.Errorf("artifact was not removed: %v", err)
			}
		})
	}
}

// A deleted session takes every projection's index sidecar with it, including
// the ones built by daemons older or newer than this hub.
func TestProjectDeletionArtifactsRemoveEveryProjectionsIndexSidecar(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "p")
	writeSession(t, stateDir, webTestSessionID, root)
	transcriptPath := schema.SessionTranscriptPath(stateDir, webTestSessionID)
	sidecars := []string{transcriptindex.DirFor(transcriptPath), transcriptPath + ".index", transcriptPath + ".index-0badc0de"}
	for _, dir := range sidecars {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	web := NewWebServer(hubcore.WebConfig{HubStateRoot: root, StateDir: root, Roster: hubcore.NewRosterWithEntries()})

	if err := web.removeProjectDeletionArtifacts(stateDir, webTestSessionID); err != nil {
		t.Fatal(err)
	}
	for _, dir := range sidecars {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("sidecar %s survived the deletion: %v", dir, err)
		}
	}
}

// A save that dies before its rename leaves a temporary file that holds the
// session's text, so a deletion takes it too, and leaves other sessions' files.
func TestDeletedSessionLeavesNoTemporaryFiles(t *testing.T) {
	stateDir := t.TempDir()
	deleted, kept := projectDeleteCanonicalSessionIDs[0], projectDeleteCanonicalSessionIDs[1]
	leftovers := func(id string) []string {
		return []string{
			filepath.Join("sessions", id+".meta.json.tmp-7"),
			filepath.Join("mutations", id+".json"),
			filepath.Join("mutations", id+".json.tmp-7"),
			filepath.Join("queues", id+".json.tmp-7"),
			filepath.Join("tasks", id+".json"),
			filepath.Join("tasks", id+".json.tmp-7"),
			filepath.Join("tasks", id+".json.tmp-8"),
			filepath.Join("tasks", id+".json.tmp"),
		}
	}
	for _, id := range []string{deleted, kept} {
		writeSession(t, stateDir, id, "/tmp/del-project")
		for _, name := range leftovers(id) {
			path := filepath.Join(stateDir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("text"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	web := NewWebServer(hubcore.WebConfig{StateDir: stateDir, RunDir: t.TempDir(), Roster: hubcore.NewRosterWithEntries()})
	if err := web.cleanupProjectDeletionTarget(stateDir, deleted); err != nil {
		t.Fatal(err)
	}
	for _, name := range leftovers(deleted) {
		if _, err := os.Stat(filepath.Join(stateDir, name)); !os.IsNotExist(err) {
			t.Errorf("%s outlived its session: %v", name, err)
		}
	}
	for _, name := range leftovers(kept) {
		if _, err := os.Stat(filepath.Join(stateDir, name)); err != nil {
			t.Errorf("%s of another session: %v", name, err)
		}
	}
}

// Unlike the retry regression, this request has no committed deletion record.
// Cancellation while reserving B must not turn A into a partial deletion.
func TestHubRPCFreshProjectDeleteCanceledBeforeCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, workDir, hubRoot := t.TempDir(), t.TempDir(), t.TempDir()
		project, err := identifier.ResolveProject(workDir)
		if err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(root, "projects", project.ID)
		first, second := projectDeleteCanonicalSessionIDs[0], projectDeleteCanonicalSessionIDs[1]
		artifacts := make(map[string][]byte)
		for _, id := range []string{first, second} {
			buildRPCSessionWithWorkingDir(t, stateDir, id, project.CanonicalPath)
			for _, suffix := range []string{".meta.json", ".transcript.jsonl"} {
				path := filepath.Join(stateDir, "sessions", id+suffix)
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				artifacts[path] = data
			}
		}
		past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
		if _, err := past.Rebuild(); err != nil {
			t.Fatal(err)
		}
		if entries := past.All(); len(entries) != 2 {
			t.Fatalf("fresh project fixture did not index both sessions: %+v", entries)
		}
		locks := hubcore.NewResumeLocks()
		web := NewWebServer(hubcore.WebConfig{
			StateDir: root, HubStateRoot: hubRoot, LaunchConfigRoot: t.TempDir(), PluginRoot: t.TempDir(),
			Past: past, ResumeLocks: locks, CredsStore: newTestCredentialsStore(t),
		})
		if records := web.cfg.DeletionStore.Deleting(); len(records) != 0 {
			t.Fatalf("fresh fixture already has deletion records: %+v", records)
		}
		for _, id := range []string{first, second} {
			if state, exists := web.cfg.DeletionStore.TargetState("local:"+id, id); exists {
				t.Fatalf("fresh fixture already fences %s: %s", id, state)
			}
		}

		// This probes the real external file reservation, not an internal seam.
		reserveFirst := func() error {
			owner, err := llm.NewSessionAPILogger(stateDir)
			if err != nil {
				return err
			}
			defer func() { _ = owner.Close() }()
			return owner.ReserveSession(first)
		}
		blocked := locks.For(second)
		blocked.Lock()
		release := sync.OnceFunc(blocked.Unlock)
		defer release()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		params, err := json.Marshal(appwire.ProjectDeleteParams{Key: project.ID, WorkingDir: project.CanonicalPath})
		if err != nil {
			t.Fatal(err)
		}

		// The broken path logs canceled navigation after committing/removing A.
		// Capture stderr and assert silence; unexpected diagnostics remain part
		// of the failure report rather than being discarded.
		stderr, err := os.CreateTemp(t.TempDir(), "fresh-delete-stderr-")
		if err != nil {
			t.Fatal(err)
		}
		previousStderr := os.Stderr
		os.Stderr = stderr
		defer func() {
			cancel()
			release()
			synctest.Wait()
			os.Stderr = previousStderr
			_ = stderr.Close()
		}()
		type result struct {
			response any
			err      error
		}
		completed := make(chan result, 1)
		go func() {
			response, err := web.appRPC.Router().Dispatch(ctx, appwire.Request{Method: appwire.MethodEvenerProjectDelete, Params: params})
			completed <- result{response, err}
		}()
		synctest.Wait()
		if locks.For(first).TryLock() {
			locks.For(first).Unlock()
			t.Fatal("fresh deletion did not acquire A before waiting for B")
		}
		if err := reserveFirst(); !errors.Is(err, llm.ErrAPILogTargetLocked) {
			t.Fatalf("fresh deletion did not reserve A's API log before waiting for B: %v", err)
		}
		select {
		case got := <-completed:
			t.Fatalf("fresh deletion returned before cancellation with B held: %+v", got)
		default:
		}

		cancel()
		synctest.Wait()
		select {
		case got := <-completed:
			if got.err == nil {
				t.Errorf("canceled fresh deletion reported success: %+v", got.response)
			}
		default:
			t.Error("canceled fresh deletion still waits for B")
		}
		if !locks.For(first).TryLock() {
			t.Error("canceled fresh deletion retained A's alias")
		} else {
			locks.For(first).Unlock()
		}
		if err := reserveFirst(); err != nil {
			t.Errorf("canceled fresh deletion retained A's API-log reservation: %v", err)
		}
		if blocked.TryLock() {
			blocked.Unlock()
			t.Error("canceled fresh deletion released B's other owner")
		}
		for path, before := range artifacts {
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, before) {
				t.Errorf("canceled fresh deletion changed saved artifact %s: read error=%v", filepath.Base(path), err)
			}
		}
		// Reopen the actual durable store so a committed tombstone cannot hide
		// behind stale in-memory state or successful artifact cleanup.
		store, err := hubcore.NewDeletionStore(hubRoot)
		if err != nil {
			t.Fatal(err)
		}
		if records := store.Deleting(); len(records) != 0 {
			t.Errorf("canceled fresh deletion committed a deletion record: %+v", records)
		}
		for _, id := range []string{first, second} {
			if state, exists := store.TargetState("local:"+id, id); exists {
				t.Errorf("canceled fresh deletion committed target tombstone %s: %s", id, state)
			}
		}
		diagnostic, err := os.ReadFile(stderr.Name())
		if err != nil {
			t.Fatal(err)
		}
		if len(diagnostic) != 0 {
			t.Errorf("canceled fresh deletion emitted unexpected diagnostics: %s", diagnostic)
		}
		// Every assertion above happens while B is still owned. Deferred
		// release also drains the handler when a precondition fails.
	})
}

func TestHubProjectDeleteAppWireRejectsMissingKey(t *testing.T) {
	web := NewWebServer(hubcore.WebConfig{
		Past:   hubcore.NewPastIndex(""),
		Roster: hubcore.NewRosterWithEntries(),
	})

	_, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("error = %v, want AppWire error", err)
	}
	if wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("error code = %d, want %d (%v)", wireErr.Code, appwire.CodeInvalidParams, wireErr)
	}

}

func dispatchProjectDelete(t *testing.T, web *WebServer, params appwire.ProjectDeleteParams) (appwire.ProjectDeleteResponse, error) {
	t.Helper()
	return dispatchAppwire[appwire.ProjectDeleteResponse](context.Background(), t, web.appRPC.Router(), appwire.MethodEvenerProjectDelete, params)
}

// reachFixture is two projects on disk. Project A holds a root, a subagent that
// ran from project B's directory, and an orphan subagent (its parent is gone)
// that ran from A's directory. Project B holds an unrelated root with its own
// subagent.
type reachFixture struct {
	root         string
	a, b         identifier.Project
	stateA       string
	stateB       string
	rootA        string
	roamingChild string // subagent of rootA whose working dir is project B
	orphanA      string // subagent in A's directory whose parent is not indexed
	rootB        string
	childB       string // subagent of rootB
	web          *WebServer
	dbPath       string
	pins         *hubcore.PinSectionStore
	archive      *hubcore.ArchiveStore
	favorite     *hubcore.FavoriteStore
}

func newReachFixture(t *testing.T) reachFixture {
	t.Helper()
	f := reachFixture{root: t.TempDir()}
	resolve := func(name string) identifier.Project {
		dir := filepath.Join(f.root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		project, err := identifier.ResolveProject(dir)
		if err != nil {
			t.Fatal(err)
		}
		return project
	}
	f.a, f.b = resolve("a"), resolve("b")
	f.stateA = filepath.Join(f.root, "projects", f.a.ID)
	f.stateB = filepath.Join(f.root, "projects", f.b.ID)
	newID := func() string {
		id, err := identifier.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.rootA, f.roamingChild, f.orphanA, f.rootB, f.childB = newID(), newID(), newID(), newID(), newID()
	subagent := func(stateDir, id, parent, dir string) {
		writeSession(t, stateDir, id, dir)
		meta, err := schema.LoadSessionMeta(stateDir, id)
		if err != nil {
			t.Fatal(err)
		}
		meta.ParentSessionID, meta.JobTreeRootSessionID, meta.IsSubagent = parent, parent, true
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	writeSession(t, f.stateA, f.rootA, f.a.CanonicalPath)
	subagent(f.stateB, f.roamingChild, f.rootA, f.b.CanonicalPath)
	subagent(f.stateA, f.orphanA, newID(), f.a.CanonicalPath)
	writeSession(t, f.stateB, f.rootB, f.b.CanonicalPath)
	subagent(f.stateB, f.childB, f.rootB, f.b.CanonicalPath)

	f.dbPath = filepath.Join(f.root, "index.db")
	past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(f.root, "projects", "*"), f.dbPath))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	f.archive = closeOnCleanup(t, hubcore.NewArchiveStore(f.dbPath))
	f.favorite = closeOnCleanup(t, hubcore.NewFavoriteStore(f.dbPath))
	f.pins = closeOnCleanup(t, hubcore.NewPinSectionStore(f.dbPath))
	f.web = NewWebServer(hubcore.WebConfig{
		HubStateRoot: f.root, StateDir: f.root, Past: past, Archive: f.archive,
		Favorite: f.favorite, PinSections: f.pins, Roster: hubcore.NewRosterWithEntries(),
	})
	return f
}

func (f reachFixture) metaExists(stateDir, id string) bool {
	_, err := os.Stat(filepath.Join(stateDir, "sessions", id+".meta.json"))
	return err == nil
}

func (f reachFixture) deleteProjectA(t *testing.T) appwire.ProjectDeleteResponse {
	t.Helper()
	resp, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{Key: f.a.ID, WorkingDir: f.a.CanonicalPath})
	if err != nil {
		t.Fatalf("project delete: %v", err)
	}
	return resp
}

func TestProjectDeleteReachesExactlyProjectSessionsAcrossDirectories(t *testing.T) {
	f := newReachFixture(t)
	resp := f.deleteProjectA(t)
	t.Run("deleted response lists exactly the reached sessions", func(t *testing.T) {
		want := []string{f.rootA, f.roamingChild, f.orphanA}
		got := append([]string(nil), resp.Deleted...)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("deleted = %v, want %v", got, want)
		}
	})
	for _, tc := range []struct {
		name     string
		stateDir string
		id       string
		want     bool
	}{
		{"root in project A", f.stateA, f.rootA, false},
		{"subagent that ran from project B's directory", f.stateB, f.roamingChild, false},
		{"orphan subagent in project A's directory", f.stateA, f.orphanA, false},
		{"root of project B", f.stateB, f.rootB, true},
		{"subagent of project B", f.stateB, f.childB, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.metaExists(tc.stateDir, tc.id); got != tc.want {
				t.Fatalf("%s: meta exists = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestProjectDeleteScrubsDecisionsOfReachedSubagent(t *testing.T) {
	f := newReachFixture(t)
	now := timeNowForTest()
	for _, id := range []string{f.roamingChild, f.childB} {
		if err := f.archive.Set("", "session", id, true, now); err != nil {
			t.Fatal(err)
		}
		if err := f.favorite.Set("", "session", id, true, now); err != nil {
			t.Fatal(err)
		}
	}
	f.deleteProjectA(t)
	assertArchiveDecisionAbsent(t, f.archive, "session", f.roamingChild)
	assertProjectDeleteDecisionAbsent(t, f.dbPath, "session", f.roamingChild)
	assertArchiveDecisionPresent(t, f.archive, "session", f.childB, true)
	assertProjectDeleteDecisionPresent(t, f.dbPath, "session", f.childB, true)
}

// A delete interrupted after fencing must resume against the state directory
// each target lives in, including a reached subagent that lives in another
// project's directory.
func TestProjectDeleteResumeFindsReachedSubagentInAnotherProjectDirectory(t *testing.T) {
	f := newReachFixture(t)
	oldRemove := removeProjectSessionFile
	t.Cleanup(func() { removeProjectSessionFile = oldRemove })
	removeProjectSessionFile = func(path string) error {
		if filepath.Base(path) == f.roamingChild+".future-artifact" {
			return errors.New("interrupted cleanup")
		}
		return oldRemove(path)
	}
	f.deleteProjectA(t)
	if !f.metaExists(f.stateB, f.roamingChild) {
		t.Fatal("fixture: interrupted cleanup should have retained the subagent")
	}
	removeProjectSessionFile = oldRemove

	restored := newRebuiltPastIndex(t, filepath.Join(f.root, "projects", "*"))
	_ = NewWebServer(hubcore.WebConfig{HubStateRoot: f.root, StateDir: f.root, Past: restored, Roster: hubcore.NewRosterWithEntries()})
	if f.metaExists(f.stateB, f.roamingChild) {
		t.Fatal("resume did not finish deleting the subagent from its own project's directory")
	}
	if !f.metaExists(f.stateB, f.rootB) {
		t.Fatal("resume deleted another project's root")
	}
}
