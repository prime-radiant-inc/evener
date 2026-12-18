package acpclient

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpprofile"
)

var (
	liveProfile = flag.String("acp-profile", "", "installed ACP profile ID to qualify")
	livePrompt  = flag.Bool("acp-prompt", false, "use the profile's normal environment and send one potentially billable prompt")
	expectAuth  = flag.Bool("acp-expect-auth", false, "expect a sign-in requirement instead of a new session in an empty home")
)

// TestLiveProfile uses the operator's registry. Unless a prompt is explicitly
// requested, only the executable search path crosses into the temporary home.
func TestLiveProfile(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" || *liveProfile == "" {
		t.Skip("set EVENER_LIVE_TESTS=1 and select one installed profile with -acp-profile")
	}
	if *livePrompt && *expectAuth {
		t.Fatal("choose either -acp-prompt or -acp-expect-auth")
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	p, err := acpprofile.Lookup(root, *liveProfile)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(p.Command, p.Args...)
	cmd.Dir = t.TempDir()
	environment := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir()}
	if *livePrompt {
		environment = os.Environ()
	}
	cmd.Env = p.Environment(environment)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	var observed liveText
	s, err := Open(ctx, cmd, cmd.Dir, "", nil, &observed, nil)
	if *expectAuth && errors.Is(err, ErrAuthenticationRequired) {
		t.Logf("%s: harness required authentication; no session created", p.ID)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if *expectAuth {
		t.Fatal("expected authentication requirement but a session opened")
	}
	if s.ID() == "" {
		t.Fatal("no ACP session ID")
	}
	t.Logf("%s: initialized ACP v1 and created a session", p.ID)
	if *livePrompt {
		observed.received.Store(false)
		reason, err := s.Prompt(ctx, "Reply with one word. Do not use tools.")
		if err != nil || reason != acp.StopReasonEndTurn || !observed.received.Load() {
			t.Fatalf("text prompt: stop=%q text=%t err=%v", reason, observed.received.Load(), err)
		}
		t.Logf("%s: received assistant text and end_turn", p.ID)
	}
}

type liveText struct{ received atomic.Bool }

func (o *liveText) Update(_ context.Context, n acp.SessionNotification) error {
	if c := n.Update.AgentMessageChunk; c != nil && c.Content.Text != nil && c.Content.Text.Text != "" {
		o.received.Store(true)
	}
	return nil
}

func (*liveText) Permission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
}
