package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	"primeradiant.com/evener/agent/internal/supervision"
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

// newStrandedStopFixture builds a running delegate generation that is
// recovery-required with no runner, plus update deliveries whose process-local
// admissions the stop tracks. The deliveries are owned by dlg_owner, which the
// fixture leaves without a resident runtime (unreachable) or gives a stub
// runtime, so a test can choose whether replay could re-plan the receipts.
type strandedStopOptions struct {
	updates             int
	retryable           bool
	inline              bool
	callerCommitted     bool
	ownerReachable      bool
	pendingInlineCommit bool
	otherPending        bool
	otherWaiter         bool
	outsidePending      bool
	staleReceipt        bool
	topLevel            bool
	realRoot            bool
}

type strandedStopFixture struct {
	controller  *delegateTreeController
	storePath   string
	stop        delegateStopResult
	deliveries  []delegateDeliveryToken
	notifies    *int32
	root        *Session
	otherWaiter *delegateInlineWaiter
}

func newStrandedStopFixture(t *testing.T, opts strandedStopOptions) *strandedStopFixture {
	t.Helper()
	c, path := newDelegateControllerTestHarness(t, 2, 2)
	fixture := &strandedStopFixture{controller: c, storePath: path}
	ownerID := "dlg_owner"
	parentID := ownerID
	actor := delegateActor{lease: &delegateLease{delegateID: ownerID, generation: 1}}
	if opts.topLevel {
		ownerID = ""
		parentID = ""
		actor = rootDelegateActor(c.rootSessionID)
	} else {
		seedDelegateControllerRunning(t, c, "dlg_owner", "")
	}
	seedDelegateControllerRunning(t, c, "dlg_target", parentID)
	if opts.otherPending {
		seedDelegateControllerIdle(t, c, "dlg_other", parentID)
		seedDelegateControllerDelivery(t, c, "dlg_other")
		if opts.otherWaiter {
			waiter := &delegateInlineWaiter{resolution: make(chan delegateInlineResolution, 1)}
			c.mu.Lock()
			c.live["dlg_other"] = &delegateLiveState{waiters: map[uint64]*delegateInlineWaiter{1: waiter}}
			c.mu.Unlock()
			fixture.otherWaiter = waiter
		}
	}
	if opts.outsidePending {
		// A sibling of the stop target, owned by the root and therefore outside
		// the subtree: its pending delivery is retryable work the close drain must
		// leave alone rather than replay.
		seedDelegateControllerIdle(t, c, "dlg_outside", "")
		seedDelegateControllerDelivery(t, c, "dlg_outside")
	}
	owner := &Session{id: "owner-runtime", delegateController: c}
	if opts.ownerReachable {
		count := new(int32)
		fixture.notifies = count
		owner.notifyFunc = func() { atomic.AddInt32(count, 1) }
	}
	if opts.realRoot {
		writer, err := transcript.NewWriter(transcriptPath(c.stateDir, c.rootSessionID), transcript.Header{SessionID: c.rootSessionID})
		if err != nil {
			t.Fatalf("create root transcript: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		root := &Session{id: c.rootSessionID, stateDir: c.stateDir, state: SessionIdle, delegateController: c}
		root.attachTranscript(writer, nil)
		fixture.root = root
		c.mu.Lock()
		c.rootRuntime = root
		c.mu.Unlock()
	}
	c.mu.Lock()
	if !opts.topLevel && opts.ownerReachable {
		c.live["dlg_owner"].runtime = owner
	}
	c.live["dlg_target"].recoveryRequired = true
	c.live["dlg_target"].finalizationRecoveryRequired = true
	c.live["dlg_target"].recoveryRunnerPending = false
	deliveryIDs := make([]string, 0, opts.updates)
	for i := range opts.updates {
		appended, err := c.appendLocked(delegatestore.Event{
			Kind:       delegatestore.EventDelegateUpdatePosted,
			TS:         c.now(),
			DelegateID: "dlg_target",
			UpdatePosted: &delegatestore.UpdatePosted{
				Generation: 1,
				Message:    fmt.Sprintf("stranded update %d", i),
			},
		})
		if err != nil {
			c.mu.Unlock()
			t.Fatalf("append pending update %d: %v", i, err)
		}
		deliveryIDs = append(deliveryIDs, delegatestore.UpdateDeliveryID("dlg_target", appended[0].Seq))
	}
	deliveries := make([]delegateDeliveryToken, 0, len(deliveryIDs))
	for i, deliveryID := range deliveryIDs {
		if opts.staleReceipt {
			deliveryID = fmt.Sprintf("dlg_target/update/%d", 999+i)
		}
		c.nextToken++
		token := delegateDeliveryToken{processID: c.nextToken, deliveryID: deliveryID}
		c.deliveries[token.processID] = &delegateDeliveryAdmission{
			token:           token,
			delegateID:      "dlg_target",
			ownerID:         ownerID,
			claim:           delegateDeliveryClaimToken{processID: token.processID, deliveryID: deliveryID},
			retryable:       opts.retryable,
			inline:          opts.inline,
			callerCommitted: opts.callerCommitted,
		}
		deliveries = append(deliveries, token)
	}
	c.mu.Unlock()

	if opts.pendingInlineCommit {
		ownerSession := owner
		if opts.topLevel {
			ownerSession = fixture.root
		}
		if ownerSession != nil {
			for _, token := range deliveries {
				ownerSession.queueDelegateDeliveryCommit("test-inline-call", &delegateToolResultCommit{
					controller: c,
					token:      token,
					deliveryID: token.deliveryID,
				})
			}
		}
	}

	// A nested target's parent owns the stop. Leaving dlg_owner's runtime nil
	// keeps its deliveries unreachable while its live binding still authorizes
	// the stop; a top-level target is authorized by the root actor.
	stop, cancelPlan, _, err := c.StopSubtree(actor, "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	c.mu.Lock()
	tracked := 0
	if c.stop != nil {
		tracked = len(c.stop.deliveries)
	}
	c.mu.Unlock()
	if tracked != len(deliveries) {
		t.Fatalf("stop tracks %d delivery admissions, want %d", tracked, len(deliveries))
	}
	fixture.stop = stop
	fixture.deliveries = deliveries
	return fixture
}

func (f *strandedStopFixture) drain(t *testing.T, timeout time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return f.controller.drainStop(ctx, f.controller.stopForResult(f.stop), f.root)
}

// drainUntilParked runs a real drain and cancels it once it is parked on stop
// progress, so a test can assert the drain is waiting without a wall-clock
// sleep.
func (f *strandedStopFixture) drainUntilParked(t *testing.T) error {
	t.Helper()
	parked := make(chan struct{})
	var once sync.Once
	hook := func() { once.Do(func() { close(parked) }) }
	savedWait := observeDelegateStopWait.Load()
	observeDelegateStopWait.Store(&hook)
	defer observeDelegateStopWait.Store(savedWait)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.controller.drainStop(ctx, f.controller.stopForResult(f.stop), f.root) }()
	select {
	case <-parked:
	case err := <-done:
		t.Fatalf("drain returned before parking: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not park")
	}
	cancel()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not return after cancel")
		return nil
	}
}

func (f *strandedStopFixture) acknowledged(t *testing.T) map[string]bool {
	t.Helper()
	events, err := delegatestore.ReadEvents(f.storePath)
	if err != nil {
		t.Fatalf("read delegate events: %v", err)
	}
	acknowledged := make(map[string]bool)
	for _, event := range events {
		if event.Kind == delegatestore.EventDelegateDeliveryAcknowledged && event.DeliveryAcknowledged != nil {
			acknowledged[event.DeliveryAcknowledged.DeliveryID] = true
		}
	}
	return acknowledged
}

func pendingDelivery(aggregate *delegatestore.Aggregate, deliveryID string) bool {
	for _, pending := range aggregate.PendingDeliveries {
		if pending.DeliveryID == deliveryID {
			return true
		}
	}
	return false
}

// delegateEventsAcknowledgeDelivery reports whether events include the durable
// acknowledgment for deliveryID.
func delegateEventsAcknowledgeDelivery(events []delegatestore.Event, deliveryID string) bool {
	return slices.ContainsFunc(events, func(event delegatestore.Event) bool {
		return event.Kind == delegatestore.EventDelegateDeliveryAcknowledged &&
			event.DeliveryAcknowledged != nil &&
			event.DeliveryAcknowledged.DeliveryID == deliveryID
	})
}

// requireNoRetryArmed fails when the stop armed a delivery-ack retry.
func (f *strandedStopFixture) requireNoRetryArmed(t *testing.T) {
	t.Helper()
	f.controller.mu.Lock()
	stop := f.controller.stop
	f.controller.mu.Unlock()
	if stop == nil {
		t.Fatal("stop state was cleared before the permanent acknowledgment failure")
	}
	if stop.retryArmed {
		t.Fatal("permanent acknowledgment failure armed a retry")
	}
}

func drainSessionWarnings(s *Session) []events.WarningData {
	var warnings []events.WarningData
	for {
		select {
		case event := <-s.Events():
			if warning, ok := event.Data.(events.WarningData); ok && event.Kind == events.EventWarning {
				warnings = append(warnings, warning)
			}
		default:
			return warnings
		}
	}
}

// A prelaunch generation with the recovery latch set has no runner to wait for:
// the stop's recovery reconcile finishes it directly.
func TestDelegateAttention_PrelaunchRecoveryDoesNotWaitForUnlaunchedRunner(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{})
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("prelaunch recovery waited for an unlaunched runner: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch recovery stop did not complete")
	}
	f.controller.mu.Lock()
	aggregate := f.controller.durable["dlg_target"]
	live := f.controller.live["dlg_target"]
	f.controller.mu.Unlock()
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
		t.Fatalf("prelaunch recovery aggregate = %#v, want the unlaunched generation closed", aggregate)
	}
	if live == nil || live.binding != nil || live.recoveryRequired || live.finalizationRecoveryRequired {
		t.Fatalf("prelaunch recovery live = %#v, want the generation released", live)
	}
}

// A retryable admission whose owner has no usable runtime cannot be re-planned
// by replay, so the stop's own acknowledgment retry is the only resolver. The
// test asserts the durable acknowledgment event, not merely that the pending
// delivery vanished.
func TestDelegateAttention_PrelaunchStopRetriesStrandedDeliveryAck(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true})
	if plans := f.controller.ReplayDeliveries(); len(plans) != 0 {
		t.Fatalf("owner replay planned %d delivery parcel(s) for an unreachable owner; the stop retry must be the only resolver", len(plans))
	}
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("prelaunch stop waited for the stranded delivery acknowledgment: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete")
	}
	c := f.controller
	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle {
		t.Fatalf("stopped aggregate = %#v, want the generation closed", aggregate)
	}
	if pendingDelivery(aggregate, f.deliveries[0].deliveryID) {
		t.Fatalf("stopped aggregate still queues the update delivery %q: %#v", f.deliveries[0].deliveryID, aggregate.PendingDeliveries)
	}
	if receipts != 0 {
		t.Fatalf("delivery admissions after the stop = %d, want 0", receipts)
	}
	if !f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("delivery %q has no durable acknowledgment event", f.deliveries[0].deliveryID)
	}
}

// Several retryable admissions under one owner are acknowledged as one batch:
// each touched delegate is snapshotted once and its receiver woken once, not
// once per receipt.
func TestDelegateAttention_PrelaunchStopBatchesRetryAcknowledgments(t *testing.T) {
	const receipts = 3
	f := newStrandedStopFixture(t, strandedStopOptions{updates: receipts, retryable: true, ownerReachable: true})
	c := f.controller
	c.mu.Lock()
	plans, wakes, err := c.acknowledgeRetryableStopDeliveriesLocked(c.stop)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("acknowledge retryable stop deliveries: %v", err)
	}
	acknowledged := f.acknowledged(t)
	for _, delivery := range f.deliveries {
		if !acknowledged[delivery.deliveryID] {
			t.Fatalf("delivery %q has no durable acknowledgment", delivery.deliveryID)
		}
	}
	snapshots := make(map[string]int)
	for _, plan := range plans.updates {
		for _, row := range plan.rows {
			snapshots[row.id]++
		}
	}
	for id, count := range snapshots {
		if count != 1 {
			t.Fatalf("delegate %q snapshotted %d times, want once", id, count)
		}
	}
	if len(snapshots) > 2 {
		t.Fatalf("snapshotted %v, want only the owner and target", snapshots)
	}
	if len(wakes) != 1 {
		t.Fatalf("wakes = %d, want one for the owner receiver", len(wakes))
	}
	if err := c.wakeDeliveryReceiverAt(wakes[0].receiver, wakes[0].attentionIDs); err != nil {
		t.Fatalf("wake grouped receiver: %v", err)
	}
	if got := atomic.LoadInt32(f.notifies); got != 1 {
		t.Fatalf("owner notify count = %d, want 1 for the batch", got)
	}
}

// The root receiver is armed once for every attention ID the batch
// acknowledged, not once per receipt.
func TestDelegateAttention_PrelaunchStopBatchesRootWakeIDs(t *testing.T) {
	const receipts = 3
	f := newStrandedStopFixture(t, strandedStopOptions{updates: receipts, retryable: true, topLevel: true, realRoot: true})
	for _, delivery := range f.deliveries {
		attentionID := delegateAttentionID(delivery.deliveryID)
		content := `<delegate-notification delegate_id="dlg_target">report</delegate-notification>`
		if appended, err := f.root.appendDelegateNotificationDurably(attentionID, content); err != nil || !appended {
			t.Fatalf("append root attention %q = (%t, %v), want true", attentionID, appended, err)
		}
	}
	var notifies atomic.Int32
	f.root.notifyFunc = func() { notifies.Add(1) }
	c := f.controller
	c.mu.Lock()
	_, wakes, err := c.acknowledgeRetryableStopDeliveriesLocked(c.stop)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("acknowledge retryable stop deliveries: %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("wakes = %d, want one for the root receiver", len(wakes))
	}
	if len(wakes[0].attentionIDs) != receipts {
		t.Fatalf("root wake carries %d attention IDs, want %d", len(wakes[0].attentionIDs), receipts)
	}
	if err := c.wakeDeliveryReceiverAt(wakes[0].receiver, wakes[0].attentionIDs); err != nil {
		t.Fatalf("root wake: %v", err)
	}
	if got := notifies.Load(); got != 1 {
		t.Fatalf("root notify count = %d, want 1 for the batch", got)
	}
	f.root.attentionMu.Lock()
	armed := len(f.root.rootAttentionWakeIDs)
	f.root.attentionMu.Unlock()
	if armed != receipts {
		t.Fatalf("root armed %d attention IDs, want %d", armed, receipts)
	}
}

// A non-retryable admission is still in flight: the stop must keep waiting for
// its executor rather than acknowledging it itself.
func TestDelegateAttention_PrelaunchStopWaitsForInFlightDelivery(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1})
	if err := f.drainUntilParked(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop with an in-flight delivery = %v, want the drain to keep waiting", err)
	}
	if supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop completed with an in-flight delivery")
	}
	c := f.controller
	c.mu.Lock()
	receipt := c.deliveries[1]
	aggregate := c.durable["dlg_target"]
	c.mu.Unlock()
	if receipt == nil || receipt.retryable {
		t.Fatalf("in-flight receipt = %#v, want the non-retryable admission preserved", receipt)
	}
	if aggregate == nil || aggregate.CurrentRunOpen {
		t.Fatalf("aggregate = %#v, want the recovery generation settled while the stop waits", aggregate)
	}
	if f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatal("an in-flight delivery was acknowledged without its executor")
	}
}

// A retryable inline admission belongs to the tool reply carrying its commit;
// the stop must leave it to that reply.
func TestDelegateAttention_PrelaunchStopLeavesInlineDeliveryToReply(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, inline: true, ownerReachable: true, pendingInlineCommit: true})
	if err := f.drainUntilParked(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop with an inline delivery = %v, want the drain to keep waiting for the tool reply", err)
	}
	if supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop completed and acknowledged an inline delivery on its own")
	}
	c := f.controller
	c.mu.Lock()
	receipt := c.deliveries[1]
	c.mu.Unlock()
	if receipt == nil || !receipt.retryable || !receipt.inline {
		t.Fatalf("inline receipt = %#v, want it left retryable for its tool reply", receipt)
	}
	if f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatal("the stop acknowledged an inline delivery")
	}
}

// A commit taken into a live tool round still owns its inline receipt. The
// stop must wait for that round, not abandon the delivery as lost; when the
// round completes, the acknowledgment lands and the stop finishes.
func TestDelegateAttention_PrelaunchStopWaitsForTakenInlineCommit(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 1, inline: true, ownerReachable: true, pendingInlineCommit: true, realRoot: true,
	})
	c := f.controller
	c.mu.Lock()
	owner := c.live["dlg_owner"].runtime
	c.mu.Unlock()
	if owner == nil {
		t.Fatal("fixture owner runtime is missing")
	}
	commits := owner.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: "test-inline-call"}})
	if len(commits) != 1 {
		t.Fatalf("taken inline commits = %d, want 1", len(commits))
	}
	if err := f.drainUntilParked(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop with a taken inline commit = %v, want the drain to keep waiting", err)
	}
	if supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop completed while its inline commit was still in the tool round")
	}
	if _, err := commits[0].commit.Complete(true); err != nil {
		t.Fatalf("complete the taken inline commit: %v", err)
	}
	if err := f.controller.drainStop(context.Background(), f.controller.stopForResult(f.stop), nil); err != nil {
		t.Fatalf("stop after the taken inline commit was acknowledged = %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop did not complete after the taken inline commit was acknowledged")
	}
	if !f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("taken inline delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
}

// An inline receipt whose owner can no longer answer it -- the owning session
// is gone and no tool reply remains -- cannot be completed. The stop abandons
// it and records the lost result, so the stop can finish instead of waiting
// forever.
func TestDelegateAttention_PrelaunchStopAbandonsInlineReceiptWithLostCommit(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, inline: true, realRoot: true})
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("stop with a lost inline commit = %v, want the abandoned receipt to settle the stop", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop did not complete after abandoning the inline receipt")
	}
	c := f.controller
	c.mu.Lock()
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after abandoning the inline receipt = %d, want 0", receipts)
	}
	stored, err := delegatestore.ReadEvents(f.storePath)
	if err != nil {
		t.Fatalf("read delegate events: %v", err)
	}
	stopCompleted := false
	for _, event := range stored {
		if event.Kind == delegatestore.EventDelegateSubtreeStopCompleted {
			stopCompleted = true
		}
		if event.Kind == delegatestore.EventDelegateDeliveryAcknowledged && event.DeliveryAcknowledged != nil &&
			event.DeliveryAcknowledged.DeliveryID == f.deliveries[0].deliveryID && !stopCompleted {
			t.Fatalf("the inline receipt %q was acknowledged before the stop completed", f.deliveries[0].deliveryID)
		}
	}
	found := false
	for _, warning := range drainSessionWarnings(f.root) {
		if warning.Code == events.WarningCodeDelegateDeliveryResultLost && warning.DelegateID == "dlg_target" {
			found = true
		}
	}
	if !found {
		t.Fatal("the abandoned inline receipt produced no lost-result warning")
	}
}

// A retryable inline receipt's result is already in the caller's tool round;
// only its store acknowledgment failed. The stop retries that acknowledgment
// rather than reporting a lost result or replaying the pending delivery.
func TestDelegateAttention_PrelaunchStopRetriesInlineAcknowledgment(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, inline: true, topLevel: true, realRoot: true})
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("stop with a retryable inline delivery = %v, want the retried acknowledgment to settle the stop", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop did not complete after retrying the inline acknowledgment")
	}
	c := f.controller
	c.mu.Lock()
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after retrying the inline acknowledgment = %d, want 0", receipts)
	}
	if !f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("retryable inline delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
	for _, warning := range drainSessionWarnings(f.root) {
		if warning.Code == events.WarningCodeDelegateDeliveryResultLost {
			t.Fatalf("retryable inline delivery produced a lost-result warning: %#v", warning)
		}
	}
}

// A caller-committed inline receipt already persisted its result in the
// caller's tool round. Its store acknowledgment is still owed, so the stop
// retries it like any other receipt instead of reporting a lost result.
func TestDelegateAttention_PrelaunchStopAcknowledgesCallerCommittedInlineDelivery(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 1, retryable: true, inline: true, callerCommitted: true, topLevel: true, realRoot: true,
	})
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("stop with a caller-committed inline delivery = %v, want the retried acknowledgment to settle the stop", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop did not complete after retrying the caller-committed inline receipt")
	}
	c := f.controller
	c.mu.Lock()
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after acknowledging the caller-committed inline receipt = %d, want 0", receipts)
	}
	if !f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("caller-committed inline delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
	for _, warning := range drainSessionWarnings(f.root) {
		if warning.Code == events.WarningCodeDelegateDeliveryResultLost {
			t.Fatalf("caller-committed inline delivery produced a lost-result warning: %#v", warning)
		}
	}
}

// The retried acknowledgment must wake the owner exactly as a normal delivery
// commit does.
func TestDelegateAttention_PrelaunchStopWakesRetriedDeliveryOwner(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, ownerReachable: true})
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("prelaunch stop waited for the stranded delivery acknowledgment: %v", err)
	}
	if got := atomic.LoadInt32(f.notifies); got != 1 {
		t.Fatalf("owner wake count = %d, want 1 after the retried acknowledgment", got)
	}
	attentionID := delegateAttentionID(f.deliveries[0].deliveryID)
	f.controller.mu.Lock()
	_, noted := f.controller.delegateAttentionWakeIDsLocked("dlg_owner")[attentionID]
	f.controller.mu.Unlock()
	if !noted {
		t.Fatalf("owner attention %q was not recorded for the retried acknowledgment", attentionID)
	}
}

// A tracked receipt whose pending head moved on is dropped, not retried
// forever, and it must not fabricate an acknowledgment.
func TestDelegateAttention_PrelaunchStopDropsStaleDeliveryReceipt(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, staleReceipt: true})
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("prelaunch stop waited for a stale delivery receipt: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete with a stale receipt")
	}
	c := f.controller
	c.mu.Lock()
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after the stale receipt = %d, want 0", receipts)
	}
	if f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("stale receipt %q produced an acknowledgment", f.deliveries[0].deliveryID)
	}
}

// A transient acknowledgment append failure must park the stop drain and retry
// once the append succeeds, without orphaning the earlier retry's claim or the
// inline waiter that claim took from the replay plan.
func TestDelegateAttention_PrelaunchStopRetriesAfterTransientAckFailure(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 2, retryable: true, topLevel: true, realRoot: true, otherPending: true, otherWaiter: true,
	})
	c := f.controller
	var failed atomic.Bool
	fault := func(events []delegatestore.Event) error {
		if !delegateEventsAcknowledgeDelivery(events, f.deliveries[1].deliveryID) {
			return nil
		}
		failed.Store(true)
		return errors.New("test: transient acknowledgment append failure")
	}
	c.appendFault = fault
	parked := make(chan struct{})
	var parkOnce sync.Once
	waitHook := func() {
		if failed.Load() {
			parkOnce.Do(func() { close(parked) })
		}
	}
	savedWait := observeDelegateStopWait.Load()
	observeDelegateStopWait.Store(&waitHook)
	defer observeDelegateStopWait.Store(savedWait)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.drainStop(ctx, c.stopForResult(f.stop), f.root) }()
	select {
	case <-parked:
	case err := <-done:
		t.Fatalf("drain exited on the transient acknowledgment failure: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not park after the transient acknowledgment failure")
	}
	c.mu.Lock()
	claims := len(c.deliveryClaims)
	first := c.deliveries[f.deliveries[0].processID]
	second := c.deliveries[f.deliveries[1].processID]
	c.mu.Unlock()
	if claims != 0 {
		t.Fatalf("transient acknowledgment failure orphaned %d delivery claim(s)", claims)
	}
	if first != nil {
		t.Fatal("the first acknowledgment did not land")
	}
	if second == nil || !second.retryable {
		t.Fatalf("second receipt = %#v, want it left retryable", second)
	}
	if f.otherWaiter == nil {
		t.Fatal("fixture did not register the replay waiter")
	}
	var resolution delegateInlineResolution
	awaitWithin(t, 2*time.Second, "dropped replay waiter resolution", func() {
		resolution = <-f.otherWaiter.resolution
	})
	if !resolution.fallback {
		t.Fatalf("dropped replay waiter resolution = %#v, want the fallback", resolution)
	}
	c.mu.Lock()
	c.appendFault = nil
	c.mu.Unlock()
	var drainErr error
	awaitWithin(t, 5*time.Second, "prelaunch stop finishing after the append recovered", func() {
		drainErr = <-done
	})
	if drainErr != nil {
		t.Fatalf("prelaunch stop did not finish after the append recovered: %v", drainErr)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete after the retry")
	}
	acknowledged := f.acknowledged(t)
	for _, token := range f.deliveries {
		if !acknowledged[token.deliveryID] {
			t.Fatalf("delivery %q has no durable acknowledgment after the retry", token.deliveryID)
		}
	}
	if !acknowledged[delegatetree.DeliveryID("dlg_other", 1)] {
		t.Fatalf("replayed delivery %q has no durable acknowledgment", delegatetree.DeliveryID("dlg_other", 1))
	}
}

// A closed store makes the stop's acknowledgment retry permanent: production
// never swaps c.store, so the drain must return the error rather than poll the
// same failure until its context expires.
func TestDelegateAttention_PrelaunchStopReturnsClosedStoreAckError(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 2, retryable: true, topLevel: true, realRoot: true})
	c := f.controller
	var closeOnce sync.Once
	c.appendFault = func(events []delegatestore.Event) error {
		if delegateEventsAcknowledgeDelivery(events, f.deliveries[1].deliveryID) {
			closeOnce.Do(func() {
				if err := c.store.Close(); err != nil {
					t.Errorf("close delegate store before the second acknowledgment: %v", err)
				}
			})
		}
		return nil
	}
	err := f.drain(t, 2*time.Second)
	if !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("stop drain error = %v, want the permanent closed-store error", err)
	}
	if supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop completed despite the permanent acknowledgment failure")
	}
	f.requireNoRetryArmed(t)
	c.mu.Lock()
	second := c.deliveries[f.deliveries[1].processID]
	c.mu.Unlock()
	if second == nil || !second.retryable {
		t.Fatalf("second receipt = %#v, want it left retryable", second)
	}
}

// Every failed acknowledgment attempt gives back the progress token it queued
// before parking, even when an earlier failure already armed the retry timer.
// A token left queued would spin the drain through a full reconcile until the
// armed timer fired.
func TestDelegateAttention_RearmDrainsProgressWhenRetryAlreadyArmed(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	stop := &delegateStopState{progress: make(chan struct{}, 1), retryArmed: true}
	stop.progress <- struct{}{}
	c.rearmStopDeliveryRetryLocked(stop)
	select {
	case <-stop.progress:
		t.Fatal("rearm left the failed attempt's progress token queued")
	default:
	}
}

// A wake failure is best effort: it must not drop the reconcile batch's plans,
// so the stop still completes and the replayed delivery is acknowledged. Only
// the batch's own post-ack wake fails here; the replayed delivery's wake must
// reach the root normally.
func TestDelegateAttention_PrelaunchStopSurvivesDeliveryWakeFailure(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 1, retryable: true, topLevel: true, realRoot: true, otherPending: true,
	})
	if f.root == nil {
		t.Fatal("fixture did not create the root runtime")
	}
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	var armCalls atomic.Int32
	updateSessionTestConfig(f.root, func(cfg *testConfig) {
		cfg.delegateAttentionArmFault = func() error {
			if armCalls.Add(1) == 1 {
				return errors.New("test: root arm refused")
			}
			return nil
		}
	})
	if err := f.drain(t, 3*time.Second); err != nil {
		t.Fatalf("prelaunch stop did not survive the delivery wake failure: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete after the wake failure")
	}
	acknowledged := f.acknowledged(t)
	if !acknowledged[f.deliveries[0].deliveryID] {
		t.Fatalf("delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
	if !acknowledged[delegatetree.DeliveryID("dlg_other", 1)] {
		t.Fatalf("replayed delivery %q has no durable acknowledgment", delegatetree.DeliveryID("dlg_other", 1))
	}
	if len(drainSessionWarnings(f.root)) == 0 {
		t.Fatal("wake failure produced no warning on the root")
	}
}

// A real root executes the retry's plans: the replayed delivery is written and
// acknowledged, not merely planned.
func TestDelegateAttention_PrelaunchStopExecutesRetryPlans(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 1, retryable: true, topLevel: true, realRoot: true, otherPending: true,
	})
	if err := f.drain(t, 3*time.Second); err != nil {
		t.Fatalf("prelaunch stop waited for the stranded delivery acknowledgment: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete")
	}
	acknowledged := f.acknowledged(t)
	if !acknowledged[f.deliveries[0].deliveryID] {
		t.Fatalf("delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
	if !acknowledged[delegatetree.DeliveryID("dlg_other", 1)] {
		t.Fatalf("replayed delivery %q has no durable acknowledgment", delegatetree.DeliveryID("dlg_other", 1))
	}
	f.controller.mu.Lock()
	pending := len(f.controller.durable["dlg_other"].PendingDeliveries)
	f.controller.mu.Unlock()
	if pending != 0 {
		t.Fatalf("replayed delivery still pending after the stop: %d", pending)
	}
}

// The shared wake helper covers the root arm, the cold notifier, and the
// typed-nil root runtime.
func TestDelegateAttention_WakeDeliveryReceiverBranches(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	var notified atomic.Int32
	root := &Session{id: c.rootSessionID, stateDir: c.stateDir, delegateController: c}
	root.notifyFunc = func() { notified.Add(1) }
	c.mu.Lock()
	c.rootRuntime = root
	c.mu.Unlock()
	if err := c.wakeDeliveryReceiverAt(root, []string{"delegate:missing"}); err != nil {
		t.Fatalf("root receiver wake: %v", err)
	}
	if err := c.wakeDeliveryReceiverAt(coldDelegateDeliveryReceiver{}, []string{"delegate:missing"}); err != nil {
		t.Fatalf("cold receiver wake: %v", err)
	}
	if got := notified.Load(); got != 1 {
		t.Fatalf("root wake count = %d, want 1 from the cold receiver", got)
	}
	var typedNil *Session
	if err := c.wakeDeliveryReceiverAt(typedNil, []string{"delegate:missing"}); err != nil {
		t.Fatalf("typed-nil root wake: %v", err)
	}
}

// A wake failure is best effort: it is logged, and it must not be returned as
// the reconciliation's error because that would drop the ack's plans.
func TestDelegateAttention_ReportsDeliveryWakeErrors(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: c.rootSessionID, stateDir: c.stateDir, delegateController: c, stream: newEventStream(1)}
	c.rootRuntime = root
	c.reportDelegateWakeError(errors.New("wake failed"))
	event := <-root.Events()
	warning, ok := event.Data.(events.WarningData)
	if event.Kind != events.EventWarning || !ok || warning.Message == "" {
		t.Fatalf("wake failure event = %#v, want a warning", event)
	}
}

// A failed stop-tracked acknowledgment must wake a parked drain to retry it.
func TestDelegateAttention_FailedStopDeliveryAckSignalsStopProgress(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true})
	c := f.controller
	c.mu.Lock()
	select {
	case <-c.stop.progress:
	default:
	}
	if err := c.store.Close(); err != nil {
		c.mu.Unlock()
		t.Fatalf("close delegate store: %v", err)
	}
	if _, err := c.completeDeliveryLocked(f.deliveries[0], true); err == nil {
		c.mu.Unlock()
		t.Fatal("acknowledgment after the store close succeeded")
	}
	select {
	case <-c.stop.progress:
	default:
		c.mu.Unlock()
		t.Fatal("failed stop delivery acknowledgment did not signal stop progress")
	}
	c.mu.Unlock()
}

// replaceChildTranscriptWithFS swaps a restored child's transcript writer for
// one on fs, so a send test can inject a sync fault in the start-input path.
func replaceChildTranscriptWithFS(t *testing.T, fs afero.Fs) func(*Session) {
	t.Helper()
	return func(child *Session) {
		t.Helper()
		child.mu.Lock()
		oldWriter := child.transcript
		child.mu.Unlock()
		if err := oldWriter.Close(); err != nil {
			t.Fatalf("close restored child transcript: %v", err)
		}
		writer, entries, err := transcript.OpenWriterForSessionWithFS(fs, transcriptPath(child.stateDir, child.id), child.id)
		if err != nil {
			t.Fatalf("replace child transcript: %v", err)
		}
		child.attachTranscript(writer, transcript.EntriesOf(entries))
	}
}

// A send that fails before launchSubagentRun owns no runner, so the failed send
// itself must not reach the provider. Releasing its committed start re-drives
// the child, and that re-drive can launch a notification or attention turn
// which calls the provider on its own goroutine. The total request count after
// the send therefore does not witness the failed send: sample the count at the
// rollback boundary, after every failed-send step and before the rollback
// releases the claim and re-drives the child, and require zero there. The
// re-drive's own notification turn reaches the provider after that sample, and
// the failed send's input never appears in a request, so the test also proves
// it distinguishes the two.
//
// Regression for the provider-count arm of #4844.
func TestDelegateAttention_PrelaunchFailedSendDoesNotReachProvider(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	fs := newAttentionFailNextSyncFS()
	var atRollback int
	var redrivenChild string
	root.cfg.testOnly.delegateSendRollbackBeforeRedrive = func(childSessionID string) {
		atRollback = len(fixture.adapter.Requests())
		redrivenChild = childSessionID
	}
	replaceTranscript := replaceChildTranscriptWithFS(t, fs)
	root.delegateRestoreBeforeSideEffects = func(child *Session) {
		replaceTranscript(child)
		child.cfg.testOnly.delegateInitialInputAppend = func(*Session) {
			// Fail the input write's own fsync, before launchSubagentRun. The
			// failure batch that closes the generation appends to the store,
			// which stays open.
			fs.failNextSync()
		}
	}

	const input = "start successor"
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, input, 0)
	if outcome.result.Err == nil || !errors.Is(outcome.result.Err, errInjectedAttentionFailNextSync) {
		t.Fatalf("prelaunch send = %#v, want the injected input-write failure", outcome.result)
	}
	if redrivenChild != fixture.childID {
		t.Fatalf("failed send re-drove child %q, want %q", redrivenChild, fixture.childID)
	}
	if atRollback != 0 {
		t.Fatalf("prelaunch failed send reached provider %d times before its re-drive", atRollback)
	}
	root.sendersWG.Wait()
	requests := fixture.adapter.Requests()
	if len(requests) == 0 {
		t.Fatal("re-driven notification turn reached provider 0 times; the test cannot distinguish the failed send from the notification turn")
	}
	for _, request := range requests {
		for _, message := range request.Messages {
			if strings.Contains(message.Text(), input) {
				t.Fatalf("failed send's input reached the provider: %q", message.Text())
			}
		}
	}
}

// Once the start is committed and its input durable, an ack-only delivery
// failure is requeued and warned about instead of failing the start or latching
// finalization recovery. The stop repair stays the backstop for durable states.
func TestDelegateAttention_StartDeliveryReplayFailureDoesNotFailCommittedStart(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	c := root.delegateController
	seedDelegateControllerIdle(t, c, "dlg_nested_source", fixture.delegateID)
	seedDelegateControllerDelivery(t, c, "dlg_nested_source")
	fs := newAttentionFailNextSyncFS()
	replaceTranscript := replaceChildTranscriptWithFS(t, fs)
	root.delegateRestoreBeforeSideEffects = func(child *Session) {
		replaceTranscript(child)
		child.cfg.testOnly.delegateInitialInputAppend = func(*Session) {
			// The input write and the notification write land; closing the store
			// on the notification's sync leaves only the acknowledgment append to
			// fail.
			fs.succeedSyncAfter(1, func() {
				if err := c.store.Close(); err != nil {
					t.Errorf("close delegate store at delivery acknowledgment: %v", err)
				}
			})
		}
	}

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start successor", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("committed start with an ack-only delivery failure = %#v, want the start to continue", outcome.result)
	}
	warnings := drainSessionWarnings(root)
	foundWarning := false
	for _, warning := range warnings {
		if warning.Code == events.WarningCodeDelegateStartDeliveryReplay {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("committed start warnings = %#v, want code %q", warnings, events.WarningCodeDelegateStartDeliveryReplay)
	}
	reopened, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("reopen delegate store: %v", err)
	}
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
	stop, cancelPlan, _, err := c.StopSubtree(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree after the committed start: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.drainStop(ctx, c.stopForResult(stop), root); err != nil {
		t.Fatalf("stop after the committed start: %v", err)
	}
	if !supervision.ChannelClosed(stop.done) {
		t.Fatal("stop after the committed start did not complete")
	}
	stored, err := delegatestore.ReadEvents(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("read delegate events: %v", err)
	}
	wantDelivery := delegatetree.DeliveryID("dlg_nested_source", 1)
	acknowledged := false
	for _, event := range stored {
		if event.Kind == delegatestore.EventDelegateDeliveryAcknowledged && event.DeliveryAcknowledged != nil && event.DeliveryAcknowledged.DeliveryID == wantDelivery {
			acknowledged = true
		}
	}
	if !acknowledged {
		t.Fatalf("delivery %q has no durable acknowledgment after the stop", wantDelivery)
	}
}

func TestDelegateAttention_ReachableColdOwnerRetainsAttentionAfterRestoreFailure(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 2, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_owner", "", true)
	const attentionID = "delegate:reachable-owner"
	ownerPath := transcriptPath(c.stateDir, "child-dlg_owner")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_owner", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	metaPath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_owner.meta.json")
	fresh := newAttentionRepairRoot(c.stateDir, nil)
	fresh.cfg.testOnly.delegateRestoreReadFile = func(path string) ([]byte, error) {
		if path == metaPath {
			return nil, &os.PathError{Op: "read", Path: path, Err: syscall.EIO}
		}
		return os.ReadFile(path)
	}
	if err := fresh.bootstrapDelegateResources(); err == nil {
		t.Fatal("bootstrap accepted a transient cold-owner restore inspection failure")
	}
	ownerFold, err := attentionfold.Read(ownerPath, "child-dlg_owner")
	if err != nil {
		t.Fatalf("read reachable owner attention: %v", err)
	}
	if pending := ownerFold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("reachable cold owner attention after transient failure = %#v, want retained", pending)
	}
	rootFold, err := attentionfold.Read(transcriptPath(c.stateDir, "root-session"), "root-session")
	if err != nil {
		t.Fatalf("read root attention: %v", err)
	}
	if _, escalated := rootFold.Content[attentionID]; escalated {
		t.Fatal("transient cold-owner restore failure escalated attention to root")
	}
}

func TestDelegateAttention_UnreachableOwnerTransfersToNearestReachableAncestor(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", false)
	const attentionID = "delegate:unreachable-child"
	parentPath := transcriptPath(c.stateDir, "child-dlg_parent")
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	fresh := newAttentionRepairRoot(c.stateDir, nil)
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap unreachable attention repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	parentFold, err := attentionfold.Read(parentPath, "child-dlg_parent")
	if err != nil {
		t.Fatalf("read ancestor attention: %v", err)
	}
	if pending := parentFold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) || parentFold.Content[attentionID].Text() != "attention" {
		t.Fatalf("nearest ancestor attention = pending:%#v content:%#v", pending, parentFold.Content[attentionID])
	}
	childFold, err := attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read child attention: %v", err)
	}
	if _, resolved := childFold.Resolutions[attentionID]; resolved {
		t.Fatalf("unreachable child transcript resolution = %q, want the journal to own it", childFold.Resolutions[attentionID])
	}
	fresh.delegateController.mu.Lock()
	_, sourceResolved := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionID]
	fresh.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("unreachable child attention %q was not resolved in the journal after the transfer", attentionID)
	}
	rootFold, err := attentionfold.Read(transcriptPath(c.stateDir, "root-session"), "root-session")
	if err != nil {
		t.Fatalf("read root attention: %v", err)
	}
	if _, present := rootFold.Content[attentionID]; present {
		t.Fatal("attention skipped the nearest reachable delegate ancestor")
	}
}

func TestDelegateAttention_TransferFsyncsAncestorWithoutWritingSource(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", false)
	const attentionID = "delegate:ordered-transfer"
	parentPath := transcriptPath(c.stateDir, "child-dlg_parent")
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	fs := newAttentionPathOrderFS()
	fresh := newAttentionRepairRoot(c.stateDir, nil)
	fresh.cfg.testOnly.delegateAttentionOpenWriter = func(path, expectedSessionID string) (*transcript.Writer, []transcript.Entry, error) {
		return transcript.OpenWriterForSessionWithFS(fs, path, expectedSessionID)
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap ordered attention repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	paths := fs.syncedPaths()
	parentIndex, childIndex := pathIndex(paths, parentPath), pathIndex(paths, childPath)
	if parentIndex < 0 || childIndex >= 0 {
		t.Fatalf("attention repair fsync paths = %#v, want only durable ancestor %q with the source left unwritten", paths, parentPath)
	}
	fresh.delegateController.mu.Lock()
	_, sourceResolved := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionID]
	fresh.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("transferred attention %q was not resolved in the journal", attentionID)
	}
}

func TestDelegateAttention_ConsumedEntryIsNeverEscalated(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", false)
	const attentionID = "delegate:already-consumed"
	parentPath := transcriptPath(c.stateDir, "child-dlg_parent")
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	appendColdAttentionResolutionMarker(t, childPath, "child-dlg_child", attentionID, attentionfold.Consumed, 0)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	fresh := newAttentionRepairRoot(c.stateDir, nil)
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap consumed attention repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	parentFold, err := attentionfold.Read(parentPath, "child-dlg_parent")
	if err != nil {
		t.Fatalf("read ancestor attention: %v", err)
	}
	if _, present := parentFold.Content[attentionID]; present {
		t.Fatal("consumed child attention was escalated")
	}
	childFold, err := attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read consumed child attention: %v", err)
	}
	if got := childFold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("consumed child resolution changed to %q", got)
	}
}

func TestDelegateAttention_StartupRepairUsesNoProvider(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 2, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "", false)
	const attentionID = "delegate:provider-free-transfer"
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	rootPath := transcriptPath(c.stateDir, "root-session")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	client := llm.NewClient()
	client.Register(&delegateAttentionPanicProvider{})
	fresh := newAttentionRepairRoot(c.stateDir, client)
	fresh.cfg.testOnly.sessionInitFault = func(point string) error {
		panic("startup attention repair constructed a Session at " + point)
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("provider-free startup attention repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	rootFold, err := attentionfold.Read(rootPath, "root-session")
	if err != nil {
		t.Fatalf("read root attention: %v", err)
	}
	if pending := rootFold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("provider-free root transfer = %#v, want %q", pending, attentionID)
	}
	childFold, err := attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read child attention: %v", err)
	}
	if _, resolved := childFold.Resolutions[attentionID]; resolved {
		t.Fatalf("provider-free child transcript resolution = %q, want the journal to own it", childFold.Resolutions[attentionID])
	}
	fresh.delegateController.mu.Lock()
	_, sourceResolved := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionID]
	fresh.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("provider-free child attention %q was not resolved in the journal", attentionID)
	}
}

func seedStableAttentionRepairDelegate(t *testing.T, c *delegateTreeController, id, parentID string, reachable bool) {
	t.Helper()
	event := delegateControllerCreatedEvent(id, parentID)
	event.Created.Descriptor.ResolvedProfileID = "openai"
	event.Created.Descriptor.ResolvedModel = "gpt-5.2"
	c.mu.Lock()
	_, err := c.appendLocked(event)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed attention repair delegate %s: %v", id, err)
	}
	if !reachable {
		return
	}
	parentSessionID := "root-session"
	if parentID != "" {
		parentSessionID = "child-" + parentID
	}
	if err := schema.SaveSessionMeta(c.stateDir, schema.SessionMeta{
		ID:              "child-" + id,
		ParentSessionID: parentSessionID,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
	}); err != nil {
		t.Fatalf("save reachable delegate metadata %s: %v", id, err)
	}
}

func copyDelegateJournalForBootstrap(t *testing.T, c *delegateTreeController, sourcePath string) {
	t.Helper()
	raw, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close delegate journal: %v", err)
	}
	destination := filepath.Join(jobsDir(c.stateDir, "root-session"), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		t.Fatalf("create bootstrap delegate directory: %v", err)
	}
	if err := os.WriteFile(destination, raw, 0o644); err != nil {
		t.Fatalf("write bootstrap delegate journal: %v", err)
	}
}

func newAttentionRepairRoot(stateDir string, client *llm.Client) *Session {
	return &Session{
		id:       "root-session",
		stateDir: stateDir,
		client:   client,
		state:    SessionIdle,
		cfg: SessionConfig{
			StateDir:                   stateDir,
			MaxConcurrentDelegateTurns: 4,
		},
	}
}

type attentionPathOrderFS struct {
	afero.Fs
	mu    sync.Mutex
	paths []string
}

func newAttentionPathOrderFS() *attentionPathOrderFS {
	return &attentionPathOrderFS{Fs: afero.NewOsFs()}
}

func (fs *attentionPathOrderFS) Create(name string) (afero.File, error) {
	file, err := fs.Fs.Create(name)
	if err != nil {
		return nil, err
	}
	return &attentionPathOrderFile{File: file, fs: fs, path: filepath.Clean(name)}, nil
}

func (fs *attentionPathOrderFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &attentionPathOrderFile{File: file, fs: fs, path: filepath.Clean(name)}, nil
}

func (fs *attentionPathOrderFS) syncedPaths() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]string(nil), fs.paths...)
}

type attentionPathOrderFile struct {
	afero.File
	fs   *attentionPathOrderFS
	path string
}

func (file *attentionPathOrderFile) Sync() error {
	if err := file.File.Sync(); err != nil {
		return err
	}
	file.fs.mu.Lock()
	file.fs.paths = append(file.fs.paths, file.path)
	file.fs.mu.Unlock()
	return nil
}

func pathIndex(paths []string, want string) int {
	want = filepath.Clean(want)
	for index, path := range paths {
		if filepath.Clean(path) == want {
			return index
		}
	}
	return -1
}
