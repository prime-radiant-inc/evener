package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// barredHelper is a conversation whose helper is owed news and whose run for
// that news failed, so automatic drives refuse the helper.
type barredHelper struct {
	*owedNewsRoot
	clock *agenttest.FakeClock
	// full refuses every write to the helper's files.
	full atomic.Bool
	// asked counts the helper's model requests that show the news.
	asked atomic.Int32
	// answer is how the model answers such a request.
	answer func(call int) (llm.Response, error)
	// nested is closed once the helper's own helper is at work, fail makes that
	// one fail, and reported is closed when its report meets the helper's turn.
	nested, fail, reported chan struct{}
	nestedOnce             sync.Once
	reportedOnce           sync.Once
}

const nestedWork = "NESTED_WORK: until it fails"

type barredHelperModel struct{ h *barredHelper }

func (m barredHelperModel) Name() string { return "openai" }

func (m barredHelperModel) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if requestContainsText(req, nestedWork) && !requestContainsText(req, owedNews) {
		m.h.nestedOnce.Do(func() { close(m.h.nested) })
		select {
		case <-m.h.fail:
			return refuseHelper(m.h, 0)
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}
	response, err := agenttest.FinalResponse("noted"), error(nil)
	if requestContainsText(req, owedNews) {
		response, err = m.h.answer(int(m.h.asked.Add(1)) - 1)
	} else {
		m.h.calls.Add(1)
	}
	response.Provider, response.Model = m.Name(), req.Model
	return response, err
}

func (m barredHelperModel) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// newBarredHelper restores a conversation that wakes its idle helper for owed
// news. full is whether the helper's disk is full when it starts to work.
func newBarredHelper(t *testing.T, full bool, answer func(h *barredHelper, call int) (llm.Response, error)) *barredHelper {
	t.Helper()
	return newBarredHelperWithRounds(t, 0, full, answer)
}

// newBarredHelperWithRounds is newBarredHelper for a helper whose runs end
// after rounds rounds of tool calls; 0 sets no limit.
func newBarredHelperWithRounds(t *testing.T, rounds int, full bool, answer func(h *barredHelper, call int) (llm.Response, error)) *barredHelper {
	t.Helper()
	fixture := newConfiguredOwedNewsFixture(t, func(d *delegatestore.Descriptor) {
		d.ToolNameCeiling = append(d.ToolNameCeiling, "delegate", "shell")
		d.DelegationAllowance = 1
		d.Config.MaxToolRoundsPerInput = rounds
	})
	h := &barredHelper{owedNewsRoot: &owedNewsRoot{fixture: fixture}, clock: agenttest.NewFakeClock(), nested: make(chan struct{}), fail: make(chan struct{}), reported: make(chan struct{})}
	h.answer = func(call int) (llm.Response, error) { return answer(h, call) }
	fixture.client = llm.NewClient()
	fixture.client.Register(barredHelperModel{h})
	fixture.profile = withTestSessionNamer(fixture.client, NewOpenAIProfile("gpt-5.2"))
	h.Session = restoreSupervisionRoot(t, fixture, h.clock)
	h.full.Store(full)
	refuse := func() error {
		if h.full.Load() {
			return syscall.ENOSPC
		}
		return nil
	}
	updateSessionTestConfig(h.Session, func(cfg *testConfig) {
		cfg.afterDelegateAttentionRestore = func(_ string, sub *subagent) {
			disk := guardedFs{Fs: afero.NewOsFs(), write: refuse}
			useTranscriptDisk(t, sub.sess, disk)
			updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
				cfg.metaFS = disk
				cfg.delegateDeliveryClassified = func(receiver *Session, deferred bool) {
					if receiver == sub.sess && deferred {
						h.reportedOnce.Do(func() { close(h.reported) })
					}
				}
				cfg.disableDelegateIdleRelease = false
				cfg.afterDelegateAttentionRestore = nil
			})
		}
	})
	h.SetNotifyFunc(func() { h.wakes.Add(1) })
	h.serveWakes(t)
	testwait.Until(t, "the failed helper's report to reach the conversation", func() bool {
		// A report that meets a running turn goes out on the paced retry.
		h.clock.Advance(jobNotificationRetryInitialDelay)
		h.serveWakes(t)
		return h.calls.Load() != 0 && h.helperRests()
	})
	return h
}

// delegateNestedWork is the helper's call that starts its own helper.
func delegateNestedWork() llm.Response {
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: "nested", Name: "delegate", Type: "function", Arguments: json.RawMessage(`{"prompt":"` + nestedWork + `","delegation_allowance":0}`)})
}

// owedReports counts the reports of helpers that no owner took yet.
func (h *barredHelper) owedReports() (owed int) {
	h.delegateController.mu.Lock()
	defer h.delegateController.mu.Unlock()
	for _, aggregate := range h.delegateController.durable {
		owed += len(aggregate.PendingDeliveries)
	}
	return owed
}

func (h *barredHelper) helperRests() bool {
	sub := h.subagents.get(h.fixture.childID)
	if sub == nil {
		return true
	}
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return !sub.running && !sub.driving && !sub.finalizing
}

// pass lets d go by and returns how many turns the conversation began.
func (h *barredHelper) pass(t *testing.T, d time.Duration) (turns int) {
	t.Helper()
	for ; d > 0; d -= jobNotificationRetryMaxDelay {
		h.clock.Advance(jobNotificationRetryMaxDelay)
		h.clock.Drain()
		if h.wakes.Load() != 0 {
			turns++
		}
		h.serveWakes(t)
		testwait.Until(t, "the helper to rest", h.helperRests)
	}
	return turns
}

// requireIdle serves the wakes still on their way and requires that the
// conversation comes to rest.
func (h *barredHelper) requireIdle(t *testing.T) {
	t.Helper()
	testwait.UntilSeen(t, "the conversation to be idle", func() (bool, string) {
		h.serveWakes(t)
		state := h.WireState()
		return state == string(SessionIdle), state
	})
}

func (h *barredHelper) owesNews() bool {
	return h.delegateController.owesDelegateAttention(h.fixture.delegateID)
}

func refuseHelper(*barredHelper, int) (llm.Response, error) {
	return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil)
}

func answerHelper(*barredHelper, int) (llm.Response, error) {
	return agenttest.FinalResponse("the helper read it"), nil
}

// requireRest lets d go by and requires that nothing happens and the news stays
// owed.
func (h *barredHelper) requireRest(t *testing.T, d time.Duration) {
	t.Helper()
	h.requireQuiet(t, d)
	if !h.owesNews() {
		t.Fatal("the news the helper never dealt with is gone")
	}
}

// requireQuiet lets d go by and requires that nothing happens.
func (h *barredHelper) requireQuiet(t *testing.T, d time.Duration) {
	t.Helper()
	asked, calls := h.asked.Load(), h.calls.Load()
	if turns := h.pass(t, d); turns != 0 || h.asked.Load() != asked || h.calls.Load() != calls {
		t.Fatalf("in %s the conversation began %d turns and asked the model %d times, its helper %d times; want rest", d, turns, h.calls.Load()-calls, h.asked.Load()-asked)
	}
	if state := h.WireState(); state != string(SessionIdle) {
		t.Fatalf("the conversation is %q, want idle", state)
	}
}

// settle lets time go by until done holds and the conversation rests.
func (h *barredHelper) settle(t *testing.T, what string, done func() bool) {
	t.Helper()
	testwait.UntilSeen(t, what, func() (bool, string) {
		h.serveWakes(t)
		state := h.WireState()
		if h.helperRests() && state == string(SessionIdle) && done() {
			return true, ""
		}
		h.clock.Advance(jobNotificationRetryInitialDelay)
		return false, fmt.Sprintf("conversation %s in %d calls, helper asked %d times, owes news: %t, reports owed: %d", state, h.calls.Load(), h.asked.Load(), h.owesNews(), h.owedReports())
	})
}

// residentHelper is the helper's runtime.
func (h *barredHelper) residentHelper(t *testing.T) *subagent {
	t.Helper()
	sub := h.subagents.get(h.fixture.childID)
	if sub == nil {
		t.Fatal("the helper's runtime is gone")
	}
	return sub
}

// A run that failed for its own sake bars its helper until someone resumes it,
// also after the helper's idle runtime is released. The conversation is told of
// the failure once and rests; the helper gets its news with the next message.
func TestHelperBarredByAFailedRunWaitsForAResume(t *testing.T) {
	t.Parallel()
	h := newBarredHelper(t, false, func(h *barredHelper, call int) (llm.Response, error) {
		if call == 0 {
			return refuseHelper(h, call)
		}
		return answerHelper(h, call)
	})
	if calls := h.calls.Load(); calls != 1 {
		t.Fatalf("the conversation was told of the failure in %d turns, want one", calls)
	}
	h.requireRest(t, time.Minute)
	if h.subagents.get(h.fixture.childID) != nil {
		t.Fatal("the helper's idle runtime was not released")
	}
	h.requireRest(t, time.Minute)

	sendAndAcknowledge(t, h.Session, h.fixture.delegateID, "go on")
	testwait.Until(t, "the resumed helper to deal with its news", func() bool { return h.helperRests() && !h.owesNews() })
	if asked := h.asked.Load(); asked != 2 {
		t.Fatalf("the model was asked about the news %d times, want a refused call and an answered one", asked)
	}
}

// A run that only a full disk ended bars its helper until the disk takes its
// records again. Until then the conversation rests, however long that takes;
// then the helper deals with its news without anyone resuming it.
func TestHelperStoppedByAFullDiskGoesOnOnceTheDiskHasRoom(t *testing.T) {
	t.Parallel()
	for name, fullFrom := range map[string]string{"before the run": "start", "during the model call": "call"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBarredHelper(t, fullFrom == "start", func(h *barredHelper, call int) (llm.Response, error) {
				if fullFrom == "call" && call == 0 {
					h.full.Store(true)
				}
				return answerHelper(h, call)
			})
			asked := h.asked.Load()
			h.requireRest(t, 2*time.Minute)

			h.full.Store(false)
			h.pass(t, 20*time.Second)
			if h.owesNews() || h.asked.Load() != asked+1 {
				t.Fatalf("with room on the disk the helper was asked %d times and still owes its news: %t; want one call that settles it", h.asked.Load()-asked, h.owesNews())
			}
			h.pass(t, time.Minute)
			h.requireIdle(t)
			if h.asked.Load() != asked+1 {
				t.Fatalf("the helper was asked about its news %d times, want once", h.asked.Load()-asked)
			}
		})
	}
}

// The full disk that ends a helper's run also refuses it the report of its own
// helper. With room on the disk the helper gets that report and its news.
func TestHelperStoppedByAFullDiskGetsTheReportTheDiskRefused(t *testing.T) {
	t.Parallel()
	h := newBarredHelper(t, false, func(h *barredHelper, call int) (llm.Response, error) {
		switch call {
		case 0:
			return delegateNestedWork(), nil
		case 1:
			<-h.nested
			close(h.fail)
			<-h.reported
			h.full.Store(true)
		}
		return answerHelper(h, call)
	})
	h.requireRest(t, time.Minute)
	if h.owedReports() == 0 {
		t.Fatal("the full disk refused no report")
	}

	h.full.Store(false)
	h.settle(t, "the helper to deal with everything it is owed", func() bool { return !h.owesNews() && h.owedReports() == 0 })
}

// A helper stopped by the disk whose runtime is released for want of room, and
// restored before the disk was looked at again, goes on all the same.
func TestHelperStoppedByAFullDiskGoesOnInARestoredRuntime(t *testing.T) {
	t.Parallel()
	h := newBarredHelper(t, false, func(h *barredHelper, call int) (llm.Response, error) {
		if call == 0 {
			h.full.Store(true)
		}
		return answerHelper(h, call)
	})
	h.requireRest(t, 20*time.Second)
	stopped := h.residentHelper(t)
	h.full.Store(false)
	h.delegateController.mu.Lock()
	h.delegateController.maxRetainedTerminal = 1
	h.delegateController.mu.Unlock()
	if err := h.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.restoreColdDelegateAttentionRuntime(h.fixture.delegateID); err != nil {
		t.Fatal(err)
	}
	restored := h.residentHelper(t)
	if restored == stopped || !restored.fatalRunGatedSnapshot() {
		t.Fatal("no new runtime took over the bar")
	}
	h.settle(t, "the helper to deal with its news", func() bool { return h.asked.Load() == 2 && !h.owesNews() })
	if h.subagents.get(h.fixture.childID) != restored {
		t.Fatal("the helper went on only after the restored runtime was released as well")
	}
}

// A message whose start the disk refuses changes nothing about the helper it was
// meant for: one the disk stopped goes on once the disk has room, and one that
// failed for its own sake waits for a message that gets through.
func TestHelperStaysBarredBehindAMessageTheDiskRefused(t *testing.T) {
	t.Parallel()
	for name, byDisk := range map[string]bool{"stopped by the disk": true, "failed for its own sake": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBarredHelper(t, false, func(h *barredHelper, call int) (llm.Response, error) {
				if call == 0 && byDisk {
					h.full.Store(true)
				} else if call == 0 {
					return refuseHelper(h, call)
				}
				return answerHelper(h, call)
			})
			h.full.Store(true)
			if outcome := (delegateRuntime{owner: h.Session}).send(tripwireCtx(t), h.fixture.delegateID, "go on", 0); outcome.result.Err == nil {
				t.Fatal("the full disk took the message")
			}
			h.settle(t, "the refused message to be over", func() bool { return h.owedReports() == 0 })
			h.requireRest(t, time.Minute)
			calls := h.calls.Load()

			h.full.Store(false)
			if !byDisk {
				h.requireRest(t, time.Minute)
				sendAndAcknowledge(t, h.Session, h.fixture.delegateID, "go on")
			}
			// The reply to a message carries the report; one that nobody waits for
			// reaches the conversation in a turn of its own.
			h.settle(t, "the helper to deal with its news and report", func() bool { return !h.owesNews() && (!byDisk || h.calls.Load() > calls) })
			h.requireQuiet(t, time.Minute)
			if h.asked.Load() != 2 {
				t.Fatalf("the helper was asked %d times, want the cut call and one that settles its news", h.asked.Load())
			}
		})
	}
}

// News that reaches a helper after its run failed is a new reason to run. Each
// piece starts it once; when that run fails as well, the conversation is told
// and the helper is barred again.
func TestNewsAfterAFailedRunResumesTheHelperOnce(t *testing.T) {
	t.Parallel()
	h := newBarredHelper(t, false, func(h *barredHelper, call int) (llm.Response, error) {
		if call < 2 {
			return refuseHelper(h, call)
		}
		return answerHelper(h, call)
	})
	calls := h.calls.Load()
	armStableSupervisionAttention(t, h.residentHelper(t), "watch:later/1", "LATER_NEWS: one")
	h.settle(t, "the conversation to hear that the next run failed too", func() bool { return h.asked.Load() == 2 && h.calls.Load() == calls+1 })
	h.requireRest(t, 20*time.Second)

	armStableSupervisionAttention(t, h.residentHelper(t), "watch:later/2", "LATER_NEWS: two")
	h.settle(t, "the helper to deal with all its news in one run", func() bool { return h.asked.Load() == 3 && h.calls.Load() == calls+2 && !h.owesNews() })
	h.requireQuiet(t, time.Minute)
}

// The report of a helper's own helper is such news.
func TestAReportAfterAFailedRunResumesTheHelper(t *testing.T) {
	t.Parallel()
	h := newBarredHelper(t, false, func(h *barredHelper, call int) (llm.Response, error) {
		switch call {
		case 0:
			return delegateNestedWork(), nil
		case 1:
			<-h.nested
			return refuseHelper(h, call)
		}
		return answerHelper(h, call)
	})
	h.requireQuiet(t, time.Minute)
	calls := h.calls.Load()

	close(h.fail)
	h.settle(t, "the helper to deal with the report in one run", func() bool {
		return h.asked.Load() == 3 && h.calls.Load() == calls+1 && !h.owesNews() && h.owedReports() == 0
	})
	h.requireQuiet(t, time.Minute)
}

// What a run was owed when it failed, and what its failure itself brings about,
// is no new reason to run.
func TestNewsFromBeforeTheFailureKeepsTheHelperBarred(t *testing.T) {
	t.Parallel()
	for _, shell := range []bool{false, true} {
		t.Run(fmt.Sprintf("a shell the failure stops=%t", shell), func(t *testing.T) {
			t.Parallel()
			h := newBarredHelper(t, false, func(h *barredHelper, call int) (llm.Response, error) {
				if call == 0 && shell {
					h.subagents.get(h.fixture.childID).sess.env = newHeldJobEnvironment(t.TempDir())
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Type: "function", Arguments: json.RawMessage(`{"command":"exec tail -f /dev/null","mode":"background"}`)}), nil
				}
				if !shell {
					armStableSupervisionAttention(t, h.subagents.get(h.fixture.childID), "watch:meanwhile/1", "MEANWHILE_NEWS")
				}
				return refuseHelper(h, call)
			})
			h.delegateController.mu.Lock()
			late := slices.ContainsFunc(h.delegateController.durable[h.fixture.delegateID].PendingAttention, func(row delegatestore.PendingAttention) bool {
				return row.AttentionID != "watch:owed-news/1"
			})
			h.delegateController.mu.Unlock()
			if !late {
				t.Fatal("the run left the helper no news besides the first")
			}
			asked := h.asked.Load()
			h.requireRest(t, time.Minute)
			if h.asked.Load() != asked {
				t.Fatal("the failure repeated by itself")
			}
		})
	}
}

// A turn the conversation starts for a helper's own notifications is no run
// with a report. Its failure reaches the conversation all the same, once.
func TestConversationHearsOfAFailedNotificationTurnOnce(t *testing.T) {
	t.Parallel()
	for name, byDisk := range map[string]bool{"stopped by the disk": true, "failed for its own sake": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newBarredHelper(t, false, func(h *barredHelper, call int) (llm.Response, error) {
				if call == 1 && byDisk {
					h.full.Store(true)
				} else if call == 1 {
					return refuseHelper(h, call)
				}
				return answerHelper(h, call)
			})
			h.requireIdle(t)
			calls := h.calls.Load()
			sub := h.residentHelper(t)
			enqueueCompletedJobNotification(t, sub.sess, "job_finished")
			sub.sess.notify()
			h.settle(t, "the conversation to hear that the notification turn failed", func() bool { return h.asked.Load() == 2 && h.calls.Load() == calls+1 })
			h.requireQuiet(t, 5*time.Second)

			h.full.Store(false)
			h.pass(t, 5*time.Second)
			enqueueCompletedJobNotification(t, sub.sess, "job_finished_later")
			sub.sess.notify()
			if !byDisk {
				sendAndAcknowledge(t, h.Session, h.fixture.delegateID, "go on")
			}
			testwait.Until(t, "the helper to work again", func() bool { return h.asked.Load() > 2 && h.helperRests() })
		})
	}
}

// A full disk that refuses a healthy helper the report of its own helper leaves
// the conversation at rest too, whether or not other news waits for the helper.
// With room on the disk the helper gets everything.
func TestConversationRestsWhileAFullDiskRefusesAHelpersReport(t *testing.T) {
	t.Parallel()
	for _, moreNews := range []bool{false, true} {
		t.Run(fmt.Sprintf("more news=%t", moreNews), func(t *testing.T) {
			t.Parallel()
			// A run that is out of calls ends and leaves its own helper at work.
			h := newBarredHelperWithRounds(t, 1, false, func(h *barredHelper, call int) (llm.Response, error) {
				if call == 0 {
					return delegateNestedWork(), nil
				}
				return answerHelper(h, call)
			})
			<-h.nested
			asked := h.asked.Load()
			sub := h.residentHelper(t)
			// A check whether the helper's worktree can go turns the news away.
			sub.mu.Lock()
			sub.disposeGated = moreNews
			sub.mu.Unlock()
			if moreNews {
				armStableSupervisionAttention(t, sub, "watch:later/1", "LATER_NEWS")
			}
			h.full.Store(true)
			close(h.fail)
			testwait.Until(t, "the disk to refuse the report", func() bool { return h.owedReports() != 0 && sub.sess.hasPendingDelegateDeliveries() })
			sub.mu.Lock()
			sub.disposeGated = false
			sub.mu.Unlock()
			calls := h.calls.Load()
			h.pass(t, 10*time.Second)
			// A wake may meet the report between two tries, but not each of them.
			if turns := h.pass(t, 2*time.Minute); turns > 3 {
				t.Fatalf("in two minutes the conversation began %d turns for a report the disk refuses", turns)
			}
			h.requireIdle(t)
			if h.owedReports() == 0 {
				t.Fatal("the full disk took the report")
			}
			if h.calls.Load() != calls || h.asked.Load() != asked {
				t.Fatal("somebody asked the model although the helper could not take the report")
			}

			h.full.Store(false)
			h.settle(t, "the helper to deal with everything it is owed", func() bool {
				return h.asked.Load() > asked && h.calls.Load() > calls && h.owedReports() == 0 && !h.owesNews()
			})
			h.requireQuiet(t, time.Minute)
		})
	}
}

// A run is the disk's to resume only if the disk is what ended it, not if the
// disk refused something besides.
func TestStoppedByDiskNamesWhatEndedTheRun(t *testing.T) {
	t.Parallel()
	refused := fmt.Errorf("record the reply: %w", refusedEntryError{error: syscall.ENOSPC})
	for name, tc := range map[string]struct {
		err  error
		disk bool
	}{
		"no failure":                         {err: nil},
		"a refused entry":                    {err: refused, disk: true},
		"a refused entry, then the cleanup":  {err: errors.Join(refused, errors.New("stop owned work")), disk: true},
		"a poisoned transcript":              {err: fmt.Errorf("append: %w", transcript.ErrWriterPoisoned), disk: true},
		"a refused settlement":               {err: errors.Join(nil, syscall.EDQUOT), disk: true},
		"a cancel, then a refused entry":     {err: errors.Join(context.Canceled, refused)},
		"a missing report, then the refusal": {err: fmt.Errorf("settle: %w", errors.Join(errBareTextWithoutResultTool, refused))},
		"the provider, then a refused entry": {err: errors.Join(fmt.Errorf("provider error: %w", llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil)), refused)},
	} {
		if got := stoppedByDisk(tc.err); got != tc.disk {
			t.Errorf("%s: stopped by the disk = %t, want %t", name, got, tc.disk)
		}
	}
}
