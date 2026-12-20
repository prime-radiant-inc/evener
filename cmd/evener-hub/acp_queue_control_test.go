package hub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

func hubPromptTexts(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "prompt-texts.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var text string
		if err := json.Unmarshal([]byte(line), &text); err != nil {
			t.Fatalf("prompt text line %q: %v", line, err)
		}
		texts = append(texts, text)
	}
	return texts
}

func awaitHubPromptsThroughACP(t *testing.T, dir string, want ...string) {
	t.Helper()
	testwait.Until(t, "ACP prompts through the hub", func() bool {
		got := hubPromptTexts(t, dir)
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	})
}

func awaitACPHubIdle(ctx context.Context, t *testing.T, client *appwire.Client, ref string) appwire.Thread {
	t.Helper()
	var row appwire.Thread
	testwait.Until(t, "ACP thread idle through the hub", func() bool {
		read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
		if err != nil {
			return false
		}
		row = read.Thread
		return row.Status.Type == appwire.ThreadStatusIdle
	})
	return row
}

func TestHubACPQueueSteerAndDrainForwarding(t *testing.T) {
	stack, _, _ := bootACPMPCHubStack(t, false, "acp-wire-queue-peer")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref, owner, _, _ := startACPMPCHubThread(ctx, t, client, stack)
	awaitACPHubIdle(ctx, t, client, ref)
	base := []string{"acp-mcp-human-surfaces"}

	hold := func(key, token string) {
		t.Helper()
		if _, err := client.TurnStart(ctx, appwire.TurnStartParams{
			Ref: ref, ExpectedInstanceID: owner, ClientMutationID: key,
			Input: []appwire.InputItem{{Type: "text", Text: "hold:" + token}},
		}); err != nil {
			t.Fatalf("start held turn: %v", err)
		}
		base = append(base, "hold:"+token)
		awaitHubPromptsThroughACP(t, stack.workDir, base...)
	}
	release := func(token string, extra ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(stack.workDir, "release-"+token), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		base = append(base, extra...)
		awaitHubPromptsThroughACP(t, stack.workDir, base...)
		awaitACPHubIdle(ctx, t, client, ref)
	}
	queueState := func() appwire.QueueState {
		t.Helper()
		read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
		if err != nil {
			t.Fatalf("thread/read queue: %v", err)
		}
		return read.Thread.Evener.Queue
	}
	sendQueue := func(key, text string) {
		t.Helper()
		if _, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
			Ref: ref, ExpectedInstanceID: owner, ClientMutationID: key,
			Input: []appwire.InputItem{{Type: "text", Text: text}},
		}); err != nil {
			t.Fatalf("turn/queue through hub: %v", err)
		}
	}
	awaitQueue := func(depth int, preview ...string) appwire.QueueState {
		t.Helper()
		var queue appwire.QueueState
		testwait.Until(t, "ACP queue state through the hub", func() bool {
			queue = queueState()
			if queue.Depth != depth || len(queue.Preview) != len(preview) {
				return false
			}
			for i := range preview {
				if queue.Preview[i] != preview[i] {
					return false
				}
			}
			return true
		})
		return queue
	}

	hold("hub-hold-1", "one")
	sendQueue("hub-queue-1", "queued through hub")
	if _, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "hub-steer-1",
		Input: []appwire.InputItem{{Type: "text", Text: "steered through hub"}},
	}); err != nil {
		t.Fatalf("turn/steer through hub: %v", err)
	}
	awaitQueue(1, "queued through hub")
	release("one", "queued through hub\n\nsteered through hub")

	hold("hub-hold-2", "two")
	sendQueue("hub-queue-2", "drain one")
	sendQueue("hub-queue-3", "drain two")
	queue := awaitQueue(2, "drain one", "drain two")
	if _, err := clientRequest[appwire.TurnDrainAsSteerResponse](ctx, client, appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{
		Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "hub-drain-1", ExpectedQueueRevision: queue.Revision,
	}); err != nil {
		t.Fatalf("turn/drainAsSteer through hub: %v", err)
	}
	awaitQueue(0)
	release("two", "drain one\n\ndrain two")

	hold("hub-hold-3", "three")
	sendQueue("hub-queue-4", "promote keep")
	sendQueue("hub-queue-5", "promote now")
	queue = awaitQueue(2, "promote keep", "promote now")
	if _, err := clientRequest[appwire.TurnPromoteQueuedAsSteerResponse](ctx, client, appwire.MethodTurnPromoteQueuedAsSteer, appwire.TurnPromoteQueuedAsSteerParams{
		Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "hub-promote-1", Index: 1, ExpectedEntryID: queue.IDs[1],
	}); err != nil {
		t.Fatalf("turn/promoteQueuedAsSteer through hub: %v", err)
	}
	awaitQueue(1, "promote keep")
	release("three", "promote keep\n\npromote now")

	hold("hub-hold-4", "four")
	sendQueue("hub-queue-6", "cancel me")
	sendQueue("hub-queue-7", "keep me")
	queue = awaitQueue(2, "cancel me", "keep me")
	if _, err := client.TurnCancelQueued(ctx, appwire.TurnCancelQueuedParams{
		Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "hub-cancel-1", Index: 0, ExpectedEntryID: queue.IDs[0],
	}); err != nil {
		t.Fatalf("turn/cancelQueued through hub: %v", err)
	}
	awaitQueue(1, "keep me")
	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read provenance: %v", err)
	}
	if read.Thread.Evener.ConversationProvenance == nil || !slices.Contains(read.Thread.Evener.ConversationProvenance.RetiredInputs, "client:hub-queue-6") {
		t.Fatalf("ACP conversation provenance after cancel = %+v, want canceled queue input retired", read.Thread.Evener.ConversationProvenance)
	}
	release("four", "keep me")
}
