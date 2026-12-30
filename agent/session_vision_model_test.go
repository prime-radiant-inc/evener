package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestDescribeImage_OffMakesNoCall(t *testing.T) {
	t.Parallel()
	called := false
	sess := newVisionSession(t, SessionConfig{VisionModel: "off"}, func(req llm.Request) llm.Response {
		called = true
		return llm.Response{Message: llm.Assistant("vision")}
	})
	if got := sess.describeImage(context.Background(), visionImageResult()); got != "" {
		t.Fatalf("off description = %q, want empty", got)
	}
	if called {
		t.Fatal("off made a vision call")
	}
}

func TestDescribeImage_RoutesToConfiguredProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	openai := newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("session-vision")} })
	anthropic := newFakeAdapter("anthropic", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("routed-vision")} })
	c := llm.NewClient()
	c.Register(openai)
	c.Register(anthropic)
	sess, err := NewSession(c, NewOpenAIProfile("m"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, VisionModel: "anthropic/claude-x"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	if got := sess.describeImage(context.Background(), visionImageResult()); got != "routed-vision" {
		t.Fatalf("routed description = %q", got)
	}
	if len(openai.Requests()) != 0 {
		t.Fatal("session provider received a vision call despite the pinned route")
	}
	reqs := anthropic.Requests()
	if len(reqs) != 1 || reqs[0].Model != "claude-x" {
		t.Fatalf("anthropic requests = %#v, want one claude-x call", reqs)
	}
}

func TestSetVisionModelRejectsInvalidRefs(t *testing.T) {
	t.Parallel()
	sess := newVisionSession(t, SessionConfig{}, func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("vision")}
	})

	if err := sess.SetVisionModel("anthropic/claude-x"); err == nil {
		t.Fatal("unregistered cross-provider ref must fail")
	}
	if got := sess.VisionModel(); got != "" {
		t.Fatalf("failed set changed the setting to %q", got)
	}
	if err := sess.SetVisionModel("anthropic/"); err == nil {
		t.Fatal("malformed ref with an empty model must fail")
	}
}

func TestSetVisionModelCanonicalizesOffAndSuppressesSemanticNoopEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} }))
	sess, err := NewSession(c, NewOpenAIProfile("m"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var changes []events.VisionModelChangedData
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind == events.EventVisionModelChanged {
			changes = append(changes, ev.Data.(events.VisionModelChangedData))
		}
	}, func() { close(done) })

	if err := sess.SetVisionModel("OFF"); err != nil {
		t.Fatalf("SetVisionModel(OFF): %v", err)
	}
	if err := sess.SetVisionModel("OfF"); err != nil {
		t.Fatalf("SetVisionModel(OfF): %v", err)
	}
	if got := sess.VisionModel(); got != "off" {
		t.Fatalf("VisionModel() = %q, want canonical off", got)
	}
	persisted, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if persisted.VisionModel != "off" {
		t.Fatalf("persisted VisionModel = %q, want canonical off", persisted.VisionModel)
	}
	sess.Close()
	<-done
	if len(changes) != 1 || changes[0] != (events.VisionModelChangedData{OldVisionModel: "", NewVisionModel: "off"}) {
		t.Fatalf("vision events = %#v, want one canonical off transition", changes)
	}
}

func TestSetVisionModelCanonicalizesLegacyOffSpellingWithoutEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} }))
	sess, err := NewSession(c, NewOpenAIProfile("m"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, VisionModel: "OFF"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var changes int
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind == events.EventVisionModelChanged {
			changes++
		}
	}, func() { close(done) })

	if err := sess.SetVisionModel("OfF"); err != nil {
		t.Fatalf("SetVisionModel(OfF): %v", err)
	}
	if got := sess.VisionModel(); got != "off" {
		t.Fatalf("VisionModel() = %q, want canonical off", got)
	}
	persisted, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if persisted.VisionModel != "off" {
		t.Fatalf("persisted VisionModel = %q, want canonical off", persisted.VisionModel)
	}
	sess.Close()
	<-done
	if changes != 0 {
		t.Fatalf("legacy off canonicalization emitted %d events, want none", changes)
	}
}

func TestSetVisionModelPreservesQualifiedOffRef(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} }))
	c.Register(newFakeAdapter("off", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} }))
	sess, err := NewSession(c, NewOpenAIProfile("m"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	if err := sess.SetVisionModel("off/model"); err != nil {
		t.Fatalf("SetVisionModel(off/model): %v", err)
	}
	if got := sess.VisionModel(); got != "off/model" {
		t.Fatalf("VisionModel() = %q, want qualified off ref unchanged", got)
	}
}

func TestSetVisionModelStoresAndEmitsEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} }))
	sess, err := NewSession(c, NewOpenAIProfile("m"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	var sawEvent bool
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind == events.EventVisionModelChanged {
			if d, ok := ev.Data.(events.VisionModelChangedData); ok && d.NewVisionModel == "off" && d.OldVisionModel == "" {
				sawEvent = true
			}
		}
	}, func() { close(done) })

	if err := sess.SetVisionModel("off"); err != nil {
		t.Fatalf("SetVisionModel(off): %v", err)
	}
	if got := sess.VisionModel(); got != "off" {
		t.Fatalf("VisionModel() = %q, want off", got)
	}
	if got := sess.cfg.toSnapshot().VisionModel; got != "off" {
		t.Fatalf("snapshot VisionModel = %q, want off (persistence rides the snapshot)", got)
	}
	persisted, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if persisted.VisionModel != "off" {
		t.Fatalf("persisted VisionModel = %q, want off before Close", persisted.VisionModel)
	}
	sess.Close()
	<-done
	if !sawEvent {
		t.Fatal("no EventVisionModelChanged emitted")
	}
}
