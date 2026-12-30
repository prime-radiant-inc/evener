package hub

import (
	"context"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
)

// rowReadCountingSource counts the thread-row reads the skill-input gate makes.
// It embeds the Source interface so any call the gate makes other than
// ReadThread panics loudly rather than silently passing.
type rowReadCountingSource struct {
	appsource.Source
	reads      *atomic.Int32
	supported  bool
	lastParams appwire.ThreadReadParams
}

func (s *rowReadCountingSource) ReadThread(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.reads.Add(1)
	s.lastParams = params
	return appwire.ThreadReadResponse{
		Thread: appwire.Thread{Evener: appwire.EvenerThread{
			Capabilities: appwire.ThreadCapabilities{SkillInput: s.supported, CommandInput: s.supported},
		}},
	}, nil
}

// The skill-input gate skips the row read for ordinary text. A question
// fence requires a capability check even for text-only queue and steer input.
// See docs/internals/managers.md#question-fences.
func TestSkillInputGateReadsTheRowOnlyForSkillBearingInput(t *testing.T) {
	t.Parallel()
	reads := &atomic.Int32{}
	src := &rowReadCountingSource{reads: reads, supported: true}
	ctx := context.Background()

	// Ordinary text needs no skill capability check.
	if err := ensureSkillInputSupported(ctx, src, "local:t1", "t1", []appwire.InputItem{{Type: "text", Text: "delayed answer"}}); err != nil {
		t.Fatalf("ordinary-text gate: %v", err)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("ordinary-text input read the row %d times — the gate must return before any row read for text-only input", got)
	}

	// Skill-bearing input does read the row and honors the capability.
	if err := ensureSkillInputSupported(ctx, src, "local:t1", "t1", []appwire.InputItem{{Type: "skill", Name: "deploy"}}); err != nil {
		t.Fatalf("skill-bearing gate on a supporting daemon: %v", err)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("skill-bearing input read the row %d times, want 1", got)
	}
	if src.lastParams.IncludeTurns {
		t.Fatal("the gate's row read requested turns — it is a capability verdict, not a content read")
	}

	// And it fails closed on a daemon that does not advertise the capability.
	unsupported := &rowReadCountingSource{reads: reads, supported: false}
	if err := ensureSkillInputSupported(ctx, unsupported, "local:t1", "t1", []appwire.InputItem{{Type: "skill", Name: "deploy"}}); err == nil {
		t.Fatal("skill-bearing input on a daemon without the capability was admitted")
	}
}
