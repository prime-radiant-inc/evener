package agent

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func newActivePayloadSession(t *testing.T) *Session {
	t.Helper()
	sess := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(sess.Close)
	setTestClientMutationActiveTurn(t, sess, "turn_1")
	return sess
}

func TestClientMutation_InputShapesMatchDaemonBoundary(t *testing.T) {
	t.Parallel()
	invalidInputs := []struct {
		name  string
		input []appwire.InputItem
	}{
		{"empty type", []appwire.InputItem{{Text: "legacy"}}},
		{"legacy text", []appwire.InputItem{{Type: "input_text", Text: "legacy"}}},
		{"legacy image", []appwire.InputItem{{Type: "input_image", Data: []byte("legacy")}}},
		{"unsupported", []appwire.InputItem{{Type: "audio", Data: []byte("unsupported")}}},
	}
	for _, invalid := range invalidInputs {
		t.Run(invalid.name, func(t *testing.T) {
			sess := newActivePayloadSession(t)
			calls := []struct {
				name string
				call func() error
			}{
				{"start", func() error {
					_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "start", Input: invalid.input})
					return err
				}},
				{"steer", func() error {
					_, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: invalid.input})
					return err
				}},
				{"queue", func() error {
					_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "queue", Input: invalid.input})
					return err
				}},
				{"drain", func() error {
					_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "drain", Input: invalid.input})
					return err
				}},
			}
			for _, call := range calls {
				t.Run(call.name, func(t *testing.T) {
					requireWireCode(t, call.call(), appwire.CodeInvalidParams)
				})
			}
			if snapshot := sess.clientMutations.Snapshot(); len(snapshot.Journal) != 0 {
				t.Fatalf("invalid inputs reached durable journal: %#v", snapshot.Journal)
			}
		})
	}
	// Selection-only and mixed text/image/skill input are canonical shapes the
	// daemon boundary accepts: the selections ride the durable payload, queue,
	// and pending execution unchanged, with the journal's normalized JSON
	// payload hash covering them.
	validInputs := []struct {
		name  string
		input []appwire.InputItem
	}{
		{"selection-only", []appwire.InputItem{{Type: "skill", Name: "pkg:probe"}}},
		{"mixed text image skill", []appwire.InputItem{
			{Type: "text", Text: "REQUEST_612"},
			{Type: "image", MediaType: "image/png", Data: []byte("png-bytes"), Name: "proof.png"},
			{Type: "skill", Name: "pkg:probe"},
		}},
	}
	for _, valid := range validInputs {
		t.Run(valid.name, func(t *testing.T) {
			assertAccepted := func(t *testing.T, sess *Session, mutationID string, got []appwire.InputItem) {
				t.Helper()
				if !reflect.DeepEqual(got, valid.input) {
					t.Fatalf("accepted input = %#v, want %#v", got, valid.input)
				}
				record := sess.clientMutations.Snapshot().Journal[mutationID]
				if len(record.Payload) == 0 {
					t.Fatal("accepted mutation has no journal payload")
				}
				if record.PayloadHash != sha256Hex(record.Payload) {
					t.Fatalf("journal payload hash = %q, want sha256 of the stored payload", record.PayloadHash)
				}
				var decoded struct {
					Input []appwire.InputItem `json:"input"`
				}
				if err := json.Unmarshal(record.Payload, &decoded); err != nil {
					t.Fatalf("decode journal payload: %v", err)
				}
				if !reflect.DeepEqual(decoded.Input, valid.input) {
					t.Fatalf("journal payload input = %#v, want %#v", decoded.Input, valid.input)
				}
			}
			t.Run("start", func(t *testing.T) {
				sess := newQueuePersistTestSession(t, t.TempDir())
				defer sess.Close()
				if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "start", Input: valid.input}); err != nil {
					t.Fatalf("AcceptClientMutationStart: %v", err)
				}
				assertAccepted(t, sess, "start", sess.clientMutations.Snapshot().PendingExecutions["start"].Input)
			})
			t.Run("steer", func(t *testing.T) {
				sess := newActivePayloadSession(t)
				if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: valid.input}); err != nil {
					t.Fatalf("AcceptClientMutationSteer: %v", err)
				}
				assertAccepted(t, sess, "steer", sess.clientMutations.Snapshot().PendingExecutions["steer"].Input)
			})
			t.Run("queue", func(t *testing.T) {
				sess := newActivePayloadSession(t)
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "queue", Input: valid.input}); err != nil {
					t.Fatalf("AcceptClientMutationQueue: %v", err)
				}
				snapshot := sess.clientMutations.Snapshot()
				if len(snapshot.InputQueue) != 1 {
					t.Fatalf("durable queue length = %d, want 1", len(snapshot.InputQueue))
				}
				assertAccepted(t, sess, "queue", snapshot.InputQueue[0].Input)
			})
			t.Run("drain", func(t *testing.T) {
				sess := newActivePayloadSession(t)
				if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "drain",
					ExpectedQueueRevision: 0,
					Input:                 valid.input,
				}); err != nil {
					t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
				}
				assertAccepted(t, sess, "drain", sess.clientMutations.Snapshot().PendingExecutions["drain"].Input)
			})
		})
	}
}

func TestClientMutation_SkillInputRoundTrip(t *testing.T) {
	t.Parallel()
	items := []appwire.InputItem{{Type: "text", Text: "REQUEST_612"}, {Type: "skill", Name: "pkg:probe"}}
	normalized, err := appwire.NormalizeMutationInput(items)
	if err != nil {
		t.Fatal(err)
	}
	input := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: normalized.Items})
	got := clientMutationInput(input.Text, input.Images, input.SkillNames)
	if !reflect.DeepEqual(got, items) {
		t.Fatalf("round-trip=%#v", got)
	}
}

func TestClientMutation_DrainRejectsSemanticallyEmptyExtraInputWithEmptyQueue(t *testing.T) {
	t.Parallel()
	sess := newActivePayloadSession(t)

	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "empty-drain",
		ExpectedQueueRevision: 0,
		Input:                 []appwire.InputItem{{Type: "text", Text: " \t\n "}},
	})
	assertClientMutationConflict(t, err)
	if steering := sess.SteeringQueueSnapshot(); len(steering) != 0 {
		t.Fatalf("empty drain produced steering: %#v", steering)
	}
}

func TestClientMutation_CanonicalTextAndImagePayloadsArePreserved(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{
		{Type: "text", Text: "canonical text"},
		{Type: "image", MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "proof.png", Metadata: map[string]string{"source": "test"}},
	}
	assertInput := func(t *testing.T, got []appwire.InputItem) {
		t.Helper()
		if len(got) != 2 || got[0].Type != "text" || got[0].Text != "canonical text" ||
			got[1].Type != "image" || got[1].MediaType != "image/png" || got[1].Name != "proof.png" ||
			!slices.Equal(got[1].Data, []byte{1, 2, 3}) || got[1].Metadata["source"] != "test" {
			t.Fatalf("canonical payload = %#v", got)
		}
	}

	t.Run("start", func(t *testing.T) {
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()
		if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "canonical-start", Input: input}); err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
		assertInput(t, sess.clientMutations.Snapshot().PendingExecutions["canonical-start"].Input)
	})
	t.Run("steer", func(t *testing.T) {
		sess := newActivePayloadSession(t)
		if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "canonical-steer", Input: input}); err != nil {
			t.Fatalf("AcceptClientMutationSteer: %v", err)
		}
		assertInput(t, sess.clientMutations.Snapshot().PendingExecutions["canonical-steer"].Input)
	})
	t.Run("queue", func(t *testing.T) {
		sess := newActivePayloadSession(t)
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "canonical-queue", Input: input}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
		assertInput(t, sess.clientMutations.Snapshot().InputQueue[0].Input)
	})
}

func TestNewSessionMutationSnapshotUsesSnakeCaseStorageKeys(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newQueuePersistTestSession(t, stateDir)
	defer sess.Close()

	const mutationID = "fresh-session-mutation"
	_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "persist me"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	const queuedMutationID = "fresh-session-queue"
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		Ref:              sess.ID(),
		ClientMutationID: queuedMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "queue me"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	const rejectedMutationID = "fresh-session-rejection"
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: rejectedMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. reject me"}},
	}); err == nil {
		t.Fatal("a reply behind a waiting start was accepted")
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions[mutationID]
		pending.QueueEntryIDs = []string{"queue-1"}
		snapshot.PendingExecutions[mutationID] = pending
		return nil
	}); err != nil {
		t.Fatalf("add pending queue identity: %v", err)
	}

	data, err := os.ReadFile(mutationstore.FilePath(stateDir, sess.ID()))
	if err != nil {
		t.Fatalf("read fresh session mutation snapshot: %v", err)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatalf("decode fresh session mutation snapshot: %v", err)
	}
	object := func(scope string, raw any) map[string]any {
		t.Helper()
		value, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("%s = %#v, want object", scope, raw)
		}
		return value
	}
	assertSnakeCaseStorageKeys(t, "snapshot", snapshot)
	pendingExecutions := object("pending_executions", snapshot["pending_executions"])
	pending := object("pending execution "+mutationID, pendingExecutions[mutationID])
	assertSnakeCaseStorageKeys(t, "pending execution", pending)
	journal := object("journal", snapshot["journal"])
	for mutationID, raw := range journal {
		record := object("journal record "+mutationID, raw)
		assertSnakeCaseStorageKeys(t, "journal record", record)
		if preconditions, present := record["preconditions"]; present {
			assertSnakeCaseStorageKeys(t, "journal preconditions", object("preconditions "+mutationID, preconditions))
		}
	}
	rejected := object("journal rejection "+rejectedMutationID, journal[rejectedMutationID])
	rejection := object("rejection", rejected["rejection"])
	assertSnakeCaseStorageKeys(t, "rejection", rejection)
	rejectionData := object("rejection data", rejection["data"])
	assertSnakeCaseStorageKeys(t, "rejection data", rejectionData)
	inputQueue, ok := snapshot["input_queue"].([]any)
	if !ok || len(inputQueue) != 1 {
		t.Fatalf("input_queue = %#v, want one entry", snapshot["input_queue"])
	}
	queueEntry := object("input_queue entry", inputQueue[0])
	assertSnakeCaseStorageKeys(t, "input queue entry", queueEntry)
	budgetReservations := object("budget_reservations", snapshot["budget_reservations"])
	for mutationID, raw := range budgetReservations {
		reservation := object("budget reservation "+mutationID, raw)
		assertSnakeCaseStorageKeys(t, "budget reservation", reservation)
	}
}

func assertSnakeCaseStorageKeys(t *testing.T, scope string, object map[string]any) {
	t.Helper()
	for key := range object {
		for _, char := range key {
			if char != '_' && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
				t.Errorf("%s emitted non-snake-case key %q", scope, key)
				break
			}
		}
	}
}

func TestQueuedInputFromClientMutation(t *testing.T) {
	t.Parallel()
	t.Run("text only", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			ID:    "q_1",
			Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
		}
		queued := queuedInputFromClientMutation(entry)
		if queued.ID != "q_1" {
			t.Fatalf("id = %q", queued.ID)
		}
		if queued.Text != "hello" {
			t.Fatalf("text = %q", queued.Text)
		}
		if len(queued.Images) != 0 {
			t.Fatalf("expected no images")
		}
	})
	t.Run("image only", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			Input: []appwire.InputItem{
				{Type: "image", MediaType: "image/png", Data: []byte("imgdata"), Name: "test.png"},
			},
		}
		queued := queuedInputFromClientMutation(entry)
		if len(queued.Images) != 1 {
			t.Fatalf("expected 1 image, got %d", len(queued.Images))
		}
		if queued.Images[0].MediaType != "image/png" {
			t.Fatalf("mediaType = %q", queued.Images[0].MediaType)
		}
		if string(queued.Images[0].Data) != "imgdata" {
			t.Fatalf("data = %q", string(queued.Images[0].Data))
		}
		if queued.Images[0].Name != "test.png" {
			t.Fatalf("name = %q", queued.Images[0].Name)
		}
	})
	t.Run("text and image", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			Input: []appwire.InputItem{
				{Type: "text", Text: "desc"},
				{Type: "image", MediaType: "image/jpeg", Data: []byte("jpg"), Name: "photo.jpg"},
			},
		}
		queued := queuedInputFromClientMutation(entry)
		if queued.Text != "desc" {
			t.Fatalf("text = %q", queued.Text)
		}
		if len(queued.Images) != 1 {
			t.Fatalf("expected 1 image")
		}
	})
	t.Run("empty input", func(t *testing.T) {
		queued := queuedInputFromClientMutation(mutationstore.QueueEntry{})
		if queued.Text != "" || len(queued.Images) != 0 {
			t.Fatalf("expected empty queued input")
		}
	})
	t.Run("unknown type ignored", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			Input: []appwire.InputItem{{Type: "unknown", Text: "ignored"}},
		}
		queued := queuedInputFromClientMutation(entry)
		if queued.Text != "" {
			t.Fatalf("expected empty text for unknown type")
		}
	})
	t.Run("multiple text items concatenated", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			Input: []appwire.InputItem{
				{Type: "text", Text: "hello "},
				{Type: "text", Text: "world"},
			},
		}
		queued := queuedInputFromClientMutation(entry)
		if queued.Text != "hello world" {
			t.Fatalf("text = %q, want 'hello world'", queued.Text)
		}
	})
}

func TestClientMutationInput(t *testing.T) {
	t.Parallel()
	t.Run("text only", func(t *testing.T) {
		input := clientMutationInput("hello", nil, nil)
		if len(input) != 1 {
			t.Fatalf("expected 1 item, got %d", len(input))
		}
		if input[0].Type != "text" || input[0].Text != "hello" {
			t.Fatalf("input[0] = %+v", input[0])
		}
	})
	t.Run("images only", func(t *testing.T) {
		images := []ImageAttachment{
			{MediaType: "image/png", Data: []byte("data1"), Name: "a.png"},
			{MediaType: "image/jpeg", Data: []byte("data2"), Name: "b.jpg"},
		}
		input := clientMutationInput("", images, nil)
		if len(input) != 2 {
			t.Fatalf("expected 2 items, got %d", len(input))
		}
		if input[0].Type != "image" || input[0].MediaType != "image/png" {
			t.Fatalf("input[0] = %+v", input[0])
		}
		// Verify data is copied (not shared)
		input[0].Data[0] = 'X'
		if images[0].Data[0] == 'X' {
			t.Fatalf("expected data to be copied")
		}
	})
	t.Run("empty", func(t *testing.T) {
		input := clientMutationInput("", nil, nil)
		if len(input) != 0 {
			t.Fatalf("expected 0 items, got %d", len(input))
		}
	})
	t.Run("text and images", func(t *testing.T) {
		images := []ImageAttachment{{MediaType: "image/png", Data: []byte("img"), Name: "x.png"}}
		input := clientMutationInput("hello", images, nil)
		if len(input) != 2 {
			t.Fatalf("expected 2 items, got %d", len(input))
		}
		if input[0].Type != "text" || input[1].Type != "image" {
			t.Fatalf("expected text then image")
		}
	})
}

func TestCombineClientMutationInputs(t *testing.T) {
	t.Parallel()
	t.Run("entries only", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "msg1"}}},
			{Input: []appwire.InputItem{{Type: "text", Text: "msg2"}}},
		}
		result := combineClientMutationInputs(entries, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 combined text item, got %d items", len(result))
		}
		if result[0].Type != "text" {
			t.Fatalf("type = %q", result[0].Type)
		}
		if result[0].Text != "msg1\n\nmsg2" {
			t.Fatalf("text = %q, want 'msg1\\n\\nmsg2'", result[0].Text)
		}
	})
	t.Run("extra only", func(t *testing.T) {
		extra := []appwire.InputItem{{Type: "text", Text: "extra msg"}}
		result := combineClientMutationInputs(nil, extra)
		if len(result) != 1 {
			t.Fatalf("expected 1 item, got %d", len(result))
		}
		if result[0].Text != "extra msg" {
			t.Fatalf("text = %q", result[0].Text)
		}
	})
	t.Run("entries and extra", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "queued"}}},
		}
		extra := []appwire.InputItem{{Type: "text", Text: "steered"}}
		result := combineClientMutationInputs(entries, extra)
		if len(result) != 1 {
			t.Fatalf("expected 1 combined item, got %d", len(result))
		}
		if result[0].Text != "queued\n\nsteered" {
			t.Fatalf("text = %q, want 'queued\\n\\nsteered'", result[0].Text)
		}
	})
	t.Run("with images", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{
				{Type: "text", Text: "msg"},
				{Type: "image", MediaType: "image/png", Data: []byte("img1"), Name: "a.png"},
			}},
		}
		extra := []appwire.InputItem{
			{Type: "image", MediaType: "image/jpeg", Data: []byte("img2"), Name: "b.jpg"},
		}
		result := combineClientMutationInputs(entries, extra)
		// Should have 1 text + 2 images
		if len(result) != 3 {
			t.Fatalf("expected 3 items (1 text + 2 images), got %d", len(result))
		}
		if result[0].Type != "text" {
			t.Fatalf("first item should be text")
		}
		if result[1].Type != "image" || result[2].Type != "image" {
			t.Fatalf("expected images at positions 1 and 2")
		}
	})
	t.Run("whitespace-only text skipped", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "   "}}},
			{Input: []appwire.InputItem{{Type: "text", Text: "real msg"}}},
		}
		result := combineClientMutationInputs(entries, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 item, got %d", len(result))
		}
		if result[0].Text != "real msg" {
			t.Fatalf("text = %q, want 'real msg'", result[0].Text)
		}
	})
	t.Run("empty all", func(t *testing.T) {
		result := combineClientMutationInputs(nil, nil)
		if len(result) != 0 {
			t.Fatalf("expected 0 items, got %d", len(result))
		}
	})
}
