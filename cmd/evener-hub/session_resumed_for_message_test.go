package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/rendezvous"
)

// The hub starts a daemon for a message, so the daemon learns which one it is:
// it takes that message behind the work it finds.
func TestTheDaemonStartedForAMessageIsToldWhichOne(t *testing.T) {
	for name, tc := range map[string]struct{ id, want string }{
		"the message": {id: "cm-woke", want: "cm-woke"},
		// No environment can carry this ID, and it must not stop the launch.
		"an ID with a NUL": {id: "cm\x00woke"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			sessionID := buildRPCParentSession(t, filepath.Join(root, "projects", "project-past-0000000000"))
			launched := make(chan hubcore.ResumeRequest, 1)
			hub := newHubRPCTestServer(t, hubcore.WebConfig{
				RunDir:      t.TempDir(),
				ResumeLocks: hubcore.NewResumeLocks(),
				Past:        newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")),
				Spawner: &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
					launched <- req
					return rendezvous.Entry{}, errors.New("the launch ends here")
				}},
			})
			defer hub.Close()

			_, err := dialHubRPCInitialized(t, hub).TurnStart(context.Background(), appwire.TurnStartParams{
				Ref:                "local:" + sessionID,
				ExpectedInstanceID: sessionID,
				ClientMutationID:   tc.id,
				Input:              []appwire.InputItem{{Type: "text", Text: "hello"}},
			})
			select {
			case req := <-launched:
				if req.ResumedForMutation != tc.want {
					t.Fatalf("the daemon was started for %q, want %q", req.ResumedForMutation, tc.want)
				}
			default:
				t.Fatalf("the message started no daemon: %v", err)
			}
		})
	}
}

func TestTheResumedDaemonFindsTheMessageInItsEnvironment(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	seen := filepath.Join(dir, "seen")
	bin := filepath.Join(dir, "fake-evener")
	writeResumeFakeEvener(t, bin, `  printf '%s' "$`+envvars.EVENERResumedForMutation.Name+`" > "`+seen+`"
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
`)
	// The hub itself can run in a session that was started for some message.
	t.Setenv(envvars.EVENERResumedForMutation.Name, "cm-older")
	spawner := HubSpawner{Cfg: DefaultConfig(), EvenerBinary: bin, RunDir: runDir}
	for _, want := range []string{"cm-woke", ""} {
		if _, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
			SessionID:          "01JRESUME",
			Resolved:           launchconfig.Resolved{Effective: launchconfig.Layer{Model: "openai/gpt-5"}},
			WorkingDir:         dir,
			ResumedForMutation: want,
		}); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		got, err := os.ReadFile(seen)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("the daemon was started for %q, want %q", got, want)
		}
	}
}
