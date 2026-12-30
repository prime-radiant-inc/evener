package hub

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
)

// remoteMutation is one request a client's outbox delivers, addressed to the
// session h1:t1 on another machine.
type remoteMutation struct {
	method string
	params func(clientMutationID string) any
}

func remoteMutations() []remoteMutation {
	const ref, instance = "h1:t1", "inst_1"
	input := []appwire.InputItem{{Type: "text", Text: "next"}}
	return []remoteMutation{
		{appwire.MethodTurnStart, func(id string) any {
			return appwire.TurnStartParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, Input: input}
		}},
		{appwire.MethodTurnQueue, func(id string) any {
			return appwire.TurnQueueParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, Input: input}
		}},
		{appwire.MethodTurnSteer, func(id string) any {
			return appwire.TurnSteerParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, Input: input}
		}},
		{appwire.MethodTurnDrainAsSteer, func(id string) any {
			return appwire.TurnDrainAsSteerParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance}
		}},
		{appwire.MethodTurnPromoteQueuedAsSteer, func(id string) any {
			return appwire.TurnPromoteQueuedAsSteerParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, ExpectedEntryID: "q1"}
		}},
		{appwire.MethodTurnInterrupt, func(id string) any {
			return appwire.TurnInterruptParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance}
		}},
		{appwire.MethodNotesHumanSet, func(id string) any {
			return appwire.NotesHumanSetParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance, Note: "note"}
		}},
		{appwire.MethodThreadClear, func(id string) any {
			return appwire.ThreadClearParams{Ref: ref, ClientMutationID: id, ExpectedInstanceID: instance}
		}},
	}
}

// requireMutationVerdict asserts what a refused mutation tells its client: which
// mutation it was, whether it can have happened, and whether to send it again.
func requireMutationVerdict(t *testing.T, err error, id string, outcome appwire.MutationOutcome, disposition appwire.RetryDisposition) appwire.ErrorData {
	t.Helper()
	_, data := wireErrorData(t, err)
	if data.ClientMutationID != id || data.MutationOutcome != outcome || data.RetryDisposition != disposition {
		t.Fatalf("refusal data = %+v, want mutation %q outcome %q disposition %q", data, id, outcome, disposition)
	}
	return data
}

// A client keeps every delivery attempt whose fate it was not told as evidence
// that the message may have arrived. While the hub has no channel to the host,
// nothing was sent, and the refusal has to say so for each mutation.
func TestHubRPCMutationForUnattachedHostIsNotAccepted(t *testing.T) {
	source := appsource.NewRemoteHubSource("h1", nil, unusedRemoteHostClient)
	source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return nil, false })
	client := dialHubRPCInitialized(t, newWebSourceTestServer(t, source))

	for _, mutation := range remoteMutations() {
		t.Run(mutation.method, func(t *testing.T) {
			id := "cm-" + mutation.method
			err := client.Request(context.Background(), mutation.method, mutation.params(id), nil)
			data := requireMutationVerdict(t, err, id, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionAutomatic)
			if data.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
				t.Fatalf("evenerErrorInfo = %q, want %q", data.EvenerErrorInfo, appwire.ErrorSessionUnavailable)
			}
		})
	}
}

// The channel can also go while a start is under way. Before turn/start is on
// the wire that is still a refusal with nothing sent; from then on the host may
// have run the message.
func TestHubRPCTurnStartOutcomeWhenTheHostChannelGoes(t *testing.T) {
	cases := []struct {
		name    string
		lostOn  string
		outcome appwire.MutationOutcome
	}{
		{"while the hub prepares the start", appwire.MethodThreadRead, appwire.MutationOutcomeNotAccepted},
		{"after the start was sent", appwire.MethodTurnStart, appwire.MutationOutcomeUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var remote *appwire.Client
			remote, _ = newScriptedRemoteHub(t, func(method string, params json.RawMessage) any {
				if method == tc.lostOn {
					_ = remote.Close()
				}
				return scriptedRemoteThreadT1(method, params)
			})
			source := appsource.NewRemoteHubSource("h1", nil, unusedRemoteHostClient)
			source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return remote, true })
			client := dialHubRPCInitialized(t, newWebSourceTestServer(t, source))

			_, err := client.TurnStart(context.Background(), appwire.TurnStartParams{
				Ref: "h1:t1", ClientMutationID: "cm-1", ExpectedInstanceID: "inst_1",
				Input: []appwire.InputItem{{Type: "text", Text: "next"}},
			})
			requireMutationVerdict(t, err, "cm-1", tc.outcome, appwire.RetryDispositionAutomatic)
		})
	}
}
