package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// commandScriptedAdapter returns the scripted provider used by the command
// selection and preparation journeys.
func commandScriptedAdapter() *agenttest.ScriptedAdapter {
	return &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
}

// newCommandSession starts a real session over root against the scripted
// command provider. The returned stop closes the session and drains events.
func newCommandSession(t *testing.T, root string, cfg SessionConfig) (*Session, *agenttest.ScriptedAdapter, func()) {
	t.Helper()
	adapter := commandScriptedAdapter()
	s := newSession(t, withAdapter(adapter), withDir(root), withProfile(newAnthropicProfile("claude-test")), withConfig(cfg))
	_, stop := captureEvents(s)
	return s, adapter, stop
}

func commandPreparationSession(t *testing.T, root, pluginDir string) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	s, adapter, stop := newCommandSession(t, root, SessionConfig{StateDir: root, PluginDirs: []string{pluginDir}})
	t.Cleanup(stop)
	return s, adapter
}

func acceptedCommandPreparation(t *testing.T, s *Session, id, original string, names ...string) queuedInput {
	t.Helper()
	input := []appwire.InputItem{{Type: "text", Text: original}}
	for _, name := range names {
		input = append(input, appwire.InputItem{Type: "command", Name: name})
	}
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: id, Input: input}); err != nil {
		t.Fatal(err)
	}
	for _, entry := range s.clientMutations.Snapshot().InputQueue {
		if entry.ClientMutationID == id {
			queued := queuedInputFromClientMutation(entry)
			queued.ClientMutationID = entry.ClientMutationID
			return queued
		}
	}
	t.Fatal("accepted input missing")
	return queuedInput{}
}

func assertCommandEffect(t *testing.T, root, file, want string) {
	t.Helper()
	actual, err := os.ReadFile(filepath.Join(root, file))
	if err != nil || string(actual) != want {
		t.Fatalf("%s effect=%q err=%v, want %q", file, actual, err, want)
	}
}

// writePluginCommandFile adds one command file to an existing plugin
// directory.
func writePluginCommandFile(t *testing.T, pluginDir, cmdName, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(pluginDir, "commands", cmdName+".md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func acceptDrainAsSteer(t *testing.T, s *Session, id string) error {
	t.Helper()
	queue, _ := s.ClientMutationProjection()
	_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: id, ExpectedQueueRevision: queue.Revision})
	return err
}

// failOnEffectSnapshotWrite runs onFail on the at-th durable snapshot rename,
// counting from one, and lets earlier writes through.
func failOnEffectSnapshotWrite(s *Session, at int, onFail func() error) {
	writes := 0
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		writes++
		if writes == at {
			return onFail()
		}
		return nil
	}
}

// restoreCommandSession reopens a session from disk and registers its cleanup.
func restoreCommandSession(t *testing.T, root, id string, adapter llm.ProviderAdapter) *Session {
	t.Helper()
	restored := restoreSkillSelectionDiskSession(t, root, id, adapter)
	t.Cleanup(restored.Close)
	return restored
}

func TestClientMutationCommandPreparationStartAndSteerRetry(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"start/environment", "start/user", "steer", "drain"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			pluginDir := writePluginCommand(t, "pkg", "probe", "PREPARED_ROUTE_318 !`printf x >> invoked`")
			s, adapter := commandPreparationSession(t, root, pluginDir)
			const original = "ORIGINAL_ROUTE_318 /pkg:probe prose"
			input := []appwire.InputItem{{Type: "text", Text: original}, {Type: "command", Name: "pkg:probe"}}
			id := "route-318"
			var err error
			switch route {
			case "start/environment", "start/user":
				_, err = s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: input})
			case "steer":
				_, err = s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: id, Input: input})
			case "drain":
				acceptedCommandPreparation(t, s, "source-318", original, "pkg:probe")
				err = acceptDrainAsSteer(t, s, id)
			}
			if err != nil {
				t.Fatal(err)
			}
			if route == "start/user" {
				if err := s.maybeAppendEnvironmentContext(); err != nil {
					t.Fatal(err)
				}
			}
			fs := attachEnvironmentFailureFS(t, s)
			failure := errors.New("zero-byte selected input transcript failure")
			fs.mu.Lock()
			fs.writeFailure = failure
			fs.mu.Unlock()
			if strings.HasPrefix(route, "start/") {
				if _, _, err := s.ProcessClientMutationStart(context.Background(), nil); !errors.Is(err, failure) {
					t.Fatalf("initial admission: %v", err)
				}
			} else if s.injectDrainedSteering() {
				t.Fatal("failed steering append reported delivery")
			}
			assertCommandEffect(t, root, "invoked", "x")
			if len(adapter.Requests()) != 0 {
				t.Fatal("failed input dispatched")
			}
			delete(s.pluginCommands, "pkg:probe")
			if strings.HasPrefix(route, "start/") {
				if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
					t.Fatalf("retry ran=%v err=%v", ran, err)
				}
			} else if _, err := s.ProcessInput(context.Background(), "CARRIER_ROUTE_318", nil); err != nil {
				t.Fatal(err)
			}
			assertCommandEffect(t, root, "invoked", "x")
			kind := schema.TurnUserInput
			if !strings.HasPrefix(route, "start/") {
				kind = schema.TurnSteering
			}
			turn := findClientMutationTurn(s, id, kind)
			if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != original || !strings.Contains(turn.Message.Text(), "PREPARED_ROUTE_318") {
				t.Fatalf("retry lost prepared body/prompt: %+v", turn)
			}
		})
	}
}

func TestClientMutationCommandPreparationPartialRetry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pluginDir := writePluginCommand(t, "pkg", "first", "FIRST_BODY_318 !`printf x >> first-invoked`")
	writePluginCommandFile(t, pluginDir, "second", "SECOND_BODY_318 !`printf x >> second-invoked`")
	s, _ := commandPreparationSession(t, root, pluginDir)
	queued := acceptedCommandPreparation(t, s, "partial-318", "PARTIAL_ORIGINAL_318", "pkg:first", "pkg:second", "pkg:first")
	ctx := withQueuedClientMutation(context.Background(), queued)
	failure := errors.New("second preparation intent cannot persist")
	failOnEffectSnapshotWrite(s, 3, func() error { return failure })
	if _, err := s.prepareSelectedCommands(ctx, queued.CommandNames); !errors.Is(err, failure) {
		t.Fatalf("partial error=%v", err)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	assertCommandEffect(t, root, "first-invoked", "x")
	if _, err := os.Stat(filepath.Join(root, "second-invoked")); !os.IsNotExist(err) {
		t.Fatalf("second executed before intent persisted: %v", err)
	}
	bodies, err := s.prepareSelectedCommands(ctx, queued.CommandNames)
	if err != nil || len(bodies) != 2 || !strings.Contains(bodies[0], "FIRST_BODY_318") || !strings.Contains(bodies[1], "SECOND_BODY_318") {
		t.Fatalf("partial retry bodies=%q err=%v", bodies, err)
	}
	assertCommandEffect(t, root, "first-invoked", "x")
	assertCommandEffect(t, root, "second-invoked", "x")
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("consume prepared input: ran=%v err=%v", ran, err)
	}
	assertCommandEffect(t, root, "first-invoked", "x")
	assertCommandEffect(t, root, "second-invoked", "x")
}

func TestClientMutationCommandPreparationUncertainTransform(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"drain/completed-first", "drain/uncertain-first", "promote"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			pluginDir := writePluginCommand(t, "pkg", "probe", "UNCERTAIN_BODY_318 !`printf x >> invoked`")
			s, adapter := commandPreparationSession(t, root, pluginDir)
			completed := queuedInput{}
			uncertain := queuedInput{}
			if route == "drain/uncertain-first" {
				uncertain = acceptedCommandPreparation(t, s, "uncertain-318", "UNCERTAIN_ORIGINAL_318", "pkg:probe", "pkg:probe")
				completed = acceptedCommandPreparation(t, s, "completed-318", "COMPLETED_ORIGINAL_318", "pkg:probe")
			} else {
				completed = acceptedCommandPreparation(t, s, "completed-318", "COMPLETED_ORIGINAL_318", "pkg:probe")
				uncertain = acceptedCommandPreparation(t, s, "uncertain-318", "UNCERTAIN_ORIGINAL_318", "pkg:probe", "pkg:probe")
			}
			if _, err := s.prepareSelectedCommands(withQueuedClientMutation(context.Background(), completed), completed.CommandNames); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("shell effects happened, completion save failed")
			failOnEffectSnapshotWrite(s, 2, func() error { return failure })
			if _, err := s.prepareSelectedCommands(withQueuedClientMutation(context.Background(), uncertain), uncertain.CommandNames); !errors.Is(err, failure) {
				t.Fatalf("uncertain completion error=%v", err)
			}
			s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
			assertCommandEffect(t, root, "invoked", "xx")
			id := "transformed-318"
			if route == "promote" {
				if _, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: id, Index: 1}); err != nil {
					t.Fatal(err)
				}
			} else if err := acceptDrainAsSteer(t, s, id); err != nil {
				t.Fatal(err)
			}
			if s.injectDrainedSteering() {
				t.Fatal("uncertain transformed input delivered")
			}
			if len(adapter.Requests()) != 0 {
				t.Fatal("uncertain input dispatched")
			}
			assertCommandEffect(t, root, "invoked", "xx")
			turn := findClientMutationTurn(s, id, schema.TurnFailure)
			if turn == nil || turn.CommandInput == nil || !strings.Contains(turn.CommandInput.OriginalText, "UNCERTAIN_ORIGINAL_318") || !slices.Contains(turn.CommandInput.Names, "pkg:probe") || turn.Error == nil || !strings.Contains(turn.Error.Message, "uncertain") {
				t.Fatalf("uncertainty/original input lost: %+v", turn)
			}
			if route != "promote" && !strings.Contains(turn.CommandInput.OriginalText, "COMPLETED_ORIGINAL_318") {
				t.Fatalf("drain discarded completed source prompt: %+v", turn.CommandInput)
			}
			if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "healthy-318", Input: []appwire.InputItem{{Type: "text", Text: "HEALTHY_ORIGINAL_318"}}}); err != nil {
				t.Fatal(err)
			}
			runServeProbes(t, s)
			if findClientMutationTurn(s, "healthy-318", schema.TurnUserInput) == nil || len(adapter.Requests()) == 0 {
				t.Fatal("uncertain input blocked healthy input")
			}
			assertCommandEffect(t, root, "invoked", "xx")
		})
	}
}

func TestClientMutationCommandPreparationInterruptedRestore(t *testing.T) {
	t.Parallel()
	for _, interruption := range []string{"between-commands", "completion-save"} {
		t.Run(interruption, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			pluginDir := writePluginCommand(t, "pkg", "first", "FIRST_RESTORE_318 !`printf x >> first-invoked`")
			writePluginCommandFile(t, pluginDir, "second", "SECOND_RESTORE_318 !`printf x >> second-invoked`")
			s, adapter := commandPreparationSession(t, root, pluginDir)
			queued := acceptedCommandPreparation(t, s, "interrupted-318", "INTERRUPTED_ORIGINAL_318", "pkg:first", "pkg:second")
			ctx, cancel := context.WithCancel(withQueuedClientMutation(context.Background(), queued))
			defer cancel()
			failure := errors.New("completion snapshot did not commit")
			failOnEffectSnapshotWrite(s, 2, func() error {
				if interruption == "between-commands" {
					cancel()
					return nil
				}
				return failure
			})
			_, err := s.prepareSelectedCommands(ctx, queued.CommandNames)
			if interruption == "between-commands" && !errors.Is(err, context.Canceled) || interruption == "completion-save" && !errors.Is(err, failure) {
				t.Fatalf("interrupted preparation: %v", err)
			}
			assertCommandEffect(t, root, "first-invoked", "x")
			if _, err := os.Stat(filepath.Join(root, "second-invoked")); !os.IsNotExist(err) {
				t.Fatalf("interrupted preparation executed second command: %v", err)
			}
			s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
			id := s.ID()
			s.Close()
			restored := restoreCommandSession(t, root, id, adapter)
			_, stop := captureEvents(restored)
			defer stop()
			if _, ran, err := restored.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
				t.Fatalf("restore consumption: ran=%v err=%v", ran, err)
			}
			assertCommandEffect(t, root, "first-invoked", "x")
			turn := findClientMutationTurn(restored, "interrupted-318", schema.TurnUserInput)
			if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != queued.Text || !slices.Equal(turn.CommandInput.Names, queued.CommandNames) {
				t.Fatalf("restored original input/selections lost: %+v", turn)
			}
			if interruption == "between-commands" {
				assertCommandEffect(t, root, "second-invoked", "x")
				if !strings.Contains(turn.Message.Text(), "FIRST_RESTORE_318") || !strings.Contains(turn.Message.Text(), "SECOND_RESTORE_318") {
					t.Fatalf("partial completed bytes missing: %+v", turn.Message)
				}
			} else {
				var failureTurn *schema.Turn
				restored.mu.Lock()
				for _, candidate := range restored.history {
					if candidate.Kind == schema.TurnFailure && candidate.Error != nil && strings.Contains(candidate.Error.Message, "uncertain") {
						failureTurn = &candidate
					}
				}
				restored.mu.Unlock()
				if failureTurn == nil || failureTurn.Error == nil || !strings.Contains(failureTurn.Error.Message, "uncertain") || len(adapter.Requests()) != 0 {
					t.Fatalf("restored uncertain result not visible or dispatched: turn=%+v requests=%d", failureTurn, len(adapter.Requests()))
				}
				if _, err := os.Stat(filepath.Join(root, "second-invoked")); !os.IsNotExist(err) {
					t.Fatalf("uncertain input continued effects: %v", err)
				}
				if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "healthy-restored-318", Input: []appwire.InputItem{{Type: "text", Text: "HEALTHY_RESTORED_318"}}}); err != nil {
					t.Fatal(err)
				}
				if _, ran, err := restored.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran || len(adapter.Requests()) == 0 {
					t.Fatalf("healthy restored input: ran=%v err=%v requests=%d", ran, err, len(adapter.Requests()))
				}
			}
		})
	}
}

func TestClientMutationCommandPreparationCanceledShell(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pluginDir := writePluginCommand(t, "pkg", "probe", "!`printf x >> invoked; printf PARTIAL_STDOUT_318; sleep 10`")
	s, adapter := commandPreparationSession(t, root, pluginDir)
	queued := acceptedCommandPreparation(t, s, "canceled-shell-318", "CANCELED_ORIGINAL_318", "pkg:probe")
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := watcher.Add(root); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(withQueuedClientMutation(context.Background(), queued), 5*time.Second)
	defer cancel()
	observed := make(chan bool, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				observed <- false
				return
			case <-watcher.Errors:
				cancel()
				observed <- false
				return
			case <-watcher.Events:
				if data, err := os.ReadFile(filepath.Join(root, "invoked")); err == nil && string(data) == "x" {
					cancel()
					observed <- true
					return
				}
			}
		}
	}()
	if _, err := s.prepareSelectedCommands(ctx, queued.CommandNames); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled expansion accepted partial output: %v", err)
	}
	if !<-observed {
		t.Fatal("shell did not reach its external effect before cancellation")
	}
	assertCommandEffect(t, root, "invoked", "x")
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("uncertain retry: ran=%v err=%v", ran, err)
	}
	assertCommandEffect(t, root, "invoked", "x")
	if len(adapter.Requests()) != 0 {
		t.Fatal("canceled shell's partial output dispatched")
	}
	turn := findClientMutationTurn(s, "canceled-shell-318", schema.TurnUserInput)
	if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != queued.Text || strings.Contains(turn.Message.Text(), "PARTIAL_STDOUT_318") {
		t.Fatalf("canceled input lost prompt or delivered partial body: %+v", turn)
	}
}

func TestClientMutationCommandPreparationAdmissionRetry(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"environment", "user"} {
		for _, retry := range []string{"queue", "restore", "promote", "drain"} {
			t.Run(boundary+"/"+retry, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				pluginDir := writePluginCommand(t, "pkg", "probe", "BODY_PINNED_318 !`printf x >> invoked; printf OUTPUT_PINNED_318`")
				s, adapter, stop := newCommandSession(t, root, SessionConfig{StateDir: root, PluginDirs: []string{pluginDir}})
				defer stop()
				const original = "ORIGINAL_RETRY_318 /pkg:probe prose"
				if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "retry-318", Input: []appwire.InputItem{{Type: "text", Text: original}, {Type: "command", Name: "pkg:probe"}, {Type: "command", Name: "pkg:probe"}}}); err != nil {
					t.Fatal(err)
				}
				if boundary == "user" {
					if err := s.maybeAppendEnvironmentContext(); err != nil {
						t.Fatal(err)
					}
				}
				fs := attachEnvironmentFailureFS(t, s)
				failure := errors.New("zero-byte " + boundary + " admission failure")
				fs.mu.Lock()
				fs.writeFailure = failure
				fs.mu.Unlock()
				if _, _, err := s.ProcessPendingUserInput(context.Background(), nil); !errors.Is(err, failure) {
					t.Fatalf("first attempt = %v, want %v", err, failure)
				}
				if invoked, err := os.ReadFile(filepath.Join(root, "invoked")); err != nil || string(invoked) != "x" || len(adapter.Requests()) != 0 {
					t.Fatalf("failed admission: invoked=%q err=%v requests=%d", invoked, err, len(adapter.Requests()))
				}
				owner := "retry-318"
				switch retry {
				case "restore":
					id := s.ID()
					stop()
					s.Close()
					s = restoreCommandSession(t, root, id, adapter)
					_, stopRestored := captureEvents(s)
					defer stopRestored()
				case "promote":
					owner = "promoted-318"
					if _, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: owner, Index: 0}); err != nil {
						t.Fatal(err)
					}
				case "drain":
					owner = "drained-318"
					if err := acceptDrainAsSteer(t, s, owner); err != nil {
						t.Fatal(err)
					}
				}
				// The accepted input owns the prepared bytes, not a fresh expansion
				// of whatever the same catalog key happens to contain on retry.
				delete(s.pluginCommands, "pkg:probe")
				if retry == "promote" || retry == "drain" {
					if _, err := s.ProcessInput(context.Background(), "CARRIER_RETRY_318", nil); err != nil {
						t.Fatal(err)
					}
				} else if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
					t.Fatalf("retry: ran=%v err=%v", ran, err)
				}
				assertCommandEffect(t, root, "invoked", "x")
				kind := schema.TurnUserInput
				if retry == "promote" || retry == "drain" {
					kind = schema.TurnSteering
				}
				turn := findClientMutationTurn(s, owner, kind)
				if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != original || strings.Count(turn.Message.Text(), "OUTPUT_PINNED_318") != 1 {
					t.Fatalf("prepared bytes/original prompt lost after retry: %+v", turn)
				}
			})
		}
	}
}

func TestClientMutationQueueEditingLocationsRestore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic"}
	s := newSkillSelectionDiskSession(t, root, adapter)
	id := s.ID()
	seen, stop := captureEvents(s)
	var params appwire.TurnQueueParams
	if err := json.Unmarshal([]byte(`{"clientMutationId":"locations-318","input":[{"type":"text","text":"/same /same /same","mentions":[{"kind":"command","name":"same","offset":0},{"kind":"skill","name":"same","offset":6}]},{"type":"command","name":"same"},{"type":"skill","name":"same"}]}`), &params); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcceptClientMutationQueue(params); err != nil {
		t.Fatal(err)
	}
	stop()
	var pushed *events.QueueChangedData
	for _, event := range *seen {
		if event.Kind == events.EventQueueChanged {
			data := event.Data.(events.QueueChangedData)
			if data.Depth == 1 {
				pushed = &data
			}
		}
	}
	if pushed == nil || !reflect.DeepEqual(pushed.Mentions, [][]appwire.InputMention{params.Input[0].Mentions}) {
		t.Fatalf("accepted queue push lost editing locations: %+v", pushed)
	}
	restored := restoreCommandSession(t, root, id, adapter)
	queue, pending := restored.ClientMutationProjection()
	for label, value := range map[string]any{"queue": queue, "acceptedInput": pending[0].Input[0]} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		var mentions any
		if err := json.Unmarshal(fields["mentions"], &mentions); err != nil {
			t.Fatalf("%s dropped authoritative mentions: %s (%v)", label, data, err)
		}
		want := `[{"kind":"command","name":"same","offset":0},{"kind":"skill","name":"same","offset":6}]`
		if label == "queue" {
			want = "[" + want + "]"
		}
		var expected any
		if err := json.Unmarshal([]byte(want), &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(mentions, expected) {
			t.Fatalf("%s mentions = %v, want %v", label, mentions, expected)
		}
	}
}

func TestClientMutationCommandSelection(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"start", "queue", "steer", "drain"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const sentinel = "BODY_318[]|[]"
			pluginDir := writePluginCommand(t, "pkg", "probe", "BODY_318[$ARGUMENTS]|[$1] !`printf x >> invoked; printf /pkg:nested`")
			writePluginCommandFile(t, pluginDir, "nested", "!`printf x >> nested-invoked`")
			writeEvenerwideCommandFile(t, root, "inert", "!`printf x >> inert-invoked` @missing [$ARGUMENTS][$1]")
			writeSkillMD(t, root, "inert", "---\nname: inert\ndescription: fixture\n---\nSKILL_318")
			s, adapter, stop := newCommandSession(t, root, SessionConfig{PluginDirs: []string{pluginDir}})
			defer stop()
			const original = "REQUEST_318 /pkg:probe tail /nested"
			input := []appwire.InputItem{{Type: "text", Text: original}, {Type: "command", Name: "pkg:probe"}, {Type: "command", Name: "pkg:probe"}, {Type: "command", Name: "inert"}, {Type: "skill", Name: "inert"}}
			var err error
			switch route {
			case "start":
				_, err = s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "command-start", Input: input})
				if err == nil {
					_, _, err = s.ProcessClientMutationStart(context.Background(), nil)
				}
			case "queue":
				_, err = s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "command-queue", Input: input})
				if err == nil {
					_, _, err = s.ProcessPendingUserInput(context.Background(), nil)
				}
			case "steer":
				_, err = s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "command-steer", Input: input})
				if err == nil {
					_, err = s.ProcessInput(context.Background(), "CARRIER_318", nil)
				}
			case "drain":
				_, err = s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "command-queue", Input: input})
				if err == nil {
					err = acceptDrainAsSteer(t, s, "command-drain")
				}
				if err == nil {
					_, err = s.ProcessInput(context.Background(), "CARRIER_318", nil)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			assertCommandEffect(t, root, "invoked", "x")
			if _, err := os.Stat(filepath.Join(root, "inert-invoked")); !os.IsNotExist(err) {
				t.Fatalf("discovered command executed: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "nested-invoked")); !os.IsNotExist(err) {
				t.Fatalf("generated output invoked another command: %v", err)
			}
			requests := adapter.Requests()
			if len(requests) != 1 {
				t.Fatalf("requests=%d", len(requests))
			}
			texts := userMessageTexts(requests[0])
			data := strings.Join(texts, "\n")
			if strings.Count(data, original) != 1 {
				t.Fatalf("original data missing or duplicated: %q", texts)
			}
			// Opaque fixture output proves empty args and body transport. It is
			// command data, not an assertion on assembled prompt instructions.
			if strings.Count(data, sentinel+" /pkg:nested") != 1 {
				t.Fatalf("empty-argument fixture output missing: %q", texts)
			}
			if envelopes := requestSkillEnvelopes(t, requests[0]); len(envelopes) != 1 || envelopes[0].Doc.Name != "inert" {
				t.Fatalf("same-spelling skill lost its intent: %+v", envelopes)
			}
		})
	}
}

func TestClientMutationCommandSelectionUnavailableThenRecovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pluginDir := writePluginCommand(t, "pkg", "probe", "BODY_RECOVERY_318[$ARGUMENTS]")
	s, adapter, stop := newCommandSession(t, root, SessionConfig{PluginDirs: []string{pluginDir}})
	defer stop()
	for index, name := range []string{"probe", "pkg:probe"} {
		id := []string{"unavailable-318", "recovered-318"}[index]
		if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: []appwire.InputItem{{Type: "command", Name: name}}}); err != nil {
			t.Fatal(err)
		}
		if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
			t.Fatalf("process: ran=%v err=%v", ran, err)
		}
		turn := findClientMutationTurn(s, id, schema.TurnUserInput)
		if turn == nil || turn.CommandInput == nil || !slices.Equal(turn.CommandInput.Names, []string{name}) || turn.SkillState != nil {
			t.Fatalf("command intent lost or disguised as skill: %+v", turn)
		}
		if len(adapter.Requests()) != index {
			t.Fatalf("unavailable exact identity dispatched or recovery failed: requests=%d", len(adapter.Requests()))
		}
	}
}

func TestClientMutationCommandSelectionQueueRestore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeEvenerwideCommandFile(t, root, "probe", "BODY_RESTORE_318[$ARGUMENTS]")
	adapter := commandScriptedAdapter()
	s := newSkillSelectionDiskSession(t, root, adapter)
	id := s.ID()
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "restore-318", Input: []appwire.InputItem{{Type: "command", Name: "probe"}}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	restored := restoreCommandSession(t, root, id, adapter)
	queue, _ := restored.ClientMutationProjection()
	if len(queue.CommandNames) != 1 || !slices.Equal(queue.CommandNames[0], []string{"probe"}) {
		t.Fatalf("restored queue intent: %+v", queue)
	}
	_, stop := captureEvents(restored)
	defer stop()
	if _, ran, err := restored.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("restored consumption: ran=%v err=%v", ran, err)
	}
	turn := findClientMutationTurn(restored, "restore-318", schema.TurnUserInput)
	if turn == nil || turn.CommandInput == nil || turn.CommandInput.OriginalText != "" || !slices.Equal(turn.CommandInput.Names, []string{"probe"}) {
		t.Fatalf("restored command intent: %+v", turn)
	}
	if !strings.Contains(turn.Message.Text(), "BODY_RESTORE_318[]") {
		t.Fatalf("restored body data missing: %+v", turn.Message)
	}
}
