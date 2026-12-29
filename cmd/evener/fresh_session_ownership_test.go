//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

// A competing owner can acquire a published child before the original
// reservation only when publication precedes reservation. Foreign ownership
// and its synced turn must survive rollback when that ordering is observed;
// when reservation precedes publication the foreign logger is refused and a
// failed launch rolls back its unused child.
func TestRunResumeWithFailedReservationPreservesForeignOwnedChild(t *testing.T) {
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
	runRestoreSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
		return nil, errStopAfterResumeWithRestore
	}

	stateDir := t.TempDir()
	var childID string
	var foreignTranscript []byte
	foreignAcquiredPublishedChild := false
	foreignBlockedBeforePublication := false
	var foreignLogger *llm.APILogger
	runAttachAPILogger = func(client *llm.Client, gotStateDir string, warnings io.Writer, recordAttempts bool) (func(string) error, func() error, error) {
		reserveCreator, closeCreator, err := oldAttach(client, gotStateDir, warnings, recordAttempts)
		if err != nil {
			return nil, nil, err
		}
		foreignLogger, err = llm.NewSessionAPILogger(gotStateDir)
		if err != nil {
			_ = closeCreator()
			return nil, nil, err
		}
		reserve := func(id string) error {
			childID = id
			metaPath := filepath.Join(gotStateDir, "sessions", id+".meta.json")
			if _, statErr := os.Stat(metaPath); statErr == nil {
				if err := foreignLogger.ReserveSession(id); err != nil {
					return fmt.Errorf("competing process reserve published child: %w", err)
				}
				foreignAcquiredPublishedChild = true
				transcriptPath := schema.SessionTranscriptPath(gotStateDir, id)
				writer, _, err := transcript.OpenWriterForSession(transcriptPath, id)
				if err != nil {
					return fmt.Errorf("open published child transcript: %w", err)
				}
				rec, err := writer.Record(schema.NewTurn(schema.TurnSteering, llm.User("foreign owner synced turn")), transcript.RecordOptions{Door: transcript.DoorSynced})
				if err != nil || !rec.Recorded {
					_ = writer.Close()
					return fmt.Errorf("competing process record: recorded=%v err=%w", rec.Recorded, err)
				}
				if err := writer.Close(); err != nil {
					return fmt.Errorf("close competing process writer: %w", err)
				}
				foreignTranscript, err = os.ReadFile(transcriptPath)
				if err != nil {
					return fmt.Errorf("capture foreign-owned transcript: %w", err)
				}
				return reserveCreator(id)
			} else if !os.IsNotExist(statErr) {
				return fmt.Errorf("inspect child publication: %w", statErr)
			}

			if err := reserveCreator(id); err != nil {
				return err
			}
			if err := foreignLogger.ReserveSession(id); !errors.Is(err, llm.ErrAPILogTargetLocked) {
				return fmt.Errorf("competing reserve before publication = %w, want API-log ownership refusal", err)
			}
			foreignBlockedBeforePublication = true
			return nil
		}
		return reserve, closeCreator, nil
	}
	t.Cleanup(func() {
		if foreignLogger != nil {
			_ = foreignLogger.Close()
		}
	})

	const sourceID = "02wMz5Txv1C3Hut0M8GCeC"
	seedResumableSession(t, stateDir, sourceID, sourceID)

	err := run(context.Background(), runConfig{
		resumeWith: sourceID, prompt: "new prompt", workDir: stateDir, stateDir: stateDir,
		noDefaultMarketplaces: true, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
	})
	if err == nil {
		t.Fatal("run error = nil, want restore failure")
	}
	if childID == "" {
		t.Fatal("resume-with child was never reserved")
	}
	if !foreignAcquiredPublishedChild {
		if !foreignBlockedBeforePublication {
			t.Fatal("test did not model another process acquiring the published child or being blocked before publication")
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
		return
	}
	for _, suffix := range []string{".meta.json", ".transcript.jsonl"} {
		if _, err := os.Stat(filepath.Join(stateDir, "sessions", childID+suffix)); err != nil {
			t.Fatalf("foreign-owned child artifact %q was removed: %v", suffix, err)
		}
	}
	gotTranscript, err := os.ReadFile(schema.SessionTranscriptPath(stateDir, childID))
	if err != nil {
		t.Fatalf("read foreign-owned transcript: %v", err)
	}
	if !bytes.Equal(gotTranscript, foreignTranscript) {
		t.Fatalf("foreign-owned transcript = %d bytes, want %d captured bytes", len(gotTranscript), len(foreignTranscript))
	}
}

// Reservation must own the child ID before its metadata or transcript becomes
// discoverable, so no foreign logger can acquire it and an unused child still
// rolls back after a later launch failure.
func TestRunResumeWithReservesChildBeforePublication(t *testing.T) {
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

	stateDir := t.TempDir()
	const sourceID = "02wMz5Txv1C3Hut0M8GCeC"
	seedResumableSession(t, stateDir, sourceID, sourceID)
	sourceTranscriptPath := schema.SessionTranscriptPath(stateDir, sourceID)
	sourceTranscript, err := os.ReadFile(sourceTranscriptPath)
	if err != nil {
		t.Fatalf("read source transcript: %v", err)
	}
	sourceMetaPath := schema.SessionMetaPath(stateDir, sourceID)
	sourceMeta, err := os.ReadFile(sourceMetaPath)
	if err != nil {
		t.Fatalf("read source metadata: %v", err)
	}

	var childID string
	var publishedBeforeReserve, publishedAfterReserve bool
	var foreignLogger *llm.APILogger
	var foreignBlockedAfterReserve, foreignBlockedAtRestore bool
	runAttachAPILogger = func(client *llm.Client, gotStateDir string, warnings io.Writer, recordAttempts bool) (func(string) error, func() error, error) {
		reserveCreator, closeCreator, err := oldAttach(client, gotStateDir, warnings, recordAttempts)
		if err != nil {
			return nil, nil, err
		}
		foreignLogger, err = llm.NewSessionAPILogger(gotStateDir)
		if err != nil {
			_ = closeCreator()
			return nil, nil, err
		}
		reserve := func(id string) error {
			childID = id
			metaPath := schema.SessionMetaPath(gotStateDir, id)
			transcriptPath := schema.SessionTranscriptPath(gotStateDir, id)
			exists := func(path string) (bool, error) {
				_, statErr := os.Stat(path)
				if statErr == nil {
					return true, nil
				}
				if os.IsNotExist(statErr) {
					return false, nil
				}
				return false, statErr
			}
			metaBefore, err := exists(metaPath)
			if err != nil {
				return fmt.Errorf("inspect child metadata before reservation: %w", err)
			}
			transcriptBefore, err := exists(transcriptPath)
			if err != nil {
				return fmt.Errorf("inspect child transcript before reservation: %w", err)
			}
			publishedBeforeReserve = metaBefore || transcriptBefore
			if err := reserveCreator(id); err != nil {
				return err
			}
			metaAfter, err := exists(metaPath)
			if err != nil {
				return fmt.Errorf("inspect child metadata after reservation: %w", err)
			}
			transcriptAfter, err := exists(transcriptPath)
			if err != nil {
				return fmt.Errorf("inspect child transcript after reservation: %w", err)
			}
			publishedAfterReserve = metaAfter || transcriptAfter
			if err := foreignLogger.ReserveSession(id); !errors.Is(err, llm.ErrAPILogTargetLocked) {
				return fmt.Errorf("foreign reservation after ours = %w, want API-log ownership refusal", err)
			}
			foreignBlockedAfterReserve = true
			return nil
		}
		return reserve, closeCreator, nil
	}
	t.Cleanup(func() {
		if foreignLogger != nil {
			_ = foreignLogger.Close()
		}
	})
	runRestoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, meta schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
		if meta.ID != childID {
			t.Fatalf("restore session = %q, want reserved child %q", meta.ID, childID)
		}
		if err := foreignLogger.ReserveSession(meta.ID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
			t.Fatalf("foreign reservation at publication = %v, want API-log ownership refusal", err)
		}
		foreignBlockedAtRestore = true
		return nil, errStopAfterResumeWithRestore
	}

	err = run(context.Background(), runConfig{
		resumeWith: sourceID, prompt: "new prompt", workDir: stateDir, stateDir: stateDir,
		noDefaultMarketplaces: true, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
	})
	if !errors.Is(err, errStopAfterResumeWithRestore) {
		t.Fatalf("run error = %v, want %v", err, errStopAfterResumeWithRestore)
	}
	if publishedBeforeReserve || publishedAfterReserve {
		t.Fatalf("child was discoverable before reservation: before=%v after=%v", publishedBeforeReserve, publishedAfterReserve)
	}
	if !foreignBlockedAfterReserve || !foreignBlockedAtRestore {
		t.Fatalf("foreign logger was not blocked: after reservation=%v at publication=%v", foreignBlockedAfterReserve, foreignBlockedAtRestore)
	}
	if childID == "" {
		t.Fatal("resume-with child was never reserved")
	}
	for _, suffix := range []string{".meta.json", ".transcript.jsonl", ".api.jsonl", ".log.jsonl"} {
		if _, err := os.Stat(filepath.Join(stateDir, "sessions", childID+suffix)); !os.IsNotExist(err) {
			t.Fatalf("failed resume-with unused child artifact %q remains: %v", suffix, err)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "sessions", childID)); !os.IsNotExist(err) {
		t.Fatalf("failed resume-with unused child jobs directory remains: %v", err)
	}
	gotSource, err := os.ReadFile(sourceTranscriptPath)
	if err != nil {
		t.Fatalf("source transcript removed with unused child: %v", err)
	}
	if !bytes.Equal(gotSource, sourceTranscript) {
		t.Fatalf("source transcript = %d bytes, want %d unchanged bytes", len(gotSource), len(sourceTranscript))
	}
	gotSourceMeta, err := os.ReadFile(sourceMetaPath)
	if err != nil {
		t.Fatalf("source metadata removed with unused child: %v", err)
	}
	if !bytes.Equal(gotSourceMeta, sourceMeta) {
		t.Fatalf("source metadata = %d bytes, want %d unchanged bytes", len(gotSourceMeta), len(sourceMeta))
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
