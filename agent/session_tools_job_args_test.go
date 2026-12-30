package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// Watch events treat null as absent. Job status and type lists reject it.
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
			args := map[string]any{"operation": "create", "source": "parent"}
			if events, ok := tt.args["k"]; ok {
				args["events"] = events
			}
			request, err := watch.Parse(args)
			if (err != nil) != tt.wantStrErr {
				t.Fatalf("watch.Parse err = %v, wantErr %v", err, tt.wantStrErr)
			}
			if err == nil && len(request.Events) != tt.wantLen {
				t.Fatalf("watch events len = %d, want %d", len(request.Events), tt.wantLen)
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
