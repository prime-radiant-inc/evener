package appprojector

import (
	"net/http"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

func projectEvent(p *AppEventProjector, data events.EventData) []AppNotification {
	ev := events.New(data)
	ev.SessionID = "th_1"
	return p.Project(ev)
}

// An execution's start publishes the thread active naming its TurnID, and its
// end publishes it idle; an end for an execution another one replaced says
// nothing. A model retry names the running execution.
func TestProjectorPublishesExecutionsAsThreadStatus(t *testing.T) {
	p := NewAppEventProjector("th_1", "local:th_1")
	status := func(out []AppNotification) appwire.ThreadStatusChangedParams {
		t.Helper()
		if len(out) != 1 || out[0].Method != appwire.NotifyThreadStatusChanged {
			t.Fatalf("notifications = %+v, want one thread/status/changed", out)
		}
		return out[0].Params.(appwire.ThreadStatusChangedParams)
	}

	if got := status(projectEvent(p, events.ExecutionStartedData{TurnID: "t_1"})); got.Status.Type != appwire.ThreadStatusActive || got.ActiveTurnID != "t_1" {
		t.Fatalf("execution start = %+v, want active naming t_1", got)
	}
	retry := projectEvent(p, events.ModelRetryData{Attempt: 2})
	if len(retry) != 1 || retry[0].Params.(appwire.ThreadModelRetryParams).TurnID != "t_1" {
		t.Fatalf("model retry = %+v, want one naming t_1", retry)
	}
	if out := projectEvent(p, events.ExecutionEndedData{TurnID: "t_0", Status: "completed"}); len(out) != 0 {
		t.Fatalf("a replaced execution's end = %+v, want nothing", out)
	}
	if got := status(projectEvent(p, events.ExecutionEndedData{TurnID: "t_1", Status: "completed"})); got.Status.Type != appwire.ThreadStatusIdle || got.ActiveTurnID != "" {
		t.Fatalf("execution end = %+v, want idle naming no turn", got)
	}

	projectEvent(p, events.ExecutionStartedData{TurnID: "t_2"})
	end := projectEvent(p, events.SessionEndData{State: appwire.ThreadStatusIdle})
	if got := status(end); got.Status.Type != appwire.ThreadStatusIdle || got.ActiveTurnID != "" {
		t.Fatalf("session end = %+v, want idle and no running execution", got)
	}
}

// The turn a terminal status ends rides the frame as EndedTurnID, so a
// client can tell a Stop for the turn its snapshot still shows running from
// one for an older turn the snapshot already replaced. The execution's end
// names the ended turn from the event itself; a session end while one runs
// names the turn the projector still held before it cleared it — a closing
// session's own EXECUTION_ENDED may never arrive, and on the root it is
// suppressed before SESSION_END is projected, so the projector must still
// remember it.
func TestProjectorTerminalStatusNamesTheEndedTurn(t *testing.T) {
	p := NewAppEventProjector("th_1", "local:th_1")
	status := func(out []AppNotification) appwire.ThreadStatusChangedParams {
		t.Helper()
		if len(out) != 1 || out[0].Method != appwire.NotifyThreadStatusChanged {
			t.Fatalf("notifications = %+v, want one thread/status/changed", out)
		}
		return out[0].Params.(appwire.ThreadStatusChangedParams)
	}

	projectEvent(p, events.ExecutionStartedData{TurnID: "t_1"})
	if got := status(projectEvent(p, events.ExecutionEndedData{TurnID: "t_1", Status: "completed"})); got.EndedTurnID != "t_1" {
		t.Fatalf("execution end = %+v, want it to name the ended turn t_1", got)
	}

	projectEvent(p, events.ExecutionStartedData{TurnID: "t_2"})
	// No EXECUTION_ENDED arrives — the root suppresses it, and a closing
	// session stops emitting — but the session end must still name t_2.
	if got := status(projectEvent(p, events.SessionEndData{State: appwire.ThreadStatusIdle})); got.EndedTurnID != "t_2" {
		t.Fatalf("session end = %+v, want it to name the ended turn t_2", got)
	}

	// A session end after the execution's own end still names that
	// execution: the root discards the execution end's own status frame
	// (isExecutionBoundary), so when both events drain before settlement
	// the session end's frame is the only terminal word and must carry the
	// id. On a delegate, whose execution-end frame does publish, the second
	// name is inert — a client rule that requires the id to match the turn
	// its snapshot still shows running retires nothing twice.
	projectEvent(p, events.ExecutionStartedData{TurnID: "t_3"})
	projectEvent(p, events.ExecutionEndedData{TurnID: "t_3", Status: "completed"})
	if got := status(projectEvent(p, events.SessionEndData{State: appwire.ThreadStatusIdle})); got.EndedTurnID != "t_3" {
		t.Fatalf("session end after the execution ended = %+v, want it to name the ended turn t_3", got)
	}

	// An end for an execution another one replaced says nothing at all.
	projectEvent(p, events.ExecutionStartedData{TurnID: "t_4"})
	if out := projectEvent(p, events.ExecutionEndedData{TurnID: "t_0", Status: "completed"}); len(out) != 0 {
		t.Fatalf("a replaced execution's end = %+v, want nothing", out)
	}
}

// History reaches clients from recorded entries and live unrecorded state from
// the overlay: the projector emits neither, and mints no turn or item ids.
func TestProjectorEmitsNoHistory(t *testing.T) {
	p := NewAppEventProjector("th_1", "local:th_1")
	projectEvent(p, events.ExecutionStartedData{TurnID: "t_1"})
	for _, data := range []events.EventData{
		events.UserInputData{Text: "hello"},
		events.TurnStartedData{TurnID: "t_1"},
		events.GoalContinuationData{Text: "continue"},
		events.EnvironmentData{Text: "environment"},
		events.RoundStartedData{RoundID: "r_1"},
		events.AssistantTextStartData{},
		events.AssistantTextDeltaData{Delta: "text"},
		events.ReasoningSummaryDeltaData{Delta: "thinking"},
		events.AssistantTextEndData{Text: "text"},
		events.AssistantTextResetData{},
		events.CommunicatePreviewStartData{CallID: "c"},
		events.CommunicatePreviewDeltaData{CallID: "c", Delta: "x"},
		events.CommunicateData{Message: "said"},
		events.ToolCallStartData{ToolName: "shell", CallID: "call"},
		events.ToolCallOutputDeltaData{CallID: "call", Delta: "out"},
		events.ToolCallEndData{ToolName: "shell", CallID: "call"},
		events.ToolResultImagesPersistedData{CallIDs: []string{"call"}},
		events.ToolCallRepairedData{ToolName: "shell", CallID: "call", Changes: []string{"alias"}},
		events.SteeringInjectedData{Text: "steer"},
		events.WarningData{Message: "warning"},
		events.ErrorData{Error: "failure"},
		events.HookEndData{},
		events.SkillActivatedData{Name: "skill"},
		events.TurnEndedData{TurnDurationMS: 5},
		events.RoundEndedData{RoundID: "r_1"},
	} {
		ev := events.New(data)
		ev.SessionID, ev.Timestamp = "th_1", time.Unix(100, 0)
		if out := p.Project(ev); len(out) != 0 {
			t.Fatalf("%s projected %+v, want nothing", ev.Kind, out)
		}
	}
}

func TestProjectModelRetryEmitsThreadScopedNotice(t *testing.T) {
	p := NewAppEventProjector("th_1", "local:th_1")
	projectEvent(p, events.ExecutionStartedData{TurnID: "t_retry"})

	out := projectEvent(p, events.ModelRetryData{
		Attempt:        9,
		MaxAttempts:    11,
		DelayMS:        60000,
		ErrorClass:     "rate_limit",
		StatusCode:     http.StatusTooManyRequests,
		Message:        "rate limit exceeded",
		Model:          "k3",
		GroupElapsedMS: 840000,
		AttemptCap:     4,
	})

	if len(out) != 1 || out[0].Method != appwire.NotifyEvenerThreadModelRetry {
		t.Fatalf("model retry = %+v, want one %s", out, appwire.NotifyEvenerThreadModelRetry)
	}
	got, ok := out[0].Params.(appwire.ThreadModelRetryParams)
	if !ok {
		t.Fatalf("retry params=%T", out[0].Params)
	}
	if got.ThreadID != "th_1" || got.TurnID != "t_retry" {
		t.Errorf("thread/turn = %q/%q, want th_1/t_retry", got.ThreadID, got.TurnID)
	}
	if got.Attempt != 9 || got.MaxAttempts != 11 {
		t.Errorf("attempt = %d/%d, want 9/11", got.Attempt, got.MaxAttempts)
	}
	if got.DelayMS != 60000 {
		t.Errorf("DelayMS = %d, want 60000", got.DelayMS)
	}
	if got.ErrorClass != "rate_limit" || got.StatusCode != http.StatusTooManyRequests || got.Message != "rate limit exceeded" || got.Model != "k3" {
		t.Errorf("errorClass/status/message/model = %q/%d/%q/%q, want rate_limit/429/rate limit exceeded/k3", got.ErrorClass, got.StatusCode, got.Message, got.Model)
	}
	// The honest denominator (AttemptCap) and per-call elapsed time
	// (GroupElapsedMS) must ride the wire unchanged — clients cannot render
	// "9/11" against a budget the early-stop rule already cut to 4.
	if got.GroupElapsedMS != 840000 {
		t.Errorf("GroupElapsedMS = %d, want 840000", got.GroupElapsedMS)
	}
	if got.AttemptCap != 4 {
		t.Errorf("AttemptCap = %d, want 4", got.AttemptCap)
	}
}

// A quota wait's announcement carries the wait's identity: the same
// WaitStartedAt on the start and the zero-delay retry that ends it, and
// ResumesAt only on the start. The projector passes the daemon's values
// through untouched — it cannot invent them.
func TestProjectModelRetryCarriesTheWaitIdentity(t *testing.T) {
	p := NewAppEventProjector("th_1", "local:th_1")
	projectEvent(p, events.ExecutionStartedData{TurnID: "t_wait"})

	retryParams := func(data events.ModelRetryData) appwire.ThreadModelRetryParams {
		t.Helper()
		out := projectEvent(p, data)
		if len(out) != 1 || out[0].Method != appwire.NotifyEvenerThreadModelRetry {
			t.Fatalf("model retry = %+v, want one %s", out, appwire.NotifyEvenerThreadModelRetry)
		}
		return out[0].Params.(appwire.ThreadModelRetryParams)
	}

	start := retryParams(events.ModelRetryData{
		Attempt:       1,
		DelayMS:       7_200_000,
		ErrorClass:    "quota_exceeded",
		Model:         "k3",
		WaitStartedAt: 4,
		ResumesAt:     1_800_000_000_000,
	})
	if start.WaitStartedAt != 4 || start.ResumesAt != 1_800_000_000_000 {
		t.Fatalf("wait start = %+v, want the daemon's stamp 4 and resume instant", start)
	}
	wake := retryParams(events.ModelRetryData{Attempt: 1, DelayMS: 0, WaitStartedAt: 4})
	if wake.WaitStartedAt != 4 || wake.ResumesAt != 0 {
		t.Fatalf("wait wake = %+v, want the wait's stamp 4 and no resume instant", wake)
	}
}

func TestProjectSessionNameChangedCarriesNameAndSource(t *testing.T) {
	p := NewAppEventProjector("th_1", "local:th_1")

	out := projectEvent(p, events.SessionNameChangedData{Name: "Fix the build", Source: "auto"})

	if len(out) != 1 || out[0].Method != appwire.NotifyThreadNameChanged {
		t.Fatalf("session name change = %+v, want one %s", out, appwire.NotifyThreadNameChanged)
	}
	got, ok := out[0].Params.(appwire.ThreadNameChangedParams)
	if !ok {
		t.Fatalf("params = %T, want ThreadNameChangedParams", out[0].Params)
	}
	want := appwire.ThreadNameChangedParams{ThreadID: "th_1", Ref: "local:th_1", Name: "Fix the build", Source: "auto"}
	if got != want {
		t.Fatalf("params = %+v, want %+v", got, want)
	}
}

// A projector built without a thread id takes it from the first event it sees,
// so every notification names the session that produced it.
func TestProjectorWithoutThreadIDTakesItFromTheFirstEvent(t *testing.T) {
	p := NewAppEventProjector("", "local:derived")
	ev := events.New(events.ExecutionStartedData{TurnID: "t_1"})
	ev.SessionID = "derived"

	out := p.Project(ev)

	if len(out) != 1 || out[0].Method != appwire.NotifyThreadStatusChanged {
		t.Fatalf("notifications = %+v, want one thread/status/changed", out)
	}
	if got := out[0].Params.(appwire.ThreadStatusChangedParams).ThreadID; got != "derived" {
		t.Fatalf("thread id = %q, want the first event's session", got)
	}
}

// Only a shell job's end is announced; another kind of job finishing projects
// nothing.
func TestProjectJobFinishedIgnoresNonShellJobs(t *testing.T) {
	p := NewAppEventProjector("th_1", "local:th_1")

	out := projectEvent(p, events.JobFinishedData{JobID: "job_1", JobType: "delegate", Status: "completed"})

	if len(out) != 0 {
		t.Fatalf("non-shell job finish projected %+v, want nothing", out)
	}
}
