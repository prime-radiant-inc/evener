package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// registerPeerSendTool offers delegate_send to a session that has peers but no
// native delegates.
func registerPeerSendTool(reg *tool.Registry, s *Session) error {
	return reg.Register(tool.RegisteredTool{
		Definition: tool.DefPeerSend(),
		Limit:      schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return s.sendToPeer(ctx, args)
		},
	})
}

// addressesPeer reports whether a delegate_send target names another session or
// the caller's project. A delegate ID never parses as a session ref.
func (s *Session) addressesPeer(target string) bool {
	_, err := appwire.ParseRef(target)
	return (target == tool.ProjectRecipient || err == nil) && s.peerMessagingEnabled()
}

func (s *Session) sendToPeer(ctx context.Context, args map[string]any) (any, error) {
	if n, ok := tool.IntArg(args, "max_wait_ms"); ok && n != 0 {
		return nil, appwire.InvalidParams("another session's reply arrives as its own notification; omit max_wait_ms")
	}
	// A retry keeps the message ID of the send it repeats, so the hub answers
	// from its record; with no text of its own, the recorded text is sent.
	id := tool.StringArg(args, "retryMessageId")
	if id == "" {
		var err error
		if id, err = identifier.NewClientMutationID(); err != nil {
			return nil, err
		}
	}
	message := &appwire.SessionMessageRequest{
		ClientMutationID: id, Text: tool.StringArg(args, "content"), Provenance: s.activeCausalProvenance(),
	}
	if target := tool.StringArg(args, "to"); target == tool.ProjectRecipient {
		// The hub names the project from the session's own connection, so the
		// request carries no ref.
		message.ToProject = true
	} else {
		message.Ref = target
	}
	request := appwire.SessionOperationRequest{Message: message}
	client := s.waitForHubClient(ctx, hubClientBindingWait)
	if client == nil {
		return nil, appwire.Unavailable("the hub is not connected to this session")
	}
	s.mu.Lock()
	rebound := s.hubWatchSignal
	s.mu.Unlock()
	response, err := client.Invoke(ctx, request)
	if err != nil && ctx.Err() == nil && retryableSessionMutation(err) {
		// The hub may have delivered the message before its answer was lost. The
		// receiver drops a second copy with the same ID.
		timer := time.NewTimer(hubClientBindingWait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-rebound:
		case <-timer.C:
		}
		// Only a receipt settles the first attempt. A refusal describes the
		// receiver now, not when the first copy reached it, so the first
		// attempt's outcome stays unresolved beside it.
		if retried, again := client.Invoke(ctx, request); again == nil {
			response, err = retried, nil
		} else if definiteRefusal(again) {
			// The refusal stays plain text: wrapped, it would read as the
			// send's definite outcome and hide the first attempt's uncertainty.
			return nil, fmt.Errorf("the retry was refused, but the first attempt may have delivered the message; ask before relying on it: refusal: %v; first attempt: %w", again, err) //nolint:errorlint // the refusal is deliberately not wrapped
		}
	}
	if err != nil {
		if definiteRefusal(err) {
			return nil, err
		}
		return nil, fmt.Errorf("the message may or may not have arrived; ask before relying on it: %w", err)
	}
	if response.Message == nil {
		return nil, appwire.Unavailable("the hub returned no receipt")
	}
	return *response.Message, nil
}

// retryableSessionMutation reports whether a keyed request may be retried.
// The hub marks a failure that would only repeat as blocked.
func retryableSessionMutation(err error) bool {
	if definiteRefusal(err) {
		return false
	}
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return true
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.RetryDisposition != appwire.RetryDispositionBlocked
}

// definiteRefusal reports whether err says the message was not accepted. A lost
// connection and an unknown outcome do not.
func definiteRefusal(err error) bool {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return false
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.MutationOutcome == appwire.MutationOutcomeNotAccepted ||
		(wire.Code != appwire.CodeUnavailable && data.MutationOutcome != appwire.MutationOutcomeUnknown)
}
