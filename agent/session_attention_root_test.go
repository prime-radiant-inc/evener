package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestRootDelegateAttention_DurableAppendWaitsForSourceSettlementBeforeWake(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	wakes := make(chan struct{}, 1)
	root.SetNotifyFunc(func() { wakes <- struct{}{} })

	const attentionID = "delegate:dlg_wake/delivery/1"
	if appended, err := root.appendDelegateNotificationDurably(attentionID, `<delegate-notification delegate_id="dlg_wake">done</delegate-notification>`); err != nil || !appended {
		t.Fatalf("append root attention = appended:%t err:%v", appended, err)
	}
	select {
	case <-wakes:
		t.Fatal("durable root attention woke before its source settled")
	default:
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm settled root attention: %v", err)
	}
	select {
	case <-wakes:
	default:
		t.Fatal("settled root attention emitted no autonomous wake")
	}
	if !root.sessionWorkPending() {
		t.Fatal("durable root attention is absent from root work-pending state")
	}
}

func TestRootDelegateAttention_SuccessfulNotificationConsumesExactIDs(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_consume/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_consume">complete</delegate-notification>`
	)
	requestSawAttention := false
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(func(req llm.Request) llm.Response {
			requestSawAttention = requestContainsText(req, content)
			return agenttest.ToolCallResponse(communicateCall("root-attention-consumed", "completion received"))
		}),
	)
	if _, err := root.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatalf("append root attention: %v", err)
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm root attention: %v", err)
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("process root attention: %v", err)
	}
	if !requestSawAttention {
		t.Fatal("root notification turn did not deliver durable attention to the model")
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := fold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("root attention disposition = %q, want consumed", got)
	}
	if pending := fold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("root attention remains pending after successful turn: %#v", pending)
	}
}

// A delivery appended and armed while a root turn is already running is
// presented to the model by that turn's later rounds. Resolving only the IDs
// snapshotted at turn begin leaves it pending, and the wake it armed then runs
// a whole notification turn whose request carries nothing new — the model
// answers an already-answered context and the user sees the closing message
// twice. The turn that already presented the item must consume it at finish.
func TestRootDelegateAttention_MidTurnArmedAttentionConsumedWithoutRedundantWake(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const (
		firstID       = "delegate:dlg_midturn/delivery/1"
		firstContent  = `<delegate-notification delegate_id="dlg_midturn">first</delegate-notification>`
		secondID      = "delegate:dlg_midturn/delivery/2"
		secondContent = `<delegate-notification delegate_id="dlg_midturn">second lands mid-turn</delegate-notification>`
	)
	var root *Session
	var (
		calls            int
		roundTwoSawBoth  bool
		midTurnAppendErr error
		midTurnArmErr    error
	)
	root = newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(
			func(llm.Request) llm.Response {
				calls++
				// A second delivery lands while this turn is in flight — the
				// delegate-notification path appends and arms it against the
				// running turn, and the next round's request already carries it.
				if midTurnAppendErr == nil {
					var appended bool
					appended, midTurnAppendErr = root.appendDelegateNotificationDurably(secondID, secondContent)
					if midTurnAppendErr == nil && !appended {
						midTurnAppendErr = errors.New("mid-turn attention append was a no-op")
					}
				}
				if midTurnAppendErr == nil {
					midTurnArmErr = root.armDelegateAttention(secondID)
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "round-one", Name: "task_list", Arguments: json.RawMessage(`{}`), Type: "function"})
			},
			func(req llm.Request) llm.Response {
				calls++
				roundTwoSawBoth = requestContainsText(req, firstContent) && requestContainsText(req, secondContent)
				return agenttest.ToolCallResponse(communicateCall("mid-turn-complete", "both deliveries handled"))
			},
		),
	)
	if _, err := root.appendDelegateNotificationDurably(firstID, firstContent); err != nil {
		t.Fatalf("append first root attention: %v", err)
	}
	if err := root.armDelegateAttention(firstID); err != nil {
		t.Fatalf("arm first root attention: %v", err)
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("process root attention: %v", err)
	}
	if midTurnAppendErr != nil {
		t.Fatalf("mid-turn append: %v", midTurnAppendErr)
	}
	if midTurnArmErr != nil {
		t.Fatalf("mid-turn arm: %v", midTurnArmErr)
	}
	if !roundTwoSawBoth {
		t.Fatal("the in-flight turn's later round did not present both deliveries to the model")
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	for _, id := range []string{firstID, secondID} {
		if got := fold.Resolutions[id]; got != attentionfold.Consumed {
			t.Fatalf("attention %q disposition = %q, want consumed", id, got)
		}
	}
	if pending := fold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("mid-turn-covered attention remains pending after the turn that saw it: %#v", pending)
	}
	if root.hasPendingRootDelegateAttention() {
		t.Fatal("covered attention still arms a wake: a redundant notification turn would re-ask the model with nothing new")
	}
	if calls != 2 {
		t.Fatalf("provider calls = %d, want exactly the in-flight turn's two rounds", calls)
	}
}

// The mirror boundary: a delivery appended after the turn's final request was
// built is durable and resident in history, but no model call this turn
// presented it. Finishing the turn must NOT consume it — its armed wake fires
// and a real notification turn presents it before resolution.
func TestRootDelegateAttention_PostBuildArmedAttentionStaysPendingForWake(t *testing.T) {
	stateDir := t.TempDir()
	const (
		firstID      = "delegate:dlg_unseen/delivery/1"
		firstContent = `<delegate-notification delegate_id="dlg_unseen">first</delegate-notification>`
		lateID       = "delegate:dlg_unseen/delivery/2"
		lateContent  = `<delegate-notification delegate_id="dlg_unseen">late lands after the final request was built</delegate-notification>`
	)
	var root *Session
	var (
		calls         int
		wakeSawLate   bool
		lateAppendErr error
		lateArmErr    error
	)
	root = newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(
			func(llm.Request) llm.Response {
				calls++
				// Lands DURING the turn's final model call: the steering turn is
				// durable and retained in history, but no request this turn
				// presented it to the model.
				if lateAppendErr == nil {
					_, lateAppendErr = root.appendDelegateNotificationDurably(lateID, lateContent)
				}
				if lateAppendErr == nil {
					lateArmErr = root.armDelegateAttention(lateID)
				}
				return agenttest.ToolCallResponse(communicateCall("unseen-turn-complete", "first handled"))
			},
			func(req llm.Request) llm.Response {
				calls++
				wakeSawLate = requestContainsText(req, lateContent)
				return agenttest.ToolCallResponse(communicateCall("unseen-wake-complete", "late handled"))
			},
		),
	)
	if _, err := root.appendDelegateNotificationDurably(firstID, firstContent); err != nil {
		t.Fatalf("append first root attention: %v", err)
	}
	if err := root.armDelegateAttention(firstID); err != nil {
		t.Fatalf("arm first root attention: %v", err)
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("process first root attention turn: %v", err)
	}
	if lateAppendErr != nil {
		t.Fatalf("late append: %v", lateAppendErr)
	}
	if lateArmErr != nil {
		t.Fatalf("late arm: %v", lateArmErr)
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := fold.Resolutions[firstID]; got != attentionfold.Consumed {
		t.Fatalf("first attention disposition = %q, want consumed", got)
	}
	if pending := fold.PendingIDs(); !reflect.DeepEqual(pending, []string{lateID}) {
		t.Fatalf("pending after the turn that never saw the late delivery = %#v, want exactly that delivery", pending)
	}
	if !root.hasPendingRootDelegateAttention() {
		t.Fatal("unseen attention lost its wake: its content would never reach the model")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("process wake turn for the late delivery: %v", err)
	}
	if !wakeSawLate {
		t.Fatal("the wake turn did not present the late delivery to the model before consuming it")
	}
	fold, err = attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold after wake: %v", err)
	}
	if pending := fold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("late delivery remains pending after its wake turn: %#v", pending)
	}
}

// A notification wake accepted on pending steering (or a job notification)
// begins with an EMPTY attention snapshot. A delivery armed while that turn
// runs is presented by the turn's later rounds exactly like the notification
// case, so the turn must consume it at finish; a guard that skips finish when
// the snapshot is empty leaves it for a redundant wake with nothing new to say.
func TestRootDelegateAttention_EmptySnapshotNotificationTurnConsumesCoveredDelivery(t *testing.T) {
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_emptysnap/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_emptysnap">lands during a steering wake</delegate-notification>`
	)
	var root *Session
	var (
		calls       int
		roundTwoSaw bool
		appendErr   error
		armErr      error
	)
	root = newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(
			func(llm.Request) llm.Response {
				calls++
				if appendErr == nil {
					_, appendErr = root.appendDelegateNotificationDurably(attentionID, content)
				}
				if appendErr == nil {
					armErr = root.armDelegateAttention(attentionID)
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "round-one", Name: "task_list", Arguments: json.RawMessage(`{}`), Type: "function"})
			},
			func(req llm.Request) llm.Response {
				calls++
				roundTwoSaw = requestContainsText(req, content)
				return agenttest.ToolCallResponse(communicateCall("empty-snap-complete", "steering and delivery handled"))
			},
		),
	)
	// A pending steering item is what accepts this notification turn; no root
	// attention is armed, so the begin snapshot is empty.
	root.steerKind("unrelated steering wake", events.SteeringKindNotification)
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("process steering-wake notification turn: %v", err)
	}
	if appendErr != nil {
		t.Fatalf("mid-turn append: %v", appendErr)
	}
	if armErr != nil {
		t.Fatalf("mid-turn arm: %v", armErr)
	}
	if calls != 2 {
		t.Fatalf("provider calls = %d, want the accepted turn's two rounds", calls)
	}
	if !roundTwoSaw {
		t.Fatal("the accepted turn's later round did not present the mid-turn delivery")
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := fold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("attention disposition = %q, want consumed by the covering turn", got)
	}
	if root.hasPendingRootDelegateAttention() {
		t.Fatal("covered attention still arms a wake after the turn that presented it")
	}
}

// A user turn that incorporates a mid-turn delivery consumes it at finish,
// exactly like a notification turn: the delivery's content rode the turn's
// later requests, and its armed wake would carry nothing new.
func TestRootDelegateAttention_UserTurnConsumesCoveredMidTurnDelivery(t *testing.T) {
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_userturn/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_userturn">lands during a user turn</delegate-notification>`
	)
	var root *Session
	var (
		roundTwoSaw bool
		thirdRan    bool
		appendErr   error
		armErr      error
	)
	root = newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(
			func(llm.Request) llm.Response {
				if appendErr == nil {
					_, appendErr = root.appendDelegateNotificationDurably(attentionID, content)
				}
				if appendErr == nil {
					armErr = root.armDelegateAttention(attentionID)
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "round-one", Name: "task_list", Arguments: json.RawMessage(`{}`), Type: "function"})
			},
			func(req llm.Request) llm.Response {
				roundTwoSaw = requestContainsText(req, content)
				return agenttest.ToolCallResponse(communicateCall("user-turn-complete", "question answered and delivery handled"))
			},
			// A third call would be the drain selector's backstop notification
			// turn — the failure mode this test exists to rule out.
			func(llm.Request) llm.Response {
				thirdRan = true
				return agenttest.ToolCallResponse(communicateCall("backstop-complete", "should not run"))
			},
		),
	)
	if _, err := root.ProcessInput(context.Background(), "status update please", nil); err != nil {
		t.Fatalf("process user turn: %v", err)
	}
	if appendErr != nil {
		t.Fatalf("mid-turn append: %v", appendErr)
	}
	if armErr != nil {
		t.Fatalf("mid-turn arm: %v", armErr)
	}
	if !roundTwoSaw {
		t.Fatal("the user turn's later round did not present the mid-turn delivery")
	}
	// The user turn must have consumed the delivery itself. Without this
	// guard, a regression that skips coverage consumption would still pass:
	// the turn-tail drain selector sees the delivery pending and runs a
	// backstop notification turn that consumes it.
	if thirdRan {
		t.Fatal("a third model turn ran: the drain selector's backstop consumed the delivery, not the user turn")
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := fold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("attention disposition = %q, want consumed by the covering user turn", got)
	}
	if root.hasPendingRootDelegateAttention() {
		t.Fatal("covered attention still arms a wake after the user turn that presented it")
	}
}

// A user turn that presents attention armed before the turn began consumes it
// at finish (#4247), the way a delegate does: the model has seen the message
// that would have woken it, so a notification turn would carry nothing new.
func TestRootDelegateAttention_UserTurnConsumesAttentionArmedBeforeTurn(t *testing.T) {
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_preturn/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_preturn">landed before the user turn</delegate-notification>`
	)
	var (
		root     *Session
		requests int
		sawIt    bool
	)
	root = newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(
			func(req llm.Request) llm.Response {
				requests++
				sawIt = requestContainsText(req, content)
				return agenttest.ToolCallResponse(communicateCall("user-turn-complete", "answered"))
			},
			// A second request would be the notification turn #4247 removes.
			func(llm.Request) llm.Response {
				requests++
				return agenttest.ToolCallResponse(communicateCall("notification-turn", "should not run"))
			},
		),
	)
	if _, err := root.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatalf("append pre-turn attention: %v", err)
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm pre-turn attention: %v", err)
	}
	if _, err := root.ProcessInput(context.Background(), "status update please", nil); err != nil {
		t.Fatalf("process user turn: %v", err)
	}
	if !sawIt {
		t.Fatal("the user turn's request did not present the pre-armed delivery")
	}
	if requests != 1 {
		t.Fatalf("provider requests = %d, want 1: the pre-armed delivery earned a notification turn", requests)
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := fold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("attention disposition = %q, want consumed by the user turn", got)
	}
	if root.hasPendingRootDelegateAttention() {
		t.Fatal("the pre-armed delivery still holds a wake after the turn that presented it")
	}
}

// Attention armed before the turn that no settled request of the turn
// presents (its transcript entry lands after the request was built) keeps its
// notification turn.
func TestRootDelegateAttention_PreArmedAttentionNotPresentedKeepsItsNotificationTurn(t *testing.T) {
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_unseen/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_unseen">appended after the turn's only request</delegate-notification>`
	)
	var (
		root            *Session
		requests        int
		notificationSaw bool
		appendErr       error
	)
	root = newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(
			func(llm.Request) llm.Response {
				requests++
				_, appendErr = root.appendDelegateNotificationDurably(attentionID, content)
				return agenttest.ToolCallResponse(communicateCall("user-turn-complete", "answered"))
			},
			func(req llm.Request) llm.Response {
				requests++
				notificationSaw = requestContainsText(req, content)
				return agenttest.ToolCallResponse(communicateCall("notification-turn", "handled"))
			},
		),
	)
	// Armed in the wake set before the turn; its durable entry does not exist
	// yet, so no request of the user turn can present it.
	root.armRootDelegateAttentions([]string{attentionID})
	if _, err := root.ProcessInput(context.Background(), "status update please", nil); err != nil {
		t.Fatalf("process user turn: %v", err)
	}
	if appendErr != nil {
		t.Fatalf("append: %v", appendErr)
	}
	if requests != 2 {
		t.Fatalf("provider requests = %d, want 2: the unpresented item keeps its notification turn", requests)
	}
	if !notificationSaw {
		t.Fatal("the notification turn did not present the item")
	}
	if root.hasPendingRootDelegateAttention() {
		t.Fatal("the notification turn left the item pending")
	}
}

// Coverage credits every presented delivery, whether armed before the turn
// began or during it (#4247): the model has seen the message that would have
// woken it, wherever the steering turn sits in history and whether or not its
// arm has landed yet.
func TestRootDelegateAttention_CoverageIncludesAttentionArmedBeforeTurnBegin(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const (
		preTurnID  = "delegate:dlg_boundary/delivery/1"
		midTurnID  = "delegate:dlg_boundary/delivery/2"
		unarmedID  = "delegate:dlg_boundary/delivery/3"
		preContent = `<delegate-notification delegate_id="dlg_boundary">armed before the turn</delegate-notification>`
		midContent = `<delegate-notification delegate_id="dlg_boundary">armed mid-turn</delegate-notification>`
	)
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	if _, err := root.appendDelegateNotificationDurably(preTurnID, preContent); err != nil {
		t.Fatalf("append pre-turn attention: %v", err)
	}
	if err := root.armDelegateAttention(preTurnID); err != nil {
		t.Fatalf("arm pre-turn attention: %v", err)
	}
	// Turn start.
	root.resetAttentionCoverage()
	if _, err := root.appendDelegateNotificationDurably(midTurnID, midContent); err != nil {
		t.Fatalf("append mid-turn attention: %v", err)
	}
	if err := root.armDelegateAttention(midTurnID); err != nil {
		t.Fatalf("arm mid-turn attention: %v", err)
	}
	// Appended but deliberately NOT armed: the arm can lag the append past the
	// mark, and coverage must not depend on it.
	if _, err := root.appendDelegateNotificationDurably(unarmedID, midContent); err != nil {
		t.Fatalf("append unarmed attention: %v", err)
	}
	steeringFor := func(id, text string) schema.Turn {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
		turn.AttentionID = id
		return turn
	}
	// All three steering turns sit anywhere in the presented history; position
	// is not the boundary.
	historyTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("earlier context")),
		steeringFor(preTurnID, preContent),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("earlier answer")),
		steeringFor(midTurnID, midContent),
		steeringFor(unarmedID, midContent),
	}
	root.stagePresentedAttentionCoverage(context.Background(), historyTurns, nil)
	// Staging is candidacy, not credit: only a settled round promotes, so the
	// staged candidates are observable through what that round credits.
	root.promoteStagedAttentionCoverage(llm.Request{})
	covered := rootCoveredAttention(root)
	if len(covered) != 3 {
		t.Fatalf("settled round covered %v, want exactly the three presented attention items", covered)
	}
	for _, id := range []string{preTurnID, midTurnID, unarmedID} {
		if !slices.Contains(covered, id) {
			t.Fatalf("presented attention %q was not marked covered", id)
		}
	}
}

// rootWithMidTurnAttention returns a root whose turn has begun and one
// attention item armed after that, plus a presented history carrying it.
func rootWithMidTurnAttention(t *testing.T, attentionID, content string) (*Session, []schema.Turn) {
	t.Helper()
	stateDir := t.TempDir()
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	root.resetAttentionCoverage()
	if _, err := root.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm attention: %v", err)
	}
	steering := schema.NewTurn(schema.TurnSteering, llm.User(content))
	steering.AttentionID = attentionID
	return root, []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("context")),
		steering,
	}
}

func rootCoveredAttention(root *Session) []string {
	root.attentionMu.Lock()
	defer root.attentionMu.Unlock()
	return root.attentionCov.CoveredIDs()
}

// A responses-continuation delta request carries only new items; older
// steering turns live in server-side state this session cannot verify, so a
// round that settles as a delta credits nothing. The items keep their wake
// for a full-history turn.
func TestRootDelegateAttention_SettledDeltaCreditsNothing(t *testing.T) {
	t.Parallel()
	const attentionID = "delegate:dlg_delta/delivery/1"
	root, historyTurns := rootWithMidTurnAttention(t, attentionID,
		`<delegate-notification delegate_id="dlg_delta">delta skip</delegate-notification>`)
	delta := llm.Request{HistoryMode: llm.HistoryModeResponsesDelta}

	root.stagePresentedAttentionCoverage(context.Background(), historyTurns, nil)
	root.promoteStagedAttentionCoverage(delta)
	if covered := rootCoveredAttention(root); len(covered) != 0 {
		t.Fatalf("settled delta credited coverage: %v, want nothing", covered)
	}

	// The full-history round that follows credits normally.
	full := llm.Request{HistoryMode: llm.HistoryModeFullHistory}
	root.stagePresentedAttentionCoverage(context.Background(), historyTurns, nil)
	root.promoteStagedAttentionCoverage(full)
	if !slices.Contains(rootCoveredAttention(root), attentionID) {
		t.Fatal("settled full-history request did not credit the presented attention")
	}
}

// A full-history attempt that failed leaves no candidate behind for the
// round's retry: when the retry settles as a delta, which carried only new
// items, nothing is credited.
func TestRootDelegateAttention_FailedFullAttemptLeavesNothingForASettledDelta(t *testing.T) {
	t.Parallel()
	root, historyTurns := rootWithMidTurnAttention(t, "delegate:dlg_retry/delivery/1",
		`<delegate-notification delegate_id="dlg_retry">retried as a delta</delegate-notification>`)

	// The full-history attempt stages, then fails: no promotion.
	root.stagePresentedAttentionCoverage(context.Background(), historyTurns, nil)
	// The retry builds and settles as a delta.
	delta := llm.Request{HistoryMode: llm.HistoryModeResponsesDelta}
	root.stagePresentedAttentionCoverage(context.Background(), historyTurns, nil)
	root.promoteStagedAttentionCoverage(delta)
	if covered := rootCoveredAttention(root); len(covered) != 0 {
		t.Fatalf("a delta retry credited the failed attempt's candidates: %v, want nothing", covered)
	}
}

// A delta request whose call falls back to a full-history request settles as
// that request, which carried every turn the round presents, so the round
// credits them.
func TestRootDelegateAttention_FullHistoryFallbackCreditsWhatItCarried(t *testing.T) {
	t.Parallel()
	const attentionID = "delegate:dlg_fallback/delivery/1"
	root, historyTurns := rootWithMidTurnAttention(t, attentionID,
		`<delegate-notification delegate_id="dlg_fallback">carried by the fallback</delegate-notification>`)

	root.stagePresentedAttentionCoverage(context.Background(), historyTurns, nil)
	root.promoteStagedAttentionCoverage(llm.Request{HistoryMode: llm.HistoryModeFullHistoryFallback})
	if !slices.Contains(rootCoveredAttention(root), attentionID) {
		t.Fatal("the settled full-history fallback did not credit the attention it carried")
	}
}

// Coverage is credit for presentation in a SETTLED call, not for being in a
// built request. A round whose call fails — after which a retry's compaction
// may fold the steering turn away — must leave the item unconsumed: staged
// but never promoted, so finish skips it and its wake survives.
func TestRootDelegateAttention_CoverageCreditsOnlySettledRounds(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_settled/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_settled">must be settled to count</delegate-notification>`
	)
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	root.resetAttentionCoverage()
	if _, err := root.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm attention: %v", err)
	}
	steering := schema.NewTurn(schema.TurnSteering, llm.User(content))
	steering.AttentionID = attentionID
	historyTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("context")),
		steering,
	}

	// The request build stages the item; the round's call then FAILS (a
	// content-filter retry whose compaction folds the steering turn away is
	// the production shape). No promotion happens, and finish must not
	// consume: the model never saw it in a settled call.
	root.stagePresentedAttentionCoverage(context.Background(), historyTurns, nil)
	if covered := rootCoveredAttention(root); len(covered) != 0 {
		t.Fatal("staging alone credited coverage before any call settled")
	}
	if err := root.finishRootDelegateAttentionTurn(nil, nil); err != nil {
		t.Fatalf("finish with no settled coverage: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read fold after unsettled finish: %v", err)
	}
	if pending := fold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("unsettled coverage was consumed: pending = %#v, want the delivery kept", pending)
	}

	// The retry's round settles with the item presented: promotion credits
	// it, and finish consumes.
	root.stagePresentedAttentionCoverage(context.Background(), historyTurns, nil)
	root.promoteStagedAttentionCoverage(llm.Request{})
	if err := root.finishRootDelegateAttentionTurn(nil, nil); err != nil {
		t.Fatalf("finish with settled coverage: %v", err)
	}
	fold, err = attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read fold after settled finish: %v", err)
	}
	if got := fold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("settled coverage disposition = %q, want consumed", got)
	}
}

// An accepted notification turn with an EMPTY begin snapshot can only fail on
// coverage — and coverage failures warn instead of failing the turn. The item
// stays pending, and because the turn declined to honor the wake it was
// flagged for, finish arranges a paced retry even while the flag is set (the
// drain skips the notification rung right after a notification turn).
func TestRootDelegateAttention_EmptySnapshotCoverageFailureWarnsAndRetries(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	clock := agenttest.NewFakeClock()
	const (
		attentionID = "delegate:dlg_emptyfail/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_emptyfail">coverage resolution will fail</delegate-notification>`
	)
	var root *Session
	root = newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1, clock: clock}),
		withSteps(
			func(llm.Request) llm.Response {
				if _, err := root.appendDelegateNotificationDurably(attentionID, content); err != nil {
					t.Errorf("mid-turn append: %v", err)
				}
				if err := root.armDelegateAttention(attentionID); err != nil {
					t.Errorf("mid-turn arm: %v", err)
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "round-one", Name: "task_list", Arguments: json.RawMessage(`{}`), Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("empty-fail-turn", "steering handled"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("empty-fail-retry", "delivery consumed by the paced retry wake"))
			},
		),
	)
	installResolutionSyncFailureWriter(t, root)
	wakes := make(chan struct{}, 2)
	root.SetNotifyFunc(func() { wakes <- struct{}{} })

	root.steerKind("unrelated steering wake", events.SteeringKindNotification)
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("empty-snapshot turn failed with the coverage-only resolution error: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read fold after failed coverage resolution: %v", err)
	}
	if pending := fold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("pending after failed coverage resolution = %#v, want the delivery kept", pending)
	}
	if !root.sessionWorkPending() {
		t.Fatal("failed coverage resolution left no autonomous work to recover consumption")
	}
	clock.Advance(backoff.InitialDelay)
	select {
	case <-wakes:
	case <-time.After(30 * time.Second):
		t.Fatal("declined wake arranged no paced retry")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("paced-retry wake turn: %v", err)
	}
	fold, err = attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read fold after paced retry: %v", err)
	}
	if got := fold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("attention disposition = %q, want consumed by the paced retry wake", got)
	}
}

// A turn that panics never settled: its coverage must NOT be consumed during
// unwinding. The recover defer marks err before re-panicking, and the finish
// defer — unwinding right after — reads it and skips the success path.
func TestRootDelegateAttention_PanicUnwindDoesNotConsumeCoverage(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_panic/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_panic">panic must not consume</delegate-notification>`
	)
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	if _, err := root.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	presentAttentionIDsForTest(root, attentionID)
	panicErr := errors.New("injected turn panic")
	ctx := context.WithValue(context.Background(), sessionLifecycleFaultsKey{}, map[string]error{"panic": panicErr})
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("injected panic did not propagate")
			}
		}()
		_, _ = root.ProcessInputKind(ctx, "question", nil, EntryUserInput)
	}()
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read fold after panicking turn: %v", err)
	}
	if pending := fold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("panic unwinding consumed coverage: pending = %#v, want the delivery kept", pending)
	}
}

// Coverage consumption is an optimization over the wake path: when its
// resolution append fails, a covering NON-notification turn still succeeds —
// the item stays pending, its armed wake fires, and the follow-up
// notification turn consumes it — instead of failing the user's turn with
// the optimization's error. The injected writer fails exactly one
// ATTENTION_RESOLUTION sync: the covering turn's own attempt.
func TestRootDelegateAttention_CoveredResolutionFailureDoesNotFailUserTurn(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const (
		attentionID = "delegate:dlg_resfail/delivery/1"
		content     = `<delegate-notification delegate_id="dlg_resfail">resolution will fail</delegate-notification>`
	)
	var root *Session
	var wakeTurnSaw bool
	root = newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withSteps(
			func(llm.Request) llm.Response {
				if _, err := root.appendDelegateNotificationDurably(attentionID, content); err != nil {
					t.Errorf("mid-turn append: %v", err)
				}
				if err := root.armDelegateAttention(attentionID); err != nil {
					t.Errorf("mid-turn arm: %v", err)
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "round-one", Name: "task_list", Arguments: json.RawMessage(`{}`), Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("resolution-failure-turn", "answer stands"))
			},
			// The armed wake's follow-up notification turn, which the failed
			// coverage resolution left the item pending for.
			func(req llm.Request) llm.Response {
				wakeTurnSaw = requestContainsText(req, content)
				return agenttest.ToolCallResponse(communicateCall("resolution-failure-wake", "delivery consumed by the wake"))
			},
		),
	)
	installResolutionSyncFailureWriter(t, root)
	if _, err := root.ProcessInput(context.Background(), "question", nil); err != nil {
		t.Fatalf("covering user turn (or its recovery wake) failed with the coverage resolution error: %v", err)
	}
	if !wakeTurnSaw {
		t.Fatal("the recovery wake turn did not present the delivery before consuming it")
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := fold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("attention disposition = %q, want consumed by the recovery wake after the failed coverage resolution", got)
	}
}

// A failed turn never resolves, so on that path the union serves only as the
// emptiness gate that arms the paced-retry backstop. A non-empty begin
// snapshot already passes that gate; unioning it with the fold would read the
// fold only to discard the result. Skip it.
func TestRootDelegateAttention_FailedTurnWithSnapshotSkipsFoldRead(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	const (
		snapshotID = "delegate:dlg_snapshotfail/delivery/1"
		coveredID  = "delegate:dlg_coveredfail/delivery/1"
	)
	for _, attentionID := range []string{snapshotID, coveredID} {
		if _, err := root.appendDelegateNotificationDurably(attentionID, `<delegate-notification delegate_id="dlg_`+attentionID+`">fold must not be read</delegate-notification>`); err != nil {
			t.Fatalf("append attention %q: %v", attentionID, err)
		}
	}
	root.attentionMu.Lock()
	root.rootAttentionWakeIDs = map[string]struct{}{snapshotID: {}, coveredID: {}}
	root.attentionMu.Unlock()
	presentAttentionIDsForTest(root, coveredID)

	var foldReads int
	root.cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
		foldReads++
		return attentionfold.Read(path, sessionID)
	}
	defer func() { root.cfg.testOnly.delegateAttentionReadFold = nil }()

	if err := root.finishRootDelegateAttentionTurn([]string{snapshotID}, errors.New("turn failed")); err != nil {
		t.Fatalf("failed turn with snapshot: %v", err)
	}
	if foldReads != 0 {
		t.Fatalf("failed turn with a non-empty snapshot read the fold %d times, want 0", foldReads)
	}
	if !root.sessionWorkPending() {
		t.Fatal("failed turn left no paced retry for the still-pending attention")
	}
}

// The empty-snapshot counterpart is the backstop, and it MUST keep reading
// the fold: a settled round presented mid-turn attention before the turn
// failed, the drain skips the notification rung right after a notification
// turn, and only this gate arms the paced retry that eventually consumes the
// item.
func TestRootDelegateAttention_FailedEmptySnapshotTurnStillReadsFold(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	const coveredID = "delegate:dlg_coveredgate/delivery/1"
	if _, err := root.appendDelegateNotificationDurably(coveredID, `<delegate-notification delegate_id="dlg_coveredgate">gate needs the fold</delegate-notification>`); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	root.attentionMu.Lock()
	root.rootAttentionWakeIDs = map[string]struct{}{coveredID: {}}
	root.attentionMu.Unlock()
	presentAttentionIDsForTest(root, coveredID)

	var foldReads int
	root.cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
		foldReads++
		return attentionfold.Read(path, sessionID)
	}
	defer func() { root.cfg.testOnly.delegateAttentionReadFold = nil }()

	if err := root.finishRootDelegateAttentionTurn(nil, errors.New("turn failed")); err != nil {
		t.Fatalf("failed empty-snapshot turn: %v", err)
	}
	if foldReads != 1 {
		t.Fatalf("failed empty-snapshot turn read the fold %d times, want exactly 1 (the backstop gate)", foldReads)
	}
	if !root.sessionWorkPending() {
		t.Fatal("failed empty-snapshot turn left no paced retry for the covered-but-pending attention")
	}
}

// A failed turn that covered no attention leaves a set wake flag alone: the
// flag stands for a notification turn that is already on its way, and only that
// turn may clear it.
func TestRootDelegateAttention_FailedEmptyCoverageTurnKeepsWakeFlag(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	root := newSession(t, withDir(stateDir), withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}))
	root.attentionMu.Lock()
	root.rootAttentionWake = true
	root.attentionMu.Unlock()
	if err := root.finishRootDelegateAttentionTurn(nil, errors.New("turn failed")); err != nil {
		t.Fatalf("failed empty turn: %v", err)
	}
	root.attentionMu.Lock()
	defer root.attentionMu.Unlock()
	if !root.rootAttentionWake {
		t.Fatal("empty failed turn cleared the wake flag")
	}
}

func TestRootDelegateAttention_FailedConsumptionRemainsPendingAndRearms(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	clock := agenttest.NewFakeClock()
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1, clock: clock}),
		withSteps(
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("root-attention-first", "first attempt"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("root-attention-retry", "retry complete"))
			},
		),
	)
	installResolutionSyncFailureWriter(t, root)
	wakes := make(chan struct{}, 2)
	root.SetNotifyFunc(func() { wakes <- struct{}{} })

	const attentionID = "delegate:dlg_retry/delivery/1"
	if _, err := root.appendDelegateNotificationDurably(attentionID, `<delegate-notification delegate_id="dlg_retry">retry me</delegate-notification>`); err != nil {
		t.Fatalf("append root attention: %v", err)
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm root attention: %v", err)
	}
	select {
	case <-wakes:
	default:
		t.Fatal("initial root attention wake absent")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil || !errors.Is(err, errInjectedRootAttentionResolutionSyncFailure) {
		t.Fatalf("first root attention turn error = %v, want injected resolution failure", err)
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read failed root attention fold: %v", err)
	}
	if pending := fold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("pending after failed consumption = %#v, want exact attention", pending)
	}
	if !root.sessionWorkPending() {
		t.Fatal("failed root attention consumption cleared autonomous work")
	}
	clock.Advance(backoff.InitialDelay)
	select {
	case <-wakes:
	case <-time.After(30 * time.Second):
		t.Fatal("failed root attention consumption did not re-arm a paced wake")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("retry root attention turn: %v", err)
	}
	fold, err = attentionfold.Read(transcriptPath(stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("read retried root attention fold: %v", err)
	}
	if pending := fold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("pending after successful retry = %#v", pending)
	}
}

func TestRootDelegateAttention_RestoreRearmsPendingIDsWithoutProviderCall(t *testing.T) {
	stateDir := t.TempDir()
	rootID := identifier.MustNewSessionID()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	const attentionID = "delegate:dlg_restore/delivery/1"
	attention := schema.NewTurn(schema.TurnSteering, llm.User(`<delegate-notification delegate_id="dlg_restore">restore me</delegate-notification>`))
	attention.AttentionID = attentionID
	attention.StableTurnID = delivery.NewQueueEntryID()
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: rootID, ProfileID: "openai", Model: "gpt-5.2"}, attention)
	meta := schema.SessionMeta{ID: rootID, ProfileID: "openai", Model: "gpt-5.2"}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save root metadata: %v", err)
	}
	client := llm.NewClient()
	adapter := &delegateAttentionLiveModelsAdapter{}
	client.Register(adapter)
	restored, err := RestoreSessionFromMeta(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer restored.Close()
	wakes := make(chan struct{}, 1)
	restored.SetNotifyFunc(func() { wakes <- struct{}{} })
	select {
	case <-wakes:
	default:
		t.Fatal("restored pending root attention emitted no provider-free wake")
	}
	if !restored.sessionWorkPending() {
		t.Fatal("restored pending root attention is absent from autonomous work")
	}
}

func TestDelegateAttention_RestartRearmsColdChildAndDrainsExactAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	const (
		owedID            = "watch:restart-attention:owed"
		owedContent       = `<job-notification event="watch_send">recover consumed owed generation</job-notification>`
		remainingID       = "watch:restart-attention:remaining"
		remainingContent  = `<job-notification event="watch_send">remain unresolved while owed generation runs</job-notification>`
		historicalID      = "watch:restart-attention:historical"
		historicalContent = `<job-notification event="watch_send">historical zero marker launches nothing</job-notification>`
	)
	childPath := transcriptPath(fixture.stateDir, fixture.childID)
	for index, item := range []struct {
		id      string
		content string
	}{
		{id: owedID, content: owedContent},
		{id: remainingID, content: remainingContent},
		{id: historicalID, content: historicalContent},
	} {
		if appended, err := delivery.AppendColdNotification(
			childPath,
			fixture.childID,
			item.id,
			item.content,
			time.Unix(1_700_000_300+int64(index), 0).UTC(),
			transcript.OpenWriterForSession,
		); err != nil || !appended {
			t.Fatalf("append cold delegate attention %q = appended:%t err:%v", item.id, appended, err)
		}
	}
	writer, _, err := transcript.OpenWriterForSession(childPath, fixture.childID)
	if err != nil {
		t.Fatalf("open child attention transcript: %v", err)
	}
	// A compaction landed after the three items arrived, so the resumed
	// history starts at its summary and holds none of them.
	if _, err := writer.Record(schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nfold after the items\n[END SUMMARY]")), transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		_ = writer.Close()
		t.Fatalf("append compaction marker: %v", err)
	}
	owedResolution := delegateAttentionResolutionTurn(owedID, attentionfold.Consumed)
	owedResolution.AttentionResolution.ResumeGeneration = 1
	if _, err := writer.Record(owedResolution, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		_ = writer.Close()
		t.Fatalf("append owed consumed marker: %v", err)
	}
	if _, err := writer.Record(delegateAttentionResolutionTurn(historicalID, attentionfold.Consumed), transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		_ = writer.Close()
		t.Fatalf("append historical consumed marker: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close child attention transcript: %v", err)
	}
	store, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("open delegate store: %v", err)
	}
	events, err := store.Load()
	if err != nil {
		_ = store.Close()
		t.Fatalf("load delegate store: %v", err)
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		_ = store.Close()
		t.Fatalf("fold delegate store: %v", err)
	}
	if _, _, err := store.AppendBatch(state, []delegatestore.Event{{
		Kind:       delegatestore.EventDelegateAttentionChanged,
		DelegateID: fixture.delegateID,
		AttentionChanged: &delegatestore.DelegateAttentionChanged{
			NeedsAttention: true,
		},
	}}); err != nil {
		_ = store.Close()
		t.Fatalf("append initial attention projection: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close delegate store: %v", err)
	}

	attentionEntered := make(chan struct{})
	releaseAttention := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseAttention) }) })
	attentionSeen := false
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(request llm.Request) llm.Response {
			attentionSeen = requestContainsText(request, owedContent)
			close(attentionEntered)
			<-releaseAttention
			return agenttest.CommunicateResponse(true, "recovered owed generation handled")
		},
		func(request llm.Request) llm.Response {
			if !requestContainsText(request, remainingContent) {
				t.Errorf("successor attention request omitted remaining unresolved input")
			}
			return agenttest.CommunicateResponse(true, "remaining attention handled")
		},
		func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "root drained recovered completions")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	<-attentionEntered
	root.delegateController.mu.Lock()
	aggregate := root.delegateController.durable[fixture.delegateID]
	generation := aggregate.Generation
	trigger := aggregate.Trigger
	open := aggregate.CurrentRunOpen
	needsAttention := aggregate.NeedsAttention
	unresolved := maps.Clone(attentionWakeIDsOf(root.delegateController, fixture.delegateID))
	root.delegateController.mu.Unlock()
	if generation != 1 || trigger != delegatestore.TriggerAttention || !open || !needsAttention {
		t.Fatalf("owed attention generation = generation:%d trigger:%q open:%t needs:%t, want 1/attention/open/true", generation, trigger, open, needsAttention)
	}
	if !reflect.DeepEqual(unresolved, map[string]struct{}{owedID: {}, remainingID: {}}) {
		t.Fatalf("restart unresolved IDs = %#v, want %q and %q", unresolved, owedID, remainingID)
	}
	if !attentionSeen {
		t.Fatal("owed generation provider request omitted the exact consumed attention")
	}
	fold, err := attentionfold.Read(childPath, fixture.childID)
	if err != nil {
		t.Fatalf("read restarted attention fold: %v", err)
	}
	if fold.ResumeGenerations[owedID] != 1 || fold.ResumeGenerations[historicalID] != 0 || fold.Resolutions[historicalID] != attentionfold.Consumed {
		t.Fatalf("restart resolution generations = %#v resolutions=%#v", fold.ResumeGenerations, fold.Resolutions)
	}
	// The recovered generation's first request is in flight and nothing has
	// presented the trigger yet, so a fold now must still keep its turn.
	root.delegateController.mu.Lock()
	recovered := root.delegateController.live[fixture.delegateID].binding.Runtime()
	root.delegateController.mu.Unlock()
	heldTrigger := recovered.acceptedDelegateAttentionTriggerID()
	if heldTrigger != owedID {
		t.Fatalf("recovered generation holds trigger %q before its first request settles, want %q", heldTrigger, owedID)
	}
	releaseOnce.Do(func() { close(releaseAttention) })
	waitForStableSupervisionRun(t, root, fixture.childID)

	t.Run("rejects exact non-attention generation", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		const attentionID = "watch:restart-attention:trigger-conflict"
		childPath := transcriptPath(fixture.stateDir, fixture.childID)
		if appended, err := delivery.AppendColdNotification(childPath, fixture.childID, attentionID, "trigger conflict", time.Unix(1_700_000_400, 0).UTC(), transcript.OpenWriterForSession); err != nil || !appended {
			t.Fatalf("append conflicting attention = appended:%t err:%v", appended, err)
		}
		writer, _, err := transcript.OpenWriterForSession(childPath, fixture.childID)
		if err != nil {
			t.Fatalf("open conflicting transcript: %v", err)
		}
		resolution := delegateAttentionResolutionTurn(attentionID, attentionfold.Consumed)
		resolution.AttentionResolution.ResumeGeneration = 1
		if _, err := writer.Record(resolution, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			_ = writer.Close()
			t.Fatalf("append conflicting consumed marker: %v", err)
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("close conflicting transcript: %v", err)
		}
		store, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
		if err != nil {
			t.Fatalf("open conflicting store: %v", err)
		}
		events, err := store.Load()
		if err != nil {
			_ = store.Close()
			t.Fatalf("load conflicting store: %v", err)
		}
		state, err := delegatestore.Fold(events)
		if err != nil {
			_ = store.Close()
			t.Fatalf("fold conflicting store: %v", err)
		}
		lease := delegateLease{delegateID: fixture.delegateID, generation: 1}
		packet := delegateControllerReportedPacket("owner generation")
		_, _, err = store.AppendBatch(state, []delegatestore.Event{
			delegateControllerRunStartedEvent(fixture.delegateID, 1, delegatestore.TriggerOwnerInput, time.Unix(1_700_000_401, 0).UTC()),
			{
				Kind:       delegatestore.EventDelegateTerminalPrepared,
				DelegateID: fixture.delegateID,
				TerminalPrepared: &delegatestore.TerminalPrepared{
					Generation: 1,
					Packet:     packet,
				},
			},
			delegatetree.RunFinishedEvent(delegateLeaseToCore(lease), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", time.Unix(1_700_000_402, 0).UTC(), delegatetree.DeliveryID(fixture.delegateID, 1), nil),
		})
		if closeErr := store.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatalf("append conflicting owner generation: %v", err)
		}
		if _, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir); err == nil || !strings.Contains(err.Error(), "trigger") {
			t.Fatalf("restore with exact non-attention generation = %v, want trigger corruption", err)
		}
		rootFold, err := attentionfold.Read(transcriptPath(fixture.stateDir, fixture.meta.ID), fixture.meta.ID)
		if err != nil {
			t.Fatalf("read root delivery replay after corruption: %v", err)
		}
		deliveryAttentionID := delegateAttentionID(delegatetree.DeliveryID(fixture.delegateID, 1))
		if _, deliveredBeforeAdmission := rootFold.Content[deliveryAttentionID]; !deliveredBeforeAdmission {
			t.Fatalf("prepared delivery %q was not drained before owed-generation scan", deliveryAttentionID)
		}
	})
}

func delegateAttentionToolCall(callID string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:        callID,
			Name:      "probe",
			Type:      "function",
			Arguments: json.RawMessage(`{}`),
		},
	}}}
}

func readAttentionTranscriptEntries(t *testing.T, path string) []transcript.Entry {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile transcript: %v", err)
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte{'\n'})
	entries := make([]transcript.Entry, 0, len(lines)-1)
	for _, line := range lines[1:] {
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			t.Fatalf("DecodeEntry: %v", err)
		}
		entries = append(entries, entry)
	}
	return entries
}

type attentionSyncBarrierFS struct {
	afero.Fs
	mu          sync.Mutex
	armed       bool
	syncEntered chan struct{}
	allowSync   chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
	// atSync, when set, runs on the syncing goroutine just before the barrier
	// is entered.
	atSync func()
}

type delegateAttentionLiveModelsAdapter struct {
	delegateAttentionPanicProvider
	onList    func()
	listCalls int
}

type delegateAttentionPanicProvider struct{}

var _ llm.ProviderAdapter = (*delegateAttentionPanicProvider)(nil)
var _ llm.LiveModelLister = (*delegateAttentionPanicProvider)(nil)

func (*delegateAttentionPanicProvider) Name() string { return "openai" }

func (*delegateAttentionPanicProvider) Complete(context.Context, llm.Request) (llm.Response, error) {
	panic("cold delivery replay called provider Complete")
}

func (*delegateAttentionPanicProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	panic("cold delivery replay called provider Stream")
}

func (*delegateAttentionPanicProvider) LiveModels(context.Context) ([]registry.Model, error) {
	panic("cold delivery replay listed provider models")
}

func (a *delegateAttentionLiveModelsAdapter) LiveModels(context.Context) ([]registry.Model, error) {
	a.listCalls++
	if a.onList != nil {
		a.onList()
	}
	return nil, nil
}

func newAttentionSyncBarrierFS() *attentionSyncBarrierFS {
	return &attentionSyncBarrierFS{
		Fs:          afero.NewOsFs(),
		syncEntered: make(chan struct{}),
		allowSync:   make(chan struct{}),
	}
}

func (fs *attentionSyncBarrierFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &attentionSyncBarrierFile{File: file, fs: fs}, nil
}

func (fs *attentionSyncBarrierFS) arm() {
	fs.mu.Lock()
	fs.armed = true
	fs.mu.Unlock()
}

func (fs *attentionSyncBarrierFS) rearm() {
	fs.mu.Lock()
	fs.armed = true
	fs.syncEntered = make(chan struct{})
	fs.allowSync = make(chan struct{})
	fs.enterOnce = sync.Once{}
	fs.releaseOnce = sync.Once{}
	fs.mu.Unlock()
}

func (fs *attentionSyncBarrierFS) release() {
	fs.releaseOnce.Do(func() { close(fs.allowSync) })
}

type attentionSyncBarrierFile struct {
	afero.File
	fs *attentionSyncBarrierFS
}

func (file *attentionSyncBarrierFile) Sync() error {
	if err := file.File.Sync(); err != nil {
		return err
	}
	file.fs.mu.Lock()
	armed := file.fs.armed
	file.fs.mu.Unlock()
	if !armed {
		return nil
	}
	if file.fs.atSync != nil {
		file.fs.atSync()
	}
	file.fs.enterOnce.Do(func() { close(file.fs.syncEntered) })
	<-file.fs.allowSync
	return nil
}

type attentionFailNextSyncFS struct {
	afero.Fs
	mu        sync.Mutex
	failNext  bool
	failAfter int
	succeed   bool
	onFail    func()
}

func installResolutionSyncFailureWriter(t *testing.T, s *Session) {
	t.Helper()
	installResolutionSyncFailuresWriter(t, s, 1)
}

// installResolutionSyncFailuresWriter fails the sync of the session's first
// failures attention resolution writes.
//
// The session may still be running: a delegate reads idle before its run's
// tail has finished, and that tail checks its writer's health without
// attentionMu. So the replacement opens on the file's shared tail while the
// original is still open, the way reopenAttentionTranscriptDurably does, and
// the original stays open until the test ends, so a health check that already
// read it never finds it closed.
func installResolutionSyncFailuresWriter(t *testing.T, s *Session, failures int) *rootAttentionResolutionFailFS {
	t.Helper()
	fs := &rootAttentionResolutionFailFS{Fs: afero.NewOsFs(), failures: failures}
	path := transcriptPath(s.stateDir, s.id)
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	old := s.attachedTranscript()
	if old == nil {
		t.Fatal("root attention session has no transcript writer")
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Errorf("close original root attention writer: %v", err)
		}
	})
	replacement, entries, err := transcript.OpenWriterForSessionWithFS(fs, path, s.id)
	if err != nil {
		t.Fatalf("open resolution-failing root attention writer: %v", err)
	}
	replacement.TrackFailures(entries, s.fork.divergence)
	s.mu.Lock()
	s.setTranscriptLocked(replacement)
	s.mu.Unlock()
	return fs
}

type rootAttentionResolutionFailFS struct {
	afero.Fs
	mu       sync.Mutex
	armed    bool
	failures int
	failed   int
}

// errInjectedRootAttentionResolutionSyncFailure is the injected sync failure
// the resolution-retry tests match with errors.Is. The production path wraps
// it, so the test never matches its text.
var errInjectedRootAttentionResolutionSyncFailure = errors.New("injected root attention resolution sync failure")

func (fs *rootAttentionResolutionFailFS) Create(name string) (afero.File, error) {
	file, err := fs.Fs.Create(name)
	if err != nil {
		return nil, err
	}
	return &rootAttentionResolutionFailFile{File: file, fs: fs}, nil
}

func (fs *rootAttentionResolutionFailFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &rootAttentionResolutionFailFile{File: file, fs: fs}, nil
}

type rootAttentionResolutionFailFile struct {
	afero.File
	fs *rootAttentionResolutionFailFS
}

func (file *rootAttentionResolutionFailFile) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"kind":"ATTENTION_RESOLUTION"`)) {
		file.fs.mu.Lock()
		if file.fs.failed < file.fs.failures {
			file.fs.armed = true
		}
		file.fs.mu.Unlock()
	}
	return file.File.Write(p)
}

func (file *rootAttentionResolutionFailFile) Sync() error {
	file.fs.mu.Lock()
	fail := file.fs.armed && file.fs.failed < file.fs.failures
	if fail {
		file.fs.armed = false
		file.fs.failed++
	}
	file.fs.mu.Unlock()
	if fail {
		return errInjectedRootAttentionResolutionSyncFailure
	}
	return file.File.Sync()
}

func newAttentionFailNextSyncFS() *attentionFailNextSyncFS {
	return &attentionFailNextSyncFS{Fs: afero.NewOsFs()}
}

// errInjectedAttentionFailNextSync is the sync failure attentionFailNextSyncFS
// injects. The production path wraps it, so tests match it with errors.Is.
var errInjectedAttentionFailNextSync = errors.New("injected attention resolution sync failure")

func (fs *attentionFailNextSyncFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &attentionFailNextSyncFile{File: file, fs: fs}, nil
}

func (fs *attentionFailNextSyncFS) failNextSync() {
	fs.failNextSyncWith(nil)
}

func (fs *attentionFailNextSyncFS) failNextSyncWith(onFail func()) {
	fs.failSyncAfter(0, onFail)
}

func (fs *attentionFailNextSyncFS) failSyncAfter(successfulSyncs int, onFail func()) {
	fs.mu.Lock()
	fs.failNext = true
	fs.failAfter = successfulSyncs
	fs.succeed = false
	fs.onFail = onFail
	fs.mu.Unlock()
}

// succeedSyncAfter lets successfulSyncs syncs through, then runs onSync on the
// next one and still reports it durable: the receiver-side write commits and a
// later append is the operation that fails.
func (fs *attentionFailNextSyncFS) succeedSyncAfter(successfulSyncs int, onSync func()) {
	fs.mu.Lock()
	fs.failNext = true
	fs.failAfter = successfulSyncs
	fs.succeed = true
	fs.onFail = onSync
	fs.mu.Unlock()
}

type attentionFailNextSyncFile struct {
	afero.File
	fs *attentionFailNextSyncFS
}

type attentionAmbiguousSyncFS struct {
	afero.Fs
	mu                   sync.Mutex
	failSyncs            int
	failNextTruncate     bool
	failureInjected      bool
	successfulAfterFault int
}

func newAttentionAmbiguousSyncFS() *attentionAmbiguousSyncFS {
	return &attentionAmbiguousSyncFS{Fs: afero.NewOsFs()}
}

func (fs *attentionAmbiguousSyncFS) Create(name string) (afero.File, error) {
	file, err := fs.Fs.Create(name)
	if err != nil {
		return nil, err
	}
	return &attentionAmbiguousSyncFile{File: file, fs: fs}, nil
}

func (fs *attentionAmbiguousSyncFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &attentionAmbiguousSyncFile{File: file, fs: fs}, nil
}

func (fs *attentionAmbiguousSyncFS) failNextResolutionDurability() {
	// Two syncs: the durable append's own fsync, and the AppendSynced barrier
	// that would otherwise settle the retained record. Failing both is what
	// makes the resolution genuinely non-durable now that a whole line is debt
	// the next fsync clears rather than a poison.
	fs.failNextAmbiguousDurability(2)
}

func (fs *attentionAmbiguousSyncFS) failNextAmbiguousDurability(syncFailures int) {
	fs.mu.Lock()
	fs.failSyncs = syncFailures
	fs.failNextTruncate = true
	fs.failureInjected = true
	fs.successfulAfterFault = 0
	fs.mu.Unlock()
}

func (fs *attentionAmbiguousSyncFS) successfulSyncsAfterFailure() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.successfulAfterFault
}

type attentionAmbiguousSyncFile struct {
	afero.File
	fs *attentionAmbiguousSyncFS
}

func (file *attentionAmbiguousSyncFile) Sync() error {
	file.fs.mu.Lock()
	if file.fs.failSyncs > 0 {
		file.fs.failSyncs--
		file.fs.mu.Unlock()
		return errors.New("injected attention resolution sync failure")
	}
	failureInjected := file.fs.failureInjected
	file.fs.mu.Unlock()
	if err := file.File.Sync(); err != nil {
		return err
	}
	if failureInjected {
		file.fs.mu.Lock()
		file.fs.successfulAfterFault++
		file.fs.mu.Unlock()
	}
	return nil
}

func (file *attentionAmbiguousSyncFile) Truncate(size int64) error {
	file.fs.mu.Lock()
	if file.fs.failNextTruncate {
		file.fs.failNextTruncate = false
		file.fs.mu.Unlock()
		return errors.New("injected attention resolution rollback failure")
	}
	file.fs.mu.Unlock()
	return file.File.Truncate(size)
}

func (file *attentionFailNextSyncFile) Sync() error {
	file.fs.mu.Lock()
	fail := file.fs.failNext
	if fail && file.fs.failAfter > 0 {
		file.fs.failAfter--
		file.fs.mu.Unlock()
		return file.File.Sync()
	}
	succeed := file.fs.succeed
	file.fs.failNext = false
	onFail := file.fs.onFail
	file.fs.onFail = nil
	file.fs.mu.Unlock()
	if fail {
		if onFail != nil {
			onFail()
		}
		if succeed {
			return file.File.Sync()
		}
		return errInjectedAttentionFailNextSync
	}
	return file.File.Sync()
}
