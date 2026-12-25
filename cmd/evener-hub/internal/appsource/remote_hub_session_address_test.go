package appsource

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"

	"primeradiant.com/evener/appwire"
)

// addressRecordingPeer is a peer hub that notes the session address of the one
// request it receives and then refuses it.
type addressRecordingPeer struct {
	replies chan appwire.Message
	closed  chan struct{}
	once    sync.Once
	address map[string]any
}

func (p *addressRecordingPeer) Send(_ context.Context, message appwire.Message) error {
	if message.Request == nil {
		return nil
	}
	if err := json.Unmarshal(message.Request.Params, &p.address); err != nil {
		return err
	}
	p.replies <- appwire.ErrorMessage(message.Request.ID, appwire.InvalidParams("recorded"))
	return nil
}

func (p *addressRecordingPeer) Recv(ctx context.Context) (appwire.Message, error) {
	select {
	case message := <-p.replies:
		return message, nil
	case <-p.closed:
		return appwire.Message{}, io.EOF
	case <-ctx.Done():
		return appwire.Message{}, ctx.Err()
	}
}

func (p *addressRecordingPeer) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

// A session's ref outlives Clear and its thread ID does not. The peer resolves
// a bare thread ID in preference to the ref, so an action that names only the
// ref must reach it without one, and one the caller did name must arrive as is.
func TestRemoteSessionActionsAddressTheSessionAsTheCallerDid(t *testing.T) {
	const ref = "far:before-clear"
	actions := map[string]func(context.Context, *RemoteHubSource, string) error{
		"send": func(ctx context.Context, s *RemoteHubSource, thread string) error {
			_, err := s.StartTurn(ctx, appwire.TurnStartParams{Ref: ref, ThreadID: thread, ClientMutationID: "m"})
			return err
		},
		"steer": func(ctx context.Context, s *RemoteHubSource, thread string) error {
			_, err := s.SteerTurn(ctx, appwire.TurnSteerParams{Ref: ref, ThreadID: thread, ClientMutationID: "m"})
			return err
		},
		"stop": func(ctx context.Context, s *RemoteHubSource, thread string) error {
			_, err := s.InterruptTurn(ctx, appwire.TurnInterruptParams{Ref: ref, ThreadID: thread, ClientMutationID: "m"})
			return err
		},
		"stop helper": func(ctx context.Context, s *RemoteHubSource, thread string) error {
			_, err := s.StopDelegate(ctx, appwire.DelegateStopParams{Ref: ref, ThreadID: thread})
			return err
		},
		"approve": func(ctx context.Context, s *RemoteHubSource, thread string) error {
			return s.ResolveSandboxEscalation(ctx, appwire.SandboxEscalationResolveParams{Ref: ref, ThreadID: thread})
		},
	}
	for name, act := range actions {
		for _, thread := range []string{"", "after-clear"} {
			t.Run(name+"/"+thread, func(t *testing.T) {
				peer := &addressRecordingPeer{replies: make(chan appwire.Message, 1), closed: make(chan struct{})}
				client := appwire.NewClient(peer)
				client.Start(t.Context())
				defer peer.Close()
				source := NewRemoteHubSource("far", nil, func(context.Context, string) (*appwire.Client, error) { return client, nil })

				err := act(t.Context(), source, thread)
				if _, refused := errors.AsType[appwire.WireError](err); !refused {
					t.Fatalf("the peer's refusal did not come back: %v", err)
				}
				if got := peer.address["ref"]; got != "local:before-clear" {
					t.Errorf("ref = %v", got)
				}
				if got, _ := peer.address["threadId"].(string); got != thread {
					t.Errorf("threadId = %q, want %q", got, thread)
				}
			})
		}
	}
}
