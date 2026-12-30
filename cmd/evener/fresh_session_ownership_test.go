//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

func TestRunResumeWithFailedReservationPreservesForeignOwnedChild(t *testing.T) {
	for _, tc := range []struct{ name, mode string }{
		{name: "live foreign owner", mode: "live"},
		{name: "completed foreign writer", mode: "completed"},
		{name: "unfinished foreign transcript", mode: "unfinished"},
		{name: "reservation precedes publication", mode: "fresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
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
			stateDir := t.TempDir()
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
			runRestoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, meta schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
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
				return nil, errStopAfterResumeWithRestore
			}
			runAttachAPILogger = func(client *llm.Client, gotStateDir string, warnings io.Writer, recordAttempts bool) (func(string) error, func() error, error) {
				reserveCreator, closeCreator, err := oldAttach(client, gotStateDir, warnings, recordAttempts)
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
				}, closeCreator, nil
			}
			t.Cleanup(func() {
				if foreignLogger != nil {
					_ = foreignLogger.Close()
				}
			})

			err = run(context.Background(), runConfig{
				resumeWith: sourceID, prompt: "new prompt", workDir: stateDir, stateDir: stateDir,
				noDefaultMarketplaces: true, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
			})
			if err == nil {
				t.Fatal("run error = nil, want failure")
			}
			if childID == "" {
				t.Fatal("resume-with child was never reserved")
			}
			if tc.mode == "fresh" {
				if !errors.Is(err, errStopAfterResumeWithRestore) {
					t.Fatalf("run error = %v, want %v", err, errStopAfterResumeWithRestore)
				}
				if publishedBeforeReserve || publishedAfterReserve {
					t.Fatalf("child was discoverable before reservation: before=%v after=%v", publishedBeforeReserve, publishedAfterReserve)
				}
				if !foreignBlockedAfterReserve || !foreignBlockedAtRestore {
					t.Fatalf("foreign logger was not blocked: after reservation=%v at publication=%v", foreignBlockedAfterReserve, foreignBlockedAtRestore)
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
