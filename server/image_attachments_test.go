package server

// Wire-level tests for image attachment round-trip (kata t5j6). Each test
// exercises an appwire entry point on the daemon side and asserts that an
// InputItem with type=image arrives at the session boundary as an
// agent.ImageAttachment (which the session then translates into an llm.ContentImage
// part via buildUserInputMessage — covered by existing agent tests).

import (
	"bytes"
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// pngSig is a tiny PNG signature used as opaque image bytes.
var pngSig = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}

// TestServerAppWireTurnQueueImageItemReachesQueueHandler exercises Path 3:
// a turn/queue request that carries an InputItem of type "image" must
// deliver the bytes to the active queue handler.
func TestServerAppWireTurnQueueImageItemReachesQueueHandler(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_qimg")
	srv.SetProcessing(true) // Exercise an in-flight turn.

	var gotText string
	var gotImages []agent.ImageAttachment
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Queue: func(params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
			gotText, gotImages = inputFromItems("", params.Input)
			return appwire.TurnQueueResponse{}, nil
		},
	})

	conn := newAppWireTestConn(t, srv)
	appWireCall[appwire.TurnQueueResponse](t, conn, appwire.MethodTurnQueue, appwire.TurnQueueParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_qimg", Ref: "local:th_qimg",
		Input: []appwire.InputItem{{Type: "text", Text: "queued describe"}, {
			Type:      "image",
			MediaType: "image/png",
			Data:      pngSig,
			Name:      "q.png",
		}},
	})
	if gotText != "queued describe" {
		t.Errorf("queue text=%q, want %q", gotText, "queued describe")
	}
	if len(gotImages) != 1 {
		t.Fatalf("queue images: got %d, want 1", len(gotImages))
	}
	img := gotImages[0]
	if img.MediaType != "image/png" || !bytes.Equal(img.Data, pngSig) {
		t.Errorf("queue image mismatch: media=%q data=%x", img.MediaType, img.Data)
	}
	if img.Name != "q.png" {
		t.Errorf("queue image name=%q, want q.png", img.Name)
	}
}

// TestServerAppWireTurnDrainAsSteerThroughSessionProducesImageBearingSteer
// exercises Path 4 end-to-end: turn/queue with image items followed by
// turn/drainAsSteer must produce a steering queue entry on the actual
// agent session that carries the image bytes. We register a real
// agent.Session as the daemon's queue + drain backend so the wire path,
// the durable mutation store, and the session's input and steering queues
// all participate.
func TestServerAppWireTurnDrainAsSteerThroughSessionProducesImageBearingSteer(t *testing.T) {
	sess, script, _, _ := newScriptedSession(t)
	defer sess.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	turnDone := make(chan struct{})
	script.script(func(llm.Request) (llm.Response, error) {
		close(started)
		<-release
		return llm.Response{}, context.Canceled
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _ = sess.ProcessInput(ctx, "keep turn active", nil)
		close(turnDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("session did not enter active turn")
	}

	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetProcessing(true)
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Queue: sess.AcceptClientMutationQueue,
		Drain: sess.AcceptClientMutationDrainAsSteer,
	})
	publishSessionQueueEnvelope(srv, sess)

	conn := newAppWireTestConn(t, srv)
	queueReceipt := appWireCall[appwire.TurnQueueResponse](t, conn, appwire.MethodTurnQueue, appwire.TurnQueueParams{ClientMutationID: "queue-image", ExpectedInstanceID: sess.ID(), Ref: "local:" + sess.ID(),
		Input: []appwire.InputItem{{Type: "text", Text: "drain me"}, {
			Type:      "image",
			MediaType: "image/png",
			Data:      pngSig,
			Name:      "d.png",
		}},
	}).Receipt
	if queueReceipt.ClientMutationID != "queue-image" || queueReceipt.InstanceID != sess.ID() || len(queueReceipt.QueueEntryIDs) != 1 {
		t.Fatalf("image queue receipt: %+v", queueReceipt)
	}
	queue, _ := sess.ClientMutationProjection()
	drainReceipt := appWireCall[appwire.TurnDrainAsSteerResponse](t, conn, appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{ClientMutationID: "drain-image", ExpectedInstanceID: sess.ID(), ExpectedQueueRevision: queue.Revision,
		Ref: "local:" + sess.ID(),
	}).Receipt
	if drainReceipt.ClientMutationID != "drain-image" || drainReceipt.InstanceID != sess.ID() || len(drainReceipt.ConsumedClientMutationIDs) != 1 || drainReceipt.ConsumedClientMutationIDs[0] != "queue-image" {
		t.Fatalf("image drain receipt: %+v", drainReceipt)
	}

	// At this point the session's steering queue must hold one entry
	// whose text contains "drain me" and whose images carry our bytes.
	preview := steeringInputs(sess)
	if len(preview) != 1 {
		t.Fatalf("steering queue: got %d entries, want 1", len(preview))
	}
	var text string
	var images []appwire.InputItem
	for _, item := range preview[0] {
		switch item.Type {
		case "text":
			text += item.Text
		case "image":
			images = append(images, item)
		}
	}
	if !bytes.Contains([]byte(text), []byte("drain me")) {
		t.Errorf("steering text=%q, want to contain %q", text, "drain me")
	}
	if len(images) != 1 || images[0].MediaType != "image/png" || !bytes.Equal(images[0].Data, pngSig) {
		t.Errorf("steering image mismatch: %+v", images)
	}
	cancel()
	close(release)
	select {
	case <-turnDone:
	case <-time.After(time.Second):
		t.Fatal("active turn did not stop after cancellation")
	}
}

type blockingServerAdapter struct {
	name    string
	started chan struct{}
	done    chan error
}

func (a *blockingServerAdapter) Name() string { return a.name }
func (a *blockingServerAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	close(a.started)
	<-ctx.Done()
	err := ctx.Err()
	a.done <- err
	return llm.Response{Provider: a.name, Model: req.Model}, err
}
func (a *blockingServerAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
