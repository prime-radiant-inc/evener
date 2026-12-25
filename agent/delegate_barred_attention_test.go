package agent

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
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
	fixture := newConfiguredOwedNewsFixture(t, func(d *delegatestore.Descriptor) {
		d.ToolNameCeiling = append(d.ToolNameCeiling, "delegate")
		d.DelegationAllowance = 1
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

func (h *barredHelper) requireRest(t *testing.T, d time.Duration) {
	t.Helper()
	asked, calls := h.asked.Load(), h.calls.Load()
	if turns := h.pass(t, d); turns != 0 || h.asked.Load() != asked || h.calls.Load() != calls {
		t.Fatalf("in %s the conversation began %d turns and asked the model %d times, its helper %d times; want rest", d, turns, h.calls.Load()-calls, h.asked.Load()-asked)
	}
	if state := h.WireState(); state != string(SessionIdle) {
		t.Fatalf("the conversation is %q, want idle", state)
	}
	if !h.owesNews() {
		t.Fatal("the news the helper never dealt with is gone")
	}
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
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "nested", Name: "delegate", Type: "function", Arguments: json.RawMessage(`{"prompt":"` + nestedWork + `","delegation_allowance":0}`)}), nil
		case 1:
			<-h.nested
			close(h.fail)
			<-h.reported
			h.full.Store(true)
		}
		return answerHelper(h, call)
	})
	owedReports := func() (owed int) {
		h.delegateController.mu.Lock()
		defer h.delegateController.mu.Unlock()
		for _, aggregate := range h.delegateController.durable {
			owed += len(aggregate.PendingDeliveries)
		}
		return owed
	}
	h.requireRest(t, time.Minute)
	if owedReports() == 0 {
		t.Fatal("the full disk refused no report")
	}

	h.full.Store(false)
	h.pass(t, time.Minute)
	if h.owesNews() || owedReports() != 0 {
		t.Fatalf("with room on the disk the helper still owes its news: %t; reports still owed: %d", h.owesNews(), owedReports())
	}
	h.requireIdle(t)
}
