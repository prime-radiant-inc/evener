package agent

import (
	"math"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// The job tools build their list and integer arguments on the shared tool
// decoders; these tables pin the wrapper behavior each tool relies on.

func TestWatchIntArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    int
		present bool
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "float whole", args: map[string]any{"k": 4.0}, want: 4, present: true},
		{name: "native int", args: map[string]any{"k": 4}, want: 4, present: true},
		{name: "negative", args: map[string]any{"k": -2.0}, want: -2, present: true},
		{name: "fractional", args: map[string]any{"k": 1.5}, wantErr: true},
		{name: "nan", args: map[string]any{"k": math.NaN()}, wantErr: true},
		{name: "string", args: map[string]any{"k": "3"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, present, err := watchIntArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want || present != tt.present {
				t.Fatalf("got (%d, %v), want (%d, %v)", got, present, tt.want, tt.present)
			}
		})
	}
}

// The three list helpers differ in one detail a consolidation must keep:
// stringArrayArg reads null as absent, while the status and type helpers
// reject it.
func TestStringListArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		args        map[string]any
		wantStrErr  bool
		wantStatErr bool
		wantTypeErr bool
		wantLen     int
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}, wantStatErr: true, wantTypeErr: true},
		{name: "empty array", args: map[string]any{"k": []any{}}},
		{name: "not an array", args: map[string]any{"k": "running"}, wantStrErr: true, wantStatErr: true, wantTypeErr: true},
		{name: "native string slice is not decoded JSON", args: map[string]any{"k": []string{"running"}}, wantStrErr: true, wantStatErr: true, wantTypeErr: true},
		{name: "non-string element", args: map[string]any{"k": []any{1.0}}, wantStrErr: true, wantStatErr: true, wantTypeErr: true},
		{name: "known status", args: map[string]any{"k": []any{"running"}}, wantTypeErr: true, wantLen: 1},
		{name: "known type", args: map[string]any{"k": []any{"shell"}}, wantStatErr: true, wantLen: 1},
		{name: "unknown value", args: map[string]any{"k": []any{"bogus"}}, wantStatErr: true, wantTypeErr: true, wantLen: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			strs, err := stringArrayArg(tt.args, "k")
			if (err != nil) != tt.wantStrErr {
				t.Fatalf("stringArrayArg err = %v, wantErr %v", err, tt.wantStrErr)
			}
			if err == nil && len(strs) != tt.wantLen {
				t.Fatalf("stringArrayArg len = %d, want %d", len(strs), tt.wantLen)
			}
			statuses, err := jobStatusArrayArg(tt.args, "k")
			if (err != nil) != tt.wantStatErr {
				t.Fatalf("jobStatusArrayArg err = %v, wantErr %v", err, tt.wantStatErr)
			}
			if err == nil && len(statuses) != tt.wantLen {
				t.Fatalf("jobStatusArrayArg len = %d, want %d", len(statuses), tt.wantLen)
			}
			types, err := jobTypeArrayArg(tt.args, "k")
			if (err != nil) != tt.wantTypeErr {
				t.Fatalf("jobTypeArrayArg err = %v, wantErr %v", err, tt.wantTypeErr)
			}
			if err == nil && len(types) != tt.wantLen {
				t.Fatalf("jobTypeArrayArg len = %d, want %d", len(types), tt.wantLen)
			}
		})
	}
}

func TestJobStatusArrayArgKeepsOrder(t *testing.T) {
	t.Parallel()

	statuses, err := jobStatusArrayArg(map[string]any{"k": []any{"completed", "running"}}, "k")
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || statuses[0] != jobstore.StatusCompleted || statuses[1] != jobstore.StatusRunning {
		t.Fatalf("statuses = %v", statuses)
	}
}
