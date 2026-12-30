package tool

import (
	"errors"
	"math"
	"testing"
	"time"
)

// The tool-argument decoders split into a strict family (a present value of the
// wrong shape is rejected) and a lenient family (it reads as absent). These
// tables pin which inputs each family accepts so consolidating the helpers
// cannot change what a model may send.

func samePtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestOptionalStringArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    string
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "string", args: map[string]any{"k": "v"}, want: "v"},
		{name: "number", args: map[string]any{"k": 3.0}, wantErr: true},
		{name: "bool", args: map[string]any{"k": true}, wantErr: true},
		{name: "array", args: map[string]any{"k": []any{"v"}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OptionalStringArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOptionalBoolArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    *bool
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "true", args: map[string]any{"k": true}, want: new(true)},
		{name: "false", args: map[string]any{"k": false}, want: new(false)},
		{name: "string", args: map[string]any{"k": "true"}, wantErr: true},
		{name: "number", args: map[string]any{"k": 1.0}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OptionalBoolArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !samePtr(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOptionalWholeIntArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    *int
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "zero", args: map[string]any{"k": 0.0}, want: new(0)},
		{name: "whole", args: map[string]any{"k": 7.0}, want: new(7)},
		{name: "fractional", args: map[string]any{"k": 1.5}, wantErr: true},
		{name: "negative", args: map[string]any{"k": -1.0}, wantErr: true},
		{name: "nan", args: map[string]any{"k": math.NaN()}, wantErr: true},
		{name: "infinity", args: map[string]any{"k": math.Inf(1)}, wantErr: true},
		{name: "string", args: map[string]any{"k": "3"}, wantErr: true},
		{name: "native int is not a decoded JSON number", args: map[string]any{"k": 3}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OptionalWholeIntArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !samePtr(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOptionalTimeArg(t *testing.T) {
	t.Parallel()

	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name    string
		args    map[string]any
		want    *time.Time
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "blank", args: map[string]any{"k": "  "}},
		{name: "rfc3339", args: map[string]any{"k": "2026-01-02T03:04:05Z"}, want: &want},
		{name: "not a timestamp", args: map[string]any{"k": "yesterday"}, wantErr: true},
		{name: "number", args: map[string]any{"k": 5.0}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OptionalTimeArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if (got == nil) != (tt.want == nil) || (got != nil && !got.Equal(*tt.want)) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLenientStringArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "number reads as empty", args: map[string]any{"k": 3.0}},
		{name: "string", args: map[string]any{"k": "v"}, want: "v"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StringArg(tt.args, "k"); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLenientOptionalIntArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args map[string]any
		want *int
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "string reads as absent", args: map[string]any{"k": "3"}},
		{name: "native int is not a decoded JSON number", args: map[string]any{"k": 3}},
		{name: "whole", args: map[string]any{"k": 3.0}, want: new(3)},
		{name: "fractional truncates", args: map[string]any{"k": 1.9}, want: new(1)},
		{name: "negative", args: map[string]any{"k": -4.0}, want: new(-4)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := OptionalIntArg(tt.args, "k"); !samePtr(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLenientBoolArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args map[string]any
		want bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "true", args: map[string]any{"k": true}, want: true},
		{name: "false", args: map[string]any{"k": false}},
		{name: "string reads as false", args: map[string]any{"k": "true"}},
		{name: "number reads as false", args: map[string]any{"k": 1.0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := BoolArg(tt.args, "k"); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLenientIntArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    int
		present bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "float whole", args: map[string]any{"k": 4.0}, want: 4, present: true},
		{name: "float fractional truncates", args: map[string]any{"k": 1.5}, want: 1, present: true},
		{name: "negative", args: map[string]any{"k": -2.0}, want: -2, present: true},
		{name: "native int", args: map[string]any{"k": 4}, want: 4, present: true},
		{name: "string reads as absent", args: map[string]any{"k": "3"}},
		{name: "bool reads as absent", args: map[string]any{"k": true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, present := IntArg(tt.args, "k")
			if got != tt.want || present != tt.present {
				t.Fatalf("got (%d, %v), want (%d, %v)", got, present, tt.want, tt.present)
			}
		})
	}
}

func TestStringListArg(t *testing.T) {
	t.Parallel()

	identity := func(s string) (string, error) { return s, nil }
	tests := []struct {
		name    string
		args    map[string]any
		want    []string
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}, wantErr: true},
		{name: "empty array", args: map[string]any{"k": []any{}}, want: []string{}},
		{name: "not an array", args: map[string]any{"k": "running"}, wantErr: true},
		{name: "native string slice is not decoded JSON", args: map[string]any{"k": []string{"running"}}, wantErr: true},
		{name: "non-string element", args: map[string]any{"k": []any{1.0}}, wantErr: true},
		{name: "keeps order", args: map[string]any{"k": []any{"completed", "running"}}, want: []string{"completed", "running"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := StringListArg(tt.args, "k", identity)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if (got == nil) != (tt.want == nil) || len(got) != len(tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %#v, want %#v", got, tt.want)
				}
			}
		})
	}
}

func TestStringListArgRejectsElementParseFailure(t *testing.T) {
	t.Parallel()

	_, err := StringListArg(map[string]any{"k": []any{"ok", "bogus"}}, "k", func(s string) (string, error) {
		if s == "bogus" {
			return "", errTestRejected
		}
		return s, nil
	})
	if !errors.Is(err, errTestRejected) {
		t.Fatalf("err = %v, want errTestRejected", err)
	}
}

var errTestRejected = errors.New("rejected")
