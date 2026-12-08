package execenv

import (
	"context"
	"errors"
	"testing"
)

// TestBestEffortCount pins the best-effort disclosure rule the grep count
// sites share: a successful count passes through (even under a cancelled
// context — the call sites check cancellation themselves afterward), a count
// that failed while the search was cancelled reports the cancellation, and
// any other failure reads as zero so a failed listing is never disclosed as
// an empty one.
func TestBestEffortCount(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	countErr := errors.New("listing failed")
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		count   int
		err     error
		want    int
		wantErr error
	}{
		{name: "success passes through", ctx: context.Background(), count: 7, want: 7},
		{name: "success under a cancelled context still passes through", ctx: cancelled, count: 3, want: 3},
		{name: "failure with a live context reads as zero", ctx: context.Background(), err: countErr, want: 0},
		{name: "failure under cancellation reports the cancellation", ctx: cancelled, err: countErr, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := bestEffortCount(tc.ctx, func() (int, error) { return tc.count, tc.err })
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("bestEffortCount error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("bestEffortCount = %d, want %d", got, tc.want)
			}
		})
	}
}
