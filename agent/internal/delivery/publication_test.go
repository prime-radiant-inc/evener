package delivery

import (
	"context"
	"testing"
	"time"
)

// valueKey is the context key the publication tests use to build a context
// that carries a value but no deadline.
type valueKey struct{}

// NoBound is the explicit absence of a caller-supplied publication bound. It
// must behave as an unbounded context while SuppliedCallerBound treats it,
// like nil, as no bound; nil and NoBound are absent while every real context,
// including one without a deadline, is supplied.
func TestSuppliedCallerBoundDistinguishesRealBoundsFromExplicitAbsence(t *testing.T) {
	t.Parallel()
	valueCtx := context.WithValue(context.Background(), valueKey{}, "value")
	cancelCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Unix(1, 0))
	t.Cleanup(cancelDeadline)

	for _, tc := range []struct {
		name  string
		bound context.Context
		want  bool
	}{
		{"nil context", nil, false},
		{"explicit no bound", NoBound{}, false},
		{"background", context.Background(), true},
		{"todo", context.TODO(), true},
		{"value context without deadline", valueCtx, true},
		{"cancelable context without deadline", cancelCtx, true},
		{"context with deadline", deadlineCtx, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := SuppliedCallerBound(tc.bound); got != tc.want {
				t.Fatalf("SuppliedCallerBound(%v) = %t, want %t", tc.bound, got, tc.want)
			}
		})
	}

	var absent context.Context = NoBound{}
	if deadline, ok := absent.Deadline(); ok || !deadline.IsZero() {
		t.Fatalf("NoBound.Deadline() = (%v, %t), want (zero, false)", deadline, ok)
	}
	if absent.Done() != nil {
		t.Fatal("NoBound.Done() returned a non-nil channel; an explicit absence must never be cancelled")
	}
	if err := absent.Err(); err != nil {
		t.Fatalf("NoBound.Err() = %v, want nil", err)
	}
	if got := absent.Value("key"); got != nil {
		t.Fatalf("NoBound.Value(key) = %v, want nil", got)
	}
}
