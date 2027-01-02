//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
)

type loggingModelLister struct{ serveLoggingAdapter }

func (a loggingModelLister) LiveModels(ctx context.Context) ([]registry.Model, error) {
	_, err := a.Complete(ctx, llm.Request{Provider: a.Name(), Model: "*"})
	return []registry.Model{{ID: "gpt-5.2"}}, err
}

func TestKnownSessionListingWaitsForPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, id := t.TempDir(), identifier.MustNewSessionID()
		client := llm.NewClient()
		client.Register(loggingModelLister{})
		reserve, closeLog, err := cmdutil.AttachSessionAPILogger(t.Context(), client, dir, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		defer closeLog()
		publish, err := schema.TryPublishTranscript(dir, id)
		if err != nil {
			t.Fatal(err)
		}
		defer publish()
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		done := make(chan error, 1)
		var session *agent.Session
		go func() {
			var err error
			session, err = agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), env, agent.SessionConfig{
				StateDir: dir, SessionID: id, AcquireSessionOwnership: reserve, DisableMemory: true,
			})
			done <- err
		}()
		synctest.Wait()
		logPath := schema.SessionAPILogPath(dir, id)
		if _, err := os.Stat(logPath); !os.IsNotExist(err) {
			t.Errorf("listing opened the session log during publication: %v", err)
		}
		if err := os.Rename(schema.SessionsDir(dir), filepath.Join(dir, "prior")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(schema.SessionsDir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		publish()
		if err := testwait.Receive(t, "known session startup", done); err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		if info, err := os.Stat(logPath); err != nil || info.Size() == 0 {
			t.Errorf("missing listing in the current store: %v", err)
		}
		other, err := llm.NewSessionAPILogger(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if err := other.ReserveSession(id); !errors.Is(err, llm.ErrAPILogTargetLocked) {
			t.Fatalf("competing owner in current store: %v", err)
		}
	})
}

func TestLaunchCancellationDuringPublication(t *testing.T) {
	for _, mode := range []string{"run", "serve", "acp", "acp-child", "acp-reconcile"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir, runDir, id := t.TempDir(), t.TempDir(), identifier.MustNewSessionID()
				seedResumableSession(t, dir, id, id)
				publish, err := schema.TryPublishTranscript(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				defer publish()
				publisher, err := llm.NewSessionAPILogger(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer publisher.Close()
				if err := publisher.ReserveSession(id); err != nil {
					t.Fatal(err)
				}
				unlock, applied, err := schema.AcquireSessionLivelock(dir, id)
				if err != nil || !applied {
					t.Fatalf("publisher livelock: applied=%v err=%v", applied, err)
				}
				defer unlock()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var launch func() error
				switch mode {
				case "run":
					installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
					launch = func() error {
						return run(ctx, runConfig{resume: id, prompt: "wait", workDir: dir, stateDir: dir,
							noDefaultMarketplaces: true, stdout: io.Discard, stderr: io.Discard})
					}
				case "serve":
					installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
					deps := defaultServeDeps()
					deps.seedMarketplaces = func(context.Context) error { return nil }
					deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) {
						return ctx, cancel
					}
					launch = func() error {
						return runServeWithDeps([]string{"--dir", dir, "--state-dir", dir, "--run-dir", runDir, "--resume", id}, deps)
					}
				case "acp":
					launch = func() error {
						return serveACP(ctx, cancel, defaultServeDeps(), "fixture", id, dir, dir, runDir, "", 0, nil, "", acpFullLaunchConfig{}, 0)
					}
				case "acp-child", "acp-reconcile":
					driver := newACPDelegateDriver(dir, dir)
					child := acpdelegate.Child{ChildSessionID: id, Harness: "fixture", WorkingDir: dir}
					launch = func() error {
						if mode == "acp-reconcile" {
							_, err := driver.ReconcileChild(ctx, child, false)
							return err
						}
						_, err := driver.ResumeChild(ctx, child)
						return err
					}
				}
				done := make(chan error, 1)
				go func() { done <- launch() }()
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("launch returned during publication: %v", err)
				default:
				}
				cancel()
				synctest.Wait()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("canceled launch: %v", err)
					}
				default:
					publish()
					t.Fatalf("launch waited for publication despite cancellation: %v", testwait.Receive(t, "launch", done))
				}
			})
		})
	}
}

func TestRunResumeWithStateDirAlias(t *testing.T) {
	for _, tc := range []struct {
		name, apiLog string
		dotDot, fail bool
	}{
		{name: "ordinary symlink", apiLog: "off"},
		{name: "physical parent", apiLog: "off", dotDot: true},
		{name: "physical parent rollback", apiLog: "on", dotDot: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testfs.CanonicalTempDir(t)
			selected, other := filepath.Join(root, "b", "state"), filepath.Join(root, "a", "state")
			const sourceID = "02wMz5Txv1C3Hut0M8GCeC"
			seedResumableSession(t, other, sourceID, sourceID)
			seedCrossBucketSession(t, selected, sourceID, func(m *schema.SessionMeta) { m.Config.DisableMemory = true })
			const marker = "physical-parent-turn"
			writer, _, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(selected, sourceID), sourceID)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User(marker)), transcript.RecordOptions{Door: transcript.DoorSynced})
			if err := errors.Join(err, writer.Close()); err != nil || !rec.Recorded {
				t.Fatalf("seed selected history: recorded=%v err=%v", rec.Recorded, err)
			}
			link := filepath.Join(root, "a", "link")
			target, input := selected, link
			if tc.dotDot {
				target = filepath.Join(root, "b", "sub")
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
				input += "/../state" // Join would discard the symlink before the kernel sees it.
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			before := snapshotMemoryDir(t, other)
			installRunScriptedProvider(t, &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return scriptedCommunicate("answer") },
			}})
			oldEnsure, oldAttach, oldRestore := runEnsureUserConfigDirs, runAttachAPILogger, runRestoreSession
			t.Cleanup(func() {
				runEnsureUserConfigDirs, runAttachAPILogger, runRestoreSession = oldEnsure, oldAttach, oldRestore
			})
			runEnsureUserConfigDirs = func() error { return nil }
			var childID string
			runAttachAPILogger = func(ctx context.Context, client *llm.Client, dir string, warnings io.Writer, record bool) (func(string) error, func() error, error) {
				reserve, closeLog, err := oldAttach(ctx, client, dir, warnings, record)
				return func(id string) error {
					if err := reserve(id); err != nil {
						return err
					}
					childID = id
					if _, err := os.Stat(schema.SessionAPILogPath(selected, id)); err != nil {
						t.Errorf("reservation missing from selected store: %v", err)
					}
					return nil
				}, closeLog, err
			}
			runRestoreSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
				competitor, err := llm.NewSessionOwnershipAPILogger(selected)
				if err != nil {
					t.Fatal(err)
				}
				defer competitor.Close() //nolint:errcheck
				if err := competitor.ReserveSession(meta.ID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
					t.Fatalf("selected child ownership: %v", err)
				}
				body, err := os.ReadFile(schema.SessionTranscriptPath(selected, meta.ID))
				if err != nil || meta.ID != childID || !meta.Config.DisableMemory || !bytes.Contains(body, []byte(marker)) {
					t.Fatalf("wrong child or parent history: child=%q reserved=%q err=%v", meta.ID, childID, err)
				}
				if tc.fail {
					return nil, errStopAfterResumeWithRestore
				}
				return oldRestore(client, profile, env, meta, cfg)
			}
			err = run(context.Background(), runConfig{
				resumeWith: sourceID, prompt: "next", workDir: root, stateDir: input, apiLog: tc.apiLog,
				noDefaultMarketplaces: true, stdout: io.Discard, stderr: io.Discard,
			})
			if !maps.Equal(before, snapshotMemoryDir(t, other)) {
				t.Error("unselected state tree changed")
			}
			if tc.fail {
				if !errors.Is(err, errStopAfterResumeWithRestore) {
					t.Fatalf("expected post-publication failure: %v", err)
				}
				for _, path := range []string{schema.SessionTranscriptPath(selected, childID), schema.SessionMetaPath(selected, childID), schema.SessionAPILogPath(selected, childID)} {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Fatalf("rollback left %q: %v", path, err)
					}
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRunResumeWithReservationReportsInspectionFailure(t *testing.T) {
	state := testfs.CanonicalTempDir(t)
	id := identifier.MustNewSessionID()
	if err := os.WriteFile(schema.SessionsDir(state), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := removeUnusedResumeWithReservation(state, id)
	var pathErr *os.PathError
	if !errors.Is(err, syscall.ENOTDIR) || !errors.As(err, &pathErr) || pathErr.Path == schema.SessionAPILogPath(state, id) {
		t.Fatalf("expected failed child inspection before removal, got %v", err)
	}
}

func TestRunResumeWithReservationSurvivesChildPublication(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{name: "metadata visible"},
		{name: "metadata writer busy", wantErr: schema.ErrTranscriptBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := testfs.CanonicalTempDir(t)
			parent, id := identifier.MustNewSessionID(), identifier.MustNewSessionID()
			seedResumableSession(t, state, parent, parent)
			reserve, closeLog, err := cmdutil.AttachSessionAPILogger(t.Context(), llm.NewClient(), state, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			defer closeLog()
			if err := reserve(id); err != nil {
				t.Fatal(err)
			}
			if errors.Is(tc.wantErr, schema.ErrTranscriptBusy) {
				unlock, err := schema.LockFile(filepath.Join(schema.SessionsDir(state), id+schema.SessionMetaLockSuffix))
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}
			// A directory sync can fail after the metadata rename. Cleanup
			// sees that same published state, or an unfinished body on contention.
			_, err = agent.PrepareAsideLaunch(state, parent, id, schema.ConfigSnapshot{})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("prepare child: %v, want %v", err, tc.wantErr)
			}
			if _, err := os.Stat(schema.SessionTranscriptPath(state, id)); err != nil {
				t.Fatal(err)
			}
			if err := removeUnusedResumeWithReservation(state, id); err != nil {
				t.Fatal(err)
			}
			other, err := llm.NewSessionOwnershipAPILogger(state)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			if err := other.ReserveSession(id); !errors.Is(err, llm.ErrAPILogTargetLocked) {
				t.Fatalf("concurrent ownership of surviving child: %v", err)
			}
		})
	}
}

func TestRunResumeWithFailedReservationPreservesForeignOwnedChild(t *testing.T) {
	for _, tc := range []struct {
		name, mode, apiLog string
		commit             bool
	}{
		{name: "live foreign owner", mode: "live"},
		{name: "completed foreign writer", mode: "completed"},
		{name: "unfinished foreign transcript", mode: "unfinished"},
		{name: "reservation precedes publication", mode: "fresh"},
		{name: "one-shot ownership only", mode: "fresh", apiLog: "off", commit: true},
		{name: "one-shot recording", mode: "fresh", apiLog: "on", commit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installRunScriptedProvider(t, &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return scriptedCommunicate("answer") },
			}})
			oldAttach := runAttachAPILogger
			oldEnsure := runEnsureUserConfigDirs
			oldResolve := runResolvePlugins
			oldRestore := runRestoreSession
			t.Cleanup(func() {
				runAttachAPILogger = oldAttach
				runEnsureUserConfigDirs = oldEnsure
				runResolvePlugins = oldResolve
				runRestoreSession = oldRestore
			})
			runEnsureUserConfigDirs = func() error { return nil }
			runResolvePlugins = func(context.Context, []string, *[]string) (plugins.LaunchPluginResolution, error) {
				return plugins.LaunchPluginResolution{}, nil
			}
			read := func(path string) []byte {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read %s: %v", path, err)
				}
				return data
			}
			stateDir := testfs.CanonicalTempDir(t)
			const sourceID = "02wMz5Txv1C3Hut0M8GCeC"
			seedResumableSession(t, stateDir, sourceID, sourceID)
			sourceMeta, err := schema.LoadSessionMeta(stateDir, sourceID)
			if err != nil {
				t.Fatalf("load source metadata: %v", err)
			}
			sourceTranscriptPath := schema.SessionTranscriptPath(stateDir, sourceID)
			sourceMetaPath := schema.SessionMetaPath(stateDir, sourceID)
			sourceTranscript, sourceMetaBytes := read(sourceTranscriptPath), read(sourceMetaPath)
			exists := func(path string) bool {
				_, statErr := os.Stat(path)
				if statErr != nil && !os.IsNotExist(statErr) {
					t.Fatalf("inspect %s: %v", path, statErr)
				}
				return statErr == nil
			}

			var childID string
			var foreignTranscript, foreignMeta, foreignAPILog []byte
			var foreignLogger *llm.APILogger
			var publishedBeforeReserve, publishedAfterReserve bool
			var foreignBlockedAfterReserve, foreignBlockedAtRestore bool
			runRestoreSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
				if tc.mode != "fresh" {
					t.Fatal("restore called for a foreign-owned child")
				}
				if meta.ID != childID {
					t.Fatalf("restore session = %q, want reserved child %q", meta.ID, childID)
				}
				if err := foreignLogger.ReserveSession(meta.ID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
					t.Fatalf("foreign reservation at publication = %v, want API-log ownership refusal", err)
				}
				foreignBlockedAtRestore = true
				if tc.commit {
					return oldRestore(client, profile, env, meta, cfg)
				}
				return nil, errStopAfterResumeWithRestore
			}
			runAttachAPILogger = func(ctx context.Context, client *llm.Client, gotStateDir string, warnings io.Writer, recordAttempts bool) (func(string) error, func() error, error) {
				if gotStateDir != stateDir || recordAttempts != (tc.apiLog == "on") {
					t.Fatalf("logger store = %q, recording = %v", gotStateDir, recordAttempts)
				}
				reserveCreator, closeCreator, err := oldAttach(ctx, client, gotStateDir, warnings, recordAttempts)
				if err != nil {
					return nil, nil, err
				}
				foreignLogger, err = llm.NewSessionOwnershipAPILogger(gotStateDir)
				if err != nil {
					_ = closeCreator()
					return nil, nil, err
				}
				return func(id string) error {
						childID = id
						metaPath := schema.SessionMetaPath(gotStateDir, id)
						transcriptPath := schema.SessionTranscriptPath(gotStateDir, id)
						if tc.mode == "fresh" {
							publishedBeforeReserve = exists(metaPath) || exists(transcriptPath)
							if err := reserveCreator(id); err != nil {
								return err
							}
							publishedAfterReserve = exists(metaPath) || exists(transcriptPath)
							if err := foreignLogger.ReserveSession(id); !errors.Is(err, llm.ErrAPILogTargetLocked) {
								t.Fatalf("foreign reservation after ours = %v, want API-log ownership refusal", err)
							}
							foreignBlockedAfterReserve = true
							return nil
						}
						foreignID, err := agent.AsideSessionWithConfig(gotStateDir, sourceID, sourceMeta.Config.Clone(), agent.WithForkChildID(id))
						if err != nil || foreignID != id {
							t.Fatalf("materialize foreign child = %q, %v; want %q", foreignID, err, id)
						}
						if err := foreignLogger.ReserveSession(id); err != nil {
							t.Fatalf("foreign owner reserve: %v", err)
						}
						writer, _, err := transcript.OpenWriterForSession(transcriptPath, id)
						if err != nil {
							t.Fatalf("open foreign transcript: %v", err)
						}
						rec, err := writer.Record(schema.NewTurn(schema.TurnSteering, llm.User("foreign owner synced turn")), transcript.RecordOptions{Door: transcript.DoorSynced})
						if err != nil || !rec.Recorded {
							_ = writer.Close()
							t.Fatalf("foreign owner record: recorded=%v err=%v", rec.Recorded, err)
						}
						if err := writer.Close(); err != nil {
							t.Fatalf("close foreign writer: %v", err)
						}
						foreignTranscript = read(transcriptPath)
						foreignAPILog = read(schema.SessionAPILogPath(gotStateDir, id))
						if tc.mode == "unfinished" {
							if err := os.Remove(metaPath); err != nil {
								t.Fatalf("remove foreign metadata: %v", err)
							}
						} else {
							foreignMeta = read(metaPath)
						}
						if tc.mode != "live" {
							if err := foreignLogger.Close(); err != nil {
								t.Fatalf("close foreign owner: %v", err)
							}
							foreignLogger = nil
						}
						return reserveCreator(id)
					}, func() error {
						if tc.mode == "fresh" && !tc.commit && (exists(schema.SessionMetaPath(stateDir, childID)) || exists(schema.SessionTranscriptPath(stateDir, childID))) {
							t.Error("released ownership before rollback")
						}
						return closeCreator()
					}, nil
			}
			t.Cleanup(func() {
				if foreignLogger != nil {
					_ = foreignLogger.Close()
				}
			})

			err = run(context.Background(), runConfig{
				resumeWith: sourceID, prompt: "new prompt", workDir: stateDir, stateDir: stateDir,
				apiLog: tc.apiLog, noDefaultMarketplaces: true, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
			})
			if err == nil && !tc.commit {
				t.Fatal("run error = nil, want failure")
			}
			if childID == "" {
				t.Fatal("resume-with child was never reserved")
			}
			if tc.mode == "fresh" {
				if publishedBeforeReserve || publishedAfterReserve {
					t.Fatalf("child was discoverable before reservation: before=%v after=%v", publishedBeforeReserve, publishedAfterReserve)
				}
				if !foreignBlockedAfterReserve || !foreignBlockedAtRestore {
					t.Fatalf("foreign logger blocked: after reservation=%v at publication=%v; run = %v", foreignBlockedAfterReserve, foreignBlockedAtRestore, err)
				}
				if tc.commit {
					if err != nil {
						t.Fatal(err)
					}
					child, err := schema.LoadSessionMeta(stateDir, childID)
					if err != nil || child.ParentSessionID != sourceID || child.TurnCount == 0 {
						t.Fatalf("committed child: parent=%q turns=%d err=%v", child.ParentSessionID, child.TurnCount, err)
					}
					return
				}
				if !errors.Is(err, errStopAfterResumeWithRestore) {
					t.Fatalf("run error = %v, want %v", err, errStopAfterResumeWithRestore)
				}
				for _, suffix := range []string{".meta.json", ".transcript.jsonl", ".api.jsonl", ".log.jsonl"} {
					if _, err := os.Stat(filepath.Join(stateDir, "sessions", childID+suffix)); !os.IsNotExist(err) {
						t.Fatalf("failed resume-with unused child artifact %q remains: %v", suffix, err)
					}
				}
				if _, err := os.Stat(filepath.Join(stateDir, "sessions", childID)); !os.IsNotExist(err) {
					t.Fatalf("failed resume-with unused child jobs directory remains: %v", err)
				}
				if !bytes.Equal(read(sourceTranscriptPath), sourceTranscript) || !bytes.Equal(read(sourceMetaPath), sourceMetaBytes) {
					t.Fatal("source session changed with unused child rollback")
				}
				return
			}
			for _, artifact := range []struct {
				name string
				path string
				want []byte
			}{
				{name: "transcript", path: schema.SessionTranscriptPath(stateDir, childID), want: foreignTranscript},
				{name: "API log", path: schema.SessionAPILogPath(stateDir, childID), want: foreignAPILog},
			} {
				if got := read(artifact.path); !bytes.Equal(got, artifact.want) {
					t.Fatalf("foreign-owned %s = %d bytes, want %d captured bytes", artifact.name, len(got), len(artifact.want))
				}
			}
			if tc.mode == "unfinished" {
				if _, err := os.Stat(schema.SessionMetaPath(stateDir, childID)); !os.IsNotExist(err) {
					t.Fatalf("refused unfinished child gained metadata: %v", err)
				}
				return
			}
			if got := read(schema.SessionMetaPath(stateDir, childID)); !bytes.Equal(got, foreignMeta) {
				t.Fatalf("foreign-owned metadata = %d bytes, want %d captured bytes", len(got), len(foreignMeta))
			}
		})
	}
}

func TestRunFreshIdleSessionsOwnDistinctResumeTargets(t *testing.T) {
	stateDir := t.TempDir()
	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})

	oldProcessInput := runProcessInput
	ready := make(chan string, 2)
	release := make(chan struct{})
	runProcessInput = func(sess *agent.Session, _ context.Context, _ string) (string, error) {
		ready <- sess.ID()
		<-release
		return "", context.Canceled
	}
	t.Cleanup(func() { runProcessInput = oldProcessInput })

	runOne := func(workDir string) error {
		return run(context.Background(), runConfig{
			prompt:                "wait",
			model:                 "openai/gpt-test",
			workDir:               workDir,
			stateDir:              stateDir,
			stdout:                &bytes.Buffer{},
			stderr:                &bytes.Buffer{},
			noDefaultMarketplaces: true,
		})
	}
	done := make(chan error, 2)
	firstWorkDir, secondWorkDir := t.TempDir(), t.TempDir()
	go func() { done <- runOne(firstWorkDir) }()
	go func() { done <- runOne(secondWorkDir) }()

	ids := make([]string, 0, 2)
	for len(ids) < 2 {
		select {
		case id := <-ready:
			ids = append(ids, id)
		case err := <-done:
			close(release)
			t.Fatalf("run exited before exposing its fresh session: %v", err)
		}
	}
	firstID, secondID := ids[0], ids[1]
	if firstID == secondID {
		close(release)
		<-done
		<-done
		t.Fatalf("fresh sessions reused ID %q", firstID)
	}

	reservationErrors := make([]error, 0, 2)
	for _, sessionID := range []string{firstID, secondID} {
		closeResume, err := cmdutil.AttachAPILogger(llm.NewClient(), stateDir, nil, sessionID)
		if closeResume != nil {
			if closeErr := closeResume(); closeErr != nil {
				t.Errorf("close competing resume logger for %s: %v", sessionID, closeErr)
			}
		}
		reservationErrors = append(reservationErrors, err)
	}

	close(release)
	for range 2 {
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("run result = %v, want context cancellation", err)
		}
	}
	for i, err := range reservationErrors {
		if !errors.Is(err, llm.ErrAPILogTargetLocked) {
			t.Errorf("resume reservation %d error = %v, want already-running refusal", i, err)
		}
	}
}

func TestServeFreshIdleSessionOwnsResumeTarget(t *testing.T) {
	stateDir := t.TempDir()
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})

	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	deps.listen = func(context.Context, string, string) (net.Listener, error) {
		return newFreshOwnerListener(), nil
	}
	deps.register = func(*rvreg.Registration, string, rendezvous.Entry) error { return nil }

	ready := make(chan string, 1)
	newSession := deps.newSession
	deps.newSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		sess, err := newSession(client, profile, env, cfg)
		if err == nil {
			ready <- sess.ID()
		}
		return sess, err
	}
	release := make(chan struct{})
	var cancelMu sync.Mutex
	var cancel context.CancelFunc
	deps.notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		next, stop := context.WithCancel(ctx)
		cancelMu.Lock()
		cancel = stop
		cancelMu.Unlock()
		return next, stop
	}
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		<-release
		cancelMu.Lock()
		stop := cancel
		cancelMu.Unlock()
		stop()
		return http.ErrServerClosed
	}

	done := make(chan error, 1)
	workDir, runDir := t.TempDir(), t.TempDir()
	go func() {
		done <- runServeWithDeps([]string{
			"--model", "openai/gpt-test",
			"--dir", workDir,
			"--state-dir", stateDir,
			"--run-dir", runDir,
		}, deps)
	}()

	var sessionID string
	select {
	case sessionID = <-ready:
	case err := <-done:
		close(release)
		t.Fatalf("serve exited before exposing its fresh session: %v", err)
	}
	closeResume, reservationErr := cmdutil.AttachAPILogger(llm.NewClient(), stateDir, nil, sessionID)
	if closeResume != nil {
		if err := closeResume(); err != nil {
			t.Errorf("close competing resume logger: %v", err)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("serve result = %v, want clean shutdown", err)
	}
	if !errors.Is(reservationErr, llm.ErrAPILogTargetLocked) {
		t.Fatalf("resume reservation error = %v, want already-running refusal", reservationErr)
	}
}

type freshOwnerListener struct {
	closed chan struct{}
	once   sync.Once
}

func newFreshOwnerListener() *freshOwnerListener {
	return &freshOwnerListener{closed: make(chan struct{})}
}

func (l *freshOwnerListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

func (l *freshOwnerListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (*freshOwnerListener) Addr() net.Addr { return freshOwnerAddr("127.0.0.1:49132") }

type freshOwnerAddr string

func (a freshOwnerAddr) Network() string { return "tcp" }
func (a freshOwnerAddr) String() string  { return string(a) }
