package responses

import (
	"context"
	"testing"

	"primeradiant.com/evener/llm"
)

func completeWithHasher(t *testing.T, ctx context.Context, hasher *llm.ContinuationHasher) llm.Response {
	t.Helper()
	srv, _ := server(t, 200, responseJSON)
	p := &Protocol{Client: srv.Client(), Hasher: hasher}
	resp, err := p.Complete(ctx, userReq("hi"), liveRes(srv, openaiCaps))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// TestStampsResponseIDHashFromContext proves the dispatching client's hasher
// reaches the protocol through the context rather than through the
// process-wide Protocol.Hasher field, which stays nil here.
func TestStampsResponseIDHashFromContext(t *testing.T) {
	t.Parallel()
	hasher := llm.NewContinuationHasher([]byte("task-2-secret"))
	want, err := hasher.HashContinuationHandle("response_id", "resp_1")
	if err != nil {
		t.Fatalf("HashContinuationHandle: %v", err)
	}

	t.Run("complete", func(t *testing.T) {
		ctx := llm.ContextWithContinuationHasher(context.Background(), hasher)
		resp := completeWithHasher(t, ctx, nil)
		if resp.Raw["id_hash"] != want {
			t.Fatalf("id_hash = %v, want %q", resp.Raw["id_hash"], want)
		}
	})

	t.Run("stream", func(t *testing.T) {
		srv, _ := server(t, 200, responseSSE)
		p := &Protocol{Client: srv.Client()}
		ctx := llm.ContextWithContinuationHasher(context.Background(), hasher)
		s, err := p.Stream(ctx, userReq("hi"), liveRes(srv, openaiCaps))
		if err != nil {
			t.Fatal(err)
		}
		var final *llm.Response
		for ev := range s.Events() {
			switch ev.Type {
			case llm.StreamEventFinish:
				final = ev.Response
			case llm.StreamEventError:
				t.Fatalf("stream error: %v", ev.Err)
			}
		}
		if final == nil || final.Raw["id_hash"] != want {
			t.Fatalf("final = %+v, want id_hash %q", final, want)
		}
	})

	t.Run("no hasher at all", func(t *testing.T) {
		resp := completeWithHasher(t, context.Background(), nil)
		if _, stamped := resp.Raw["id_hash"]; stamped {
			t.Fatalf("nothing to hash with, nothing stamped: %v", resp.Raw)
		}
	})
}

// TestStampsResponseIDHashFromProtocolHasher pins the process-wide fallback:
// a context carrying no hasher still stamps through the Protocol's own
// Hasher, so the helper's fallback arm is reached from the wire path.
func TestStampsResponseIDHashFromProtocolHasher(t *testing.T) {
	t.Parallel()
	hasher := llm.NewContinuationHasher([]byte("fuzz-secret"))
	want, err := hasher.HashContinuationHandle("response_id", "resp_1")
	if err != nil {
		t.Fatalf("HashContinuationHandle: %v", err)
	}
	resp := completeWithHasher(t, context.Background(), hasher)
	if resp.ID != "resp_1" {
		t.Fatalf("id = %q, want the fixture's resp_1", resp.ID)
	}
	if resp.Raw["id_hash"] != want {
		t.Fatalf("id_hash = %v, want %q", resp.Raw["id_hash"], want)
	}
}
