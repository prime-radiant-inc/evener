package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
)

type recordedKick struct {
	input string
	kind  agent.EntryKind
}

// scriptedKickProcessor records what the loop hands it and answers with a
// fixed output and error. When timer is set it fires that channel while a
// kick is being processed, so the loop sees an expired wait and an empty kick
// queue on its next turn, in that order, every run.
type scriptedKickProcessor struct {
	out   string
	err   error
	timer chan<- time.Time
	got   []recordedKick
}

func (p *scriptedKickProcessor) ProcessInputKind(_ context.Context, input string, _ []agent.ImageAttachment, kind agent.EntryKind) (string, error) {
	p.got = append(p.got, recordedKick{input: input, kind: kind})
	if p.timer != nil {
		p.timer <- time.Time{}
	}
	return p.out, p.err
}

func TestLiveKickSubmittersQueueTheKickKinds(t *testing.T) {
	kicks := make(chan liveKick, 2)
	liveKickSubmitter(kicks)("continue")
	liveNotifySubmitter(kicks)()

	if got := <-kicks; got.kind != agent.EntryContinuation || got.input != "continue" {
		t.Fatalf("first kick = %+v, want a continuation carrying the prompt", got)
	}
	if got := <-kicks; got.kind != agent.EntryNotification || got.input != "" {
		t.Fatalf("second kick = %+v, want an empty notification", got)
	}
}

func TestLiveKickSubmitterDropsKicksWhenTheQueueIsFull(t *testing.T) {
	kicks := make(chan liveKick, 1)
	submit := liveKickSubmitter(kicks)
	submit("first")
	done := make(chan struct{})
	go func() {
		submit("second")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("submitting to a full queue blocked the session")
	}
	if got := <-kicks; got.input != "first" {
		t.Fatalf("kept kick = %+v, want the first", got)
	}
	if len(kicks) != 0 {
		t.Fatalf("queue holds %d kicks after the drop, want none", len(kicks))
	}
}

func TestRunLiveKickLoopEndsWhenTheWaitExpires(t *testing.T) {
	timer := make(chan time.Time, 1)
	timer <- time.Time{}
	proc := &scriptedKickProcessor{}
	var stdout bytes.Buffer
	if err := runLiveKickLoop(context.Background(), timer, make(chan liveKick), proc, &stdout); err != nil {
		t.Fatalf("runLiveKickLoop = %v, want nil when the wait expires", err)
	}
	if len(proc.got) != 0 || stdout.Len() != 0 {
		t.Fatalf("processed %v and wrote %q with no kick queued", proc.got, stdout.String())
	}
}

func TestRunLiveKickLoopReturnsTheContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runLiveKickLoop(ctx, make(chan time.Time), make(chan liveKick), &scriptedKickProcessor{}, &bytes.Buffer{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runLiveKickLoop = %v, want context.Canceled", err)
	}
}

func TestRunLiveKickLoopProcessesAKickAndKeepsItsOutput(t *testing.T) {
	timer := make(chan time.Time, 1)
	kicks := make(chan liveKick, 1)
	kicks <- liveKick{kind: agent.EntryContinuation, input: "go on"}
	proc := &scriptedKickProcessor{out: "continued", timer: timer}
	var stdout bytes.Buffer
	if err := runLiveKickLoop(context.Background(), timer, kicks, proc, &stdout); err != nil {
		t.Fatalf("runLiveKickLoop = %v, want nil", err)
	}
	if len(proc.got) != 1 || proc.got[0] != (recordedKick{input: "go on", kind: agent.EntryContinuation}) {
		t.Fatalf("processed %v, want the queued kick with its kind", proc.got)
	}
	if got := stdout.String(); got != "continued\n" {
		t.Fatalf("stdout = %q, want the kick output on its own line", got)
	}
}

func TestRunLiveKickLoopStopsOnAProcessingErrorAfterKeepingItsOutput(t *testing.T) {
	kicks := make(chan liveKick, 2)
	kicks <- liveKick{input: "one"}
	kicks <- liveKick{input: "two"}
	want := errors.New("kick failed")
	proc := &scriptedKickProcessor{out: "partial", err: want}
	var stdout bytes.Buffer
	err := runLiveKickLoop(context.Background(), make(chan time.Time), kicks, proc, &stdout)
	if !errors.Is(err, want) {
		t.Fatalf("runLiveKickLoop = %v, want the processing error", err)
	}
	if len(proc.got) != 1 {
		t.Fatalf("processed %d kicks, want the loop to stop at the first failure", len(proc.got))
	}
	if !strings.Contains(stdout.String(), "partial") {
		t.Fatalf("stdout = %q, want the output produced before the error", stdout.String())
	}
}
