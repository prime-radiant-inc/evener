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
	} else if err := identifier.ValidateClientMutationID(id); err != nil {
		// The hub holds no record of a made-up ID and could only answer that
		// an attempt of it may have arrived.
		return nil, appwire.InvalidParams("retryMessageId must be the messageId of an earlier send; pass the one its receipt named, or omit retryMessageId to send a new message")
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
	rebound := s.hub.WatchSignal()
	s.mu.Unlock()
	response, err := client.Invoke(ctx, request)
	if err != nil && ctx.Err() == nil && !messageRefused(err) && retryableSessionMutation(err) {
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
		} else if messageRefused(again) {
			// The refusal stays plain text: wrapped, it would read as the
			// send's definite outcome and hide the first attempt's uncertainty.
			return nil, fmt.Errorf("the retry of message ID %s was refused, but the first attempt may have delivered the message; ask before relying on it, or retry it later by that ID: refusal: %v; first attempt: %w", id, again, err) //nolint:errorlint // the refusal is deliberately not wrapped
		}
	}
	if err != nil {
		if messageRefused(err) {
			return nil, err
		}
		return nil, fmt.Errorf("the message may or may not have arrived; ask before relying on it, or retry it later by message ID %s to learn how it ended: %w", id, err)
	}
	if response.Message == nil {
		return nil, appwire.Unavailable("the hub returned no receipt")
	}
	return *response.Message, nil
}

// retryableSessionMutation reports whether a keyed request that failed may be
// sent again. The hub marks a failure that would only repeat as blocked.
func retryableSessionMutation(err error) bool {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return true
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.RetryDisposition != appwire.RetryDispositionBlocked
}

// messageRefused reports whether err says the hub did not accept the message,
// judged as the hub judges it: a refusal carries its not-accepted outcome.
// An error the hub left unannotated says nothing certain, and the hub records
// it as an unknown outcome, so a retry by the same message ID is answered
// from that record.
func messageRefused(err error) bool {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return false
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.MutationOutcome == appwire.MutationOutcomeNotAccepted || data.MutationOutcome == appwire.MutationOutcomeTargetDeleted
}

// definiteRefusal reports whether an error from a session start says the hub
// refused it. A lost connection and an unknown outcome do not.
func definiteRefusal(err error) bool {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return false
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.MutationOutcome == appwire.MutationOutcomeNotAccepted ||
		(wire.Code != appwire.CodeUnavailable && data.MutationOutcome != appwire.MutationOutcomeUnknown)
}
