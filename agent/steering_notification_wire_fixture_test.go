package agent

// The daemon wakes a session with notification frames — <delegate-notification>
// for a subagent's report or quiet watchdog, <job-notification> for a
// background job or watch — appended as steering turns. Both clients parse
// those frames out of the steering item's text, and a parser tested against
// hand-built frames pins a shape the daemon may never send: the web's
// delegate parser read status/description/excerpt markup that
// delegateNotificationContent never writes, so every real subagent report
// rendered as an empty card, with a green suite the whole time.
//
// This test is the corpus that closes that gap. Every case builds its frame
// with the real producer (delegateNotificationContent over the packet
// delegateFinishFromRun settles, delegateQuietAttentionContent,
// formatJobNotificationBlock), wraps it in a steering turn the way the
// producers append it, and projects that turn through apptranscript the way
// history reaches the wire. The AppWire package's steeringNotifications tests
// and the phone's transcript row tests read the file this test pins.
//
// Regenerate after an intentional frame change with `make fuzz-goldens`
// (wire_fixture_test.go).

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// notificationWireFixturePath is the committed corpus both clients read.
const notificationWireFixturePath = "testdata/notificationwire/steering.json"

type notificationWireFixture struct {
	Case string             `json:"case"`
	Note string             `json:"note"`
	Item appwire.ThreadItem `json:"item"`
}

func notificationWireDelegateFrame(t *testing.T, delegateID, name string, inputs delegateTerminalRunInputs) string {
	t.Helper()
	return notificationWireBarePacketFrame(t, delegateID, name, *delegateFinishFromRun(inputs).packet)
}

func notificationWireBarePacketFrame(t *testing.T, delegateID, name string, packet delegatestore.TerminalPacket) string {
	t.Helper()
	content, err := delegateNotificationContent(delegateDeliveryPlan{delegateID: delegateID, name: name, packet: packet})
	if err != nil {
		t.Fatalf("delegate frame %s: %v", delegateID, err)
	}
	return content
}

// notificationWireStopFrame is the frame an owner receives when a parent's
// stop ends the generation: the packet stoppedGenerationFinishEvent puts on
// the RunFinished event, from the run loop's own packet when it left one.
func notificationWireStopFrame(t *testing.T, delegateID, name string, runPacket *delegatestore.TerminalPacket) string {
	t.Helper()
	event, _ := stoppedGenerationFinishEvent(delegateLease{delegateID: delegateID, generation: 1}, runPacket, wireFixtureStart)
	return notificationWireBarePacketFrame(t, delegateID, name, *event.RunFinished.Packet)
}

func notificationWireDescriptor(name string) delegatestore.Descriptor {
	return delegatestore.Descriptor{
		Name:        name,
		Task:        "Find and fix the race between tree settle and the drain.",
		Description: name,
		AgentType:   "general-purpose",
	}
}

// notificationWireAttention is the steering turn an attention message
// appends as (delegateAttentionTurn), with its random stable turn id pinned
// so the corpus stays byte-stable.
func notificationWireAttention(attentionID, text string) schema.Turn {
	turn := delegateAttentionTurn(attentionID, llm.User(text), wireFixtureStart)
	turn.StableTurnID = "q_fixture_" + attentionID
	return turn
}

// notificationWireReminder is the job notification reminder turn a session
// appends when a background job or watch wakes it (kindedSteeringTurn).
func notificationWireReminder(blocks ...string) schema.Turn {
	turn := kindedSteeringTurn(strings.Join(blocks, "\n"), events.SteeringKindNotification, "turn_1")
	turn.Timestamp = wireFixtureStart
	return turn
}

func notificationWireReport(delegateID string) string {
	return delegateAttentionID(delegateDeliveryID(delegateID, 1))
}

func TestSteeringNotificationWireFixtures(t *testing.T) {
	t.Parallel()
	ranFor := func(minutes int) (time.Time, time.Time) {
		return wireFixtureStart, wireFixtureStart.Add(time.Duration(minutes) * time.Minute)
	}
	reportedStart, reportedEnd := ranFor(2)
	failedStart, failedEnd := ranFor(6)
	stoppedStart, stoppedEnd := ranFor(1)
	exhaustedStart, exhaustedEnd := ranFor(14)

	shell := func(jobID, intent string, status jobstore.Status, reason string, exitCode *int) jobNotification {
		return jobNotification{
			JobID:         jobID,
			JobType:       string(jobstore.JobShell),
			Intent:        intent,
			Status:        string(status),
			Reason:        reason,
			ExitCode:      exitCode,
			TranscriptRef: shellTranscriptRef(jobID),
		}
	}
	// Statuses, reasons and exit codes as job_shell.go's terminal status
	// assigns them: exit_zero, exit_nonzero, and -1 with killed_by_signal.
	shellCompleted := shell("job_7", "Run the agent tests", jobstore.StatusCompleted, "exit_zero", new(0))
	shellCompleted.OutputBytes = 41
	shellFailed := shell("job_8", "Run the tree tests under -race", jobstore.StatusCommandExitedNonzero, "exit_nonzero", new(1))
	shellHeadSample := shell("job_9", "Sample the build log", jobstore.StatusCompleted, headSampleReason, new(141))
	shellHeadSample.OutputBytes = 12
	shellFailed.Description = "Race detector pass"
	shellFailed.OutputBytes = 96
	shellStopped := shell("job_9", "Tail the hub log", jobstore.StatusStopped, "stopped_by_parent", nil)
	shellKilled := shell("job_11", "Serve the docs preview", jobstore.StatusCommandKilled, "killed_by_signal: SIGKILL", new(-1))
	shellCancelled := shell("job_12", "Rebuild the fuzz corpus", jobstore.StatusCancelled, "cancelled", nil)
	shellUnderDelegate := shell("job_10", "Run the settle tests", jobstore.StatusCompleted, "exit_zero", new(0))
	timerFired := jobNotification{
		JobType:         jobNotificationEventWatch,
		Status:          jobNotificationEventWatch,
		WatchID:         "watch_3",
		IntervalSeconds: 300,
		Terminal:        true,
		Note:            "Check whether CI finished.",
	}
	watchSend := watchSendTokenNotification("", jobstore.WatchSendState{
		Key:           jobstore.WatchSendKey{ResolvedWatchedIdentity: "job_7"},
		TriggerReason: "output_match: PASS",
		DeliveryID:    "wsd_1",
	})
	watchSend.watchSendFrame = "CI finished: 3 checks passed."
	// A job-targeted watch delivers the finished job's own identity: the
	// notification starts as the thin generic watch shape and the watch-fire
	// path stamps the completed job onto it. The watched job here exited 1.
	watchOnFailedJob := newTestJM(t).watchNotificationFromWatch(&watchConfig{watchID: "watch_1"}, shellFailed.JobID, "output_match: FAIL", nil)
	watchOnFailedJob = jobFinishedEventIdentity(watchOnFailedJob, events.JobFinishedData{
		JobID:         shellFailed.JobID,
		JobType:       shellFailed.JobType,
		Status:        shellFailed.Status,
		Reason:        shellFailed.Reason,
		ExitCode:      shellFailed.ExitCode,
		OutputBytes:   shellFailed.OutputBytes,
		TranscriptRef: shellFailed.TranscriptRef,
		Description:   shellFailed.Description,
		Intent:        shellFailed.Intent,
	})
	// The send-rail diagnostic wordings: a failed send, a dropped feed, a
	// skipped attach scan, and the runtime fallback drop. Each names a failed
	// delivery, never a trigger.
	watchSendFailed := watchSendDiagnosticNotification("watch_2", "job_7", "watch send failed: delivery_id=wd_2: child unreachable: output_match: PASS")
	watchOutputDropped := watchNotification("job_7", "output dropped: feed offset regressed from 10 to 5")
	watchAttachScanSkipped := newTestJM(t).watchNotificationFromWatch(&watchConfig{watchID: "watch_5"}, "job_7", "output_match attach scan skipped: offset outside the readable window", nil)
	watchChildUnreachable := watchSendDiagnosticNotification("watch_6", "job_7", "child unreachable: output_match: PASS")
	// The runaway guard's diagnostic drops a condition fire's notification, and
	// the restart drain's failure fallback renders a pending failed job record
	// itself, prefixed "child unreachable:"; that one is a job frame, not a
	// watch.
	watchRunawayDropped := watchSendDiagnosticNotification("watch_7", "job_7", "watch notification dropped: runaway")
	unreachableFailedChild := jobNotificationFromRecord(&jobstore.JobRecord{
		JobID:    "job_12",
		Type:     jobstore.JobShell,
		Status:   jobstore.StatusCommandExitedNonzero,
		Reason:   "exit_nonzero",
		Intent:   "Run the settle tests",
		ExitCode: new(1),
	})
	unreachableFailedChild.Reason = "child unreachable: " + unreachableFailedChild.Reason
	completedExcerpt := notificationExcerpt{text: "ok  \tprimeradiant.com/evener/agent\t12.3s", complete: true}
	failedExcerpt := notificationExcerpt{
		text:     "--- FAIL: TestTreeSettle (0.02s)\n    tree_test.go:88: drain ran before settle\nFAIL",
		complete: true,
	}
	frame := func(n jobNotification, excerpt notificationExcerpt) string {
		return formatJobNotificationBlock(n, excerpt, transcriptReaderDirect)
	}
	const entityText = `& < &lt; &amp; &amp;lt; " > ' &quot; &gt; &#39;`
	entityMessage, err := json.Marshal(entityText)
	if err != nil {
		t.Fatal(err)
	}
	entityWatch := newTestJM(t).watchNotificationFromWatch(&watchConfig{note: entityText}, "", "entity note", nil)

	cases := []struct {
		name string
		note string
		turn schema.Turn
	}{
		{
			name: "job-literal-entities",
			note: "Literal sender entities survive a real job excerpt body round trip.",
			turn: notificationWireReminder(frame(shellCompleted, notificationExcerpt{text: entityText, complete: true})),
		},
		{
			name: "delegate-update-literal-entities",
			note: "Literal sender entities survive a real delegate update body round trip, while attributes retain their full codec.",
			turn: notificationWireAttention("entity_update", notificationWireBarePacketFrame(t, "dlg_entities", entityText, delegatestore.TerminalPacket{Kind: delegatestore.PacketUpdate, Message: entityMessage})),
		},
		{
			name: "watch-note-literal-entities",
			note: "Condition watch notes pass through the central body encoder exactly once.",
			turn: notificationWireReminder(frame(entityWatch, notificationExcerpt{})),
		},
		{
			name: "delegate-reported",
			note: "A named subagent communicated its report and finished. The body is the TerminalPacket JSON; message is a JSON string.",
			turn: notificationWireAttention(notificationWireReport("dlg_1"), notificationWireDelegateFrame(t, "dlg_1", "Fix race in tree settle", delegateTerminalRunInputs{
				result:       "Done: the settle pass now waits for the drain.\n\nTests: go test ./agent/... passes.",
				communicated: true,
				descriptor:   notificationWireDescriptor("Fix race in tree settle"),
				startedAt:    reportedStart,
				endedAt:      reportedEnd,
			})),
		},
		{
			name: "delegate-failed-unnamed",
			note: "A subagent with no name failed without reporting: kind terminal_error, metadata outcome failed, and no name attribute.",
			turn: notificationWireAttention(notificationWireReport("dlg_2"), notificationWireDelegateFrame(t, "dlg_2", "", delegateTerminalRunInputs{
				runErr:     errors.New("go test exited 1 three times"),
				descriptor: notificationWireDescriptor(""),
				startedAt:  failedStart,
				endedAt:    failedEnd,
			})),
		},
		{
			name: "delegate-stopped",
			note: "A subagent the user stopped: kind terminal_error, metadata outcome cancelled.",
			turn: notificationWireAttention(notificationWireReport("dlg_3"), notificationWireDelegateFrame(t, "dlg_3", "Check drain ordering", delegateTerminalRunInputs{
				runErr:        context.Canceled,
				stoppedByUser: true,
				descriptor:    notificationWireDescriptor("Check drain ordering"),
				startedAt:     stoppedStart,
				endedAt:       stoppedEnd,
			})),
		},
		{
			name: "delegate-stopped-by-parent",
			note: "The packet a parent's stop settles when the run left none: kind terminal_error, metadata outcome stopped, reason stopped_by_parent.",
			turn: notificationWireAttention(notificationWireReport("dlg_4"), notificationWireStopFrame(t, "dlg_4", "Tail the hub log", nil)),
		},
		{
			name: "delegate-stopped-by-parent-mid-run",
			note: "A parent's stop that cancelled a run which left its own packet: the run loop's packet is carried, metadata outcome cancelled.",
			turn: notificationWireAttention(notificationWireReport("dlg_6"), notificationWireStopFrame(t, "dlg_6", "Index the docs", delegateFinishFromRun(delegateTerminalRunInputs{
				runErr:     context.Canceled,
				descriptor: notificationWireDescriptor("Index the docs"),
				startedAt:  stoppedStart,
				endedAt:    stoppedEnd,
			}).packet)),
		},
		{
			name: "delegate-exhausted",
			note: "A subagent that ran out of its turn budget: kind terminal_error, metadata outcome exhausted.",
			turn: notificationWireAttention(notificationWireReport("dlg_5"), notificationWireDelegateFrame(t, "dlg_5", "Sweep the flaky tests", delegateTerminalRunInputs{
				runErr:     &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 40},
				descriptor: notificationWireDescriptor("Sweep the flaky tests"),
				startedAt:  exhaustedStart,
				endedAt:    exhaustedEnd,
			})),
		},
		{
			name: "delegate-quiet",
			note: "The quiet watchdog: a plain-text body with no packet and no name attribute.",
			turn: notificationWireAttention(
				delegateQuietAttentionID(delegateLease{delegateID: "dlg_1", generation: 1}),
				delegateQuietAttentionContent(delegateLease{delegateID: "dlg_1", generation: 1}, delegateQuietWindow, wireFixtureStart.Add(time.Minute)),
			),
		},
		{
			name: "delegate-update",
			note: "A named subagent's mid-work update, communicate(end_turn=false): kind update, and the body is its message with \"<\" escaped.",
			turn: notificationWireAttention(
				delegateAttentionID(delegatestore.UpdateDeliveryID("dlg_1", 7)),
				notificationWireBarePacketFrame(t, "dlg_1", "Fix race in tree settle", delegatestore.TerminalPacket{
					Kind:    delegatestore.PacketUpdate,
					Message: json.RawMessage(`"Which table holds the drain cursor: tree_state or drain_log? I need it before I add the index for seq < head."`),
				}),
			),
		},
		{
			name: "job-shell-completed",
			note: "A background shell job that exited 0, with its complete output as the excerpt.",
			turn: notificationWireReminder(frame(shellCompleted, completedExcerpt)),
		},
		{
			name: "job-shell-head-sample",
			note: "A shell pipeline whose upstream producer got SIGPIPE after head delivered a complete sample; completed with raw exit 141.",
			turn: notificationWireReminder(frame(shellHeadSample, notificationExcerpt{text: "item\nitem", complete: true})),
		},
		{
			name: "job-shell-failed",
			note: "A background shell job whose command exited 1.",
			turn: notificationWireReminder(frame(shellFailed, failedExcerpt)),
		},
		{
			name: "job-shell-killed",
			note: "A background shell job whose command a signal killed.",
			turn: notificationWireReminder(frame(shellKilled, notificationExcerpt{})),
		},
		{
			name: "job-shell-cancelled",
			note: "A background shell job that was cancelled.",
			turn: notificationWireReminder(frame(shellCancelled, notificationExcerpt{})),
		},
		{
			name: "job-shell-attention",
			note: "A stable shell job a subagent started, delivered to its owner through the attention path: no steering kind.",
			turn: notificationWireAttention(stableShellAttentionID("job_10", "gen_1"), frame(shellUnderDelegate, notificationExcerpt{})),
		},
		{
			name: "job-pair",
			note: "Two notifications delivered in one steering turn, joined the way formatJobNotificationReminder joins them.",
			turn: notificationWireReminder(frame(shellStopped, notificationExcerpt{}), frame(timerFired, notificationExcerpt{})),
		},
		{
			name: "job-watch-send",
			note: "A watch's send frame delivered on its trigger.",
			turn: notificationWireReminder(frame(watchSend, notificationExcerpt{})),
		},
		{
			name: "job-watch-exit-nonzero",
			note: "A job-targeted watch delivers the finished job's own identity; the watched job exited 1, so the watch frame carries a nonzero exit.",
			turn: notificationWireReminder(frame(watchOnFailedJob, failedExcerpt)),
		},
		{
			name: "job-watch-send-failed",
			note: "A send-rail diagnostic: the watch's delivery failed, so the frame names a failure reason rather than a trigger.",
			turn: notificationWireReminder(frame(watchSendFailed, notificationExcerpt{})),
		},
		{
			name: "job-watch-output-dropped",
			note: "The feed guard dropped a watch's output, so the frame names a failed delivery.",
			turn: notificationWireReminder(frame(watchOutputDropped, notificationExcerpt{})),
		},
		{
			name: "job-watch-attach-scan-skipped",
			note: "The attach scan could not install the watch's level-trigger, so the frame names a failed delivery.",
			turn: notificationWireReminder(frame(watchAttachScanSkipped, notificationExcerpt{})),
		},
		{
			name: "job-watch-child-unreachable",
			note: "The runtime fallback drop for an unreachable child, carried on a send-rail diagnostic frame.",
			turn: notificationWireReminder(frame(watchChildUnreachable, notificationExcerpt{})),
		},
		{
			name: "job-watch-runaway-dropped",
			note: "The runaway guard dropped a condition fire's notification: a send-rail diagnostic, never a trigger.",
			turn: notificationWireReminder(frame(watchRunawayDropped, notificationExcerpt{})),
		},
		{
			name: "job-record-child-unreachable-failed",
			note: "The restart drain renders a pending failed job record itself, prefixed child unreachable: a failed job frame, not a watch.",
			turn: notificationWireReminder(frame(unreachableFailedChild, notificationExcerpt{})),
		},
	}

	got := make([]notificationWireFixture, 0, len(cases))
	for i, tc := range cases {
		items, _ := apptranscript.ProjectTurnParts("turn_1", i, tc.turn, nil, nil, nil)
		if len(items) != 1 {
			t.Fatalf("%s: projected %d items, want 1", tc.name, len(items))
		}
		got = append(got, notificationWireFixture{Case: tc.name, Note: tc.note, Item: items[0]})
	}
	checkWireFixture(t, notificationWireFixturePath, got, "the AppWire package and mobile-native tests that read it")
}
