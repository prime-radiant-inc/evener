package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"testing"
)

// managerQuestionFencedPayloads are the payload shapes a pending question
// round-trip sends through unmarshalManagerQuestionArguments: delegate_send's
// flat fence, job_status's fenced page (hub.offset/hub.limit), and the plain
// call that must keep the default decode's cost.
var managerQuestionFencedPayloads = []struct {
	name string
	raw  []byte
}{
	{
		name: "delegate_send_plain",
		raw:  []byte(`{"to":"local:worker","input_mode":"queue","message":"do the thing","client_mutation_id":"mutation","expected_instance_id":"instance"}`),
	},
	{
		name: "delegate_send_fence",
		raw:  []byte(`{"to":"local:worker","input_mode":"queue","message":"resume with the answer","client_mutation_id":"mutation","expected_instance_id":"instance","expected_ask_revision":9007199254740993}`),
	},
	{
		name: "job_status_fenced_page",
		raw:  []byte(`{"hub":{"ref":"local:worker","expected_ask_revision":9007199254740993,"offset":2,"limit":20},"expected_ask_revision":9007199254740993}`),
	},
}

// BenchmarkManagerQuestionFencedDecode prices the decoder on the shapes a
// pending-question round-trip actually sends.
func BenchmarkManagerQuestionFencedDecode(b *testing.B) {
	for _, payload := range managerQuestionFencedPayloads {
		b.Run(payload.name+"/decode_once", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var args map[string]any
				if err := unmarshalManagerQuestionArguments(payload.raw, &args); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(payload.name+"/retired", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var args map[string]any
				if err := unmarshalManagerQuestionArgumentsReference(payload.raw, &args); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestManagerQuestionFencedDecodeAllocations pins the fenced decoder's churn:
// every pending-question round-trip decodes the same payload twice (preparation
// and dispatch), so a decode-per-fence should not pay several JSON passes.
//
// Not parallel: AllocsPerRun pins GOMAXPROCS to 1.
func TestManagerQuestionFencedDecodeAllocations(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("race instrumentation adds allocations of its own, so counts under -race do not represent the decoder's passes")
	}
	const maxAllocs = 55
	for _, payload := range managerQuestionFencedPayloads {
		t.Run(payload.name, func(t *testing.T) {
			run := func() {
				var args map[string]any
				if err := unmarshalManagerQuestionArguments(payload.raw, &args); err != nil {
					t.Fatalf("decode: %v", err)
				}
			}
			if allocs := testing.AllocsPerRun(50, run); allocs > maxAllocs {
				t.Fatalf("fenced decode allocates %.1f times per call, want <=%d: the payload is being re-marshalled and re-decoded", allocs, maxAllocs)
			}
		})
	}
}

// TestManagerQuestionDecodeMatchesRetiredDecoder is the differential oracle for
// the decode-once replacement: every payload shape the old decoder treated
// specially must come back with the same argument map, the same error, and the
// same partial view. The seed makes the merge-into-caller's-map arm part of the
// comparison.
func TestManagerQuestionDecodeMatchesRetiredDecoder(t *testing.T) {
	payloads := []string{
		// Fence and page shapes.
		`{"expected_ask_revision":9007199254740993}`,
		`{"expected_ask_revision":1e400}`,
		`{"hub":{"ref":"local:worker","expected_ask_revision":18446744073709551615,"offset":9007199254740993,"limit":23,"max_count":3}}`,
		`{"hub":{"offset":1,"limit":2},"expected_ask_revision":7}`,
		// Ordinary numbers keep encoding/json's float64 shapes.
		`{"to":"local:worker","max_wait_ms":17,"unrelated":[1.25,9007199254740993]}`,
		`{"to":"local:worker","max_wait_ms":17,"expected_ask_revision":9007199254740993}`,
		// Selected values that are not numbers pass through untouched.
		`{"expected_ask_revision":"1e1000001"}`,
		`{"expected_ask_revision":null}`,
		`{"expected_ask_revision":{"nested":[1e400]}}`,
		`{"expected_ask_revision":true}`,
		`{"hub":{"expected_ask_revision":[1,2],"offset":"1e-1000001"}}`,
		// Duplicate keys resolve last-wins at every level.
		`{"expected_ask_revision":1,"expected_ask_revision":9007199254740993}`,
		`{"hub":{"offset":1},"hub":{"offset":9007199254740993}}`,
		`{"hub":{"offset":1,"x":2,"x":3}}`,
		// A selected key spelled with an escape still reaches the same field.
		`{"expected\u005fask_revision":9007199254740993}`,
		`{"hub":{"off\u0073et":9007199254740993}}`,
		// Ordinary failures replay the default decode's error and partial view.
		`{"expected_ask_revision":1,"unrelated":1e400}`,
		`{"expected_ask_revision":1e400,"unrelated":1e400}`,
		`{"hub":{"expected_ask_revision":18446744073709551615,"unrelated":1e400}}`,
		`{"hub":{"offset":1e400,"unrelated":1e400}}`,
		`{"hub":{"limit":0,"ordinary":[1e400]}}`,
		`{"hub":null,"expected_ask_revision":7}`,
		`{"hub":5,"expected_ask_revision":7}`,
		`{"hub":"local:worker","expected_ask_revision":7}`,
		`{"hub":{"limit":0,"docs":{"n":1e400}}}`,
		`{"expected_ask_revision":1`,
		`{"expected_ask_revision":1} null`,
		`[]`,
		`3`,
		`null`,
		`{}`,
		``,
	}
	for _, raw := range payloads {
		t.Run(raw, func(t *testing.T) {
			gotSeed := map[string]any{"seed": float64(7)}
			wantSeed := map[string]any{"seed": float64(7)}
			gotErr := unmarshalManagerQuestionArguments([]byte(raw), &gotSeed)
			wantErr := unmarshalManagerQuestionArgumentsReference([]byte(raw), &wantSeed)
			if (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("error presence changed: got=%v want=%v", gotErr, wantErr)
			}
			if gotErr != nil {
				var gotSyntax, wantSyntax *json.SyntaxError
				var gotType, wantType *json.UnmarshalTypeError
				switch {
				case errors.As(wantErr, &wantSyntax):
					if !errors.As(gotErr, &gotSyntax) || gotSyntax.Offset != wantSyntax.Offset {
						t.Errorf("syntax error changed: got=%#v want=%#v", gotErr, wantErr)
					}
				case errors.As(wantErr, &wantType):
					if !errors.As(gotErr, &gotType) || gotType.Value != wantType.Value || gotType.Type != wantType.Type || gotType.Offset != wantType.Offset {
						t.Errorf("typed error changed: got=%#v want=%#v", gotErr, wantErr)
					}
				default:
					if gotErr.Error() != wantErr.Error() {
						t.Errorf("error changed: got=%v want=%v", gotErr, wantErr)
					}
				}
			}
			if !reflect.DeepEqual(gotSeed, wantSeed) {
				t.Errorf("argument view changed:\n got  = %#v\n want = %#v", gotSeed, wantSeed)
			}
		})
	}
}

// unmarshalManagerQuestionArgumentsReference is the retired four-pass decoder,
// kept as the differential oracle for the decode-once replacement. It is the
// verbatim pre-change body: decode the top-level fields, decode hub, re-marshal
// the ordinary view, decode it with encoding/json's default number shapes, then
// decode the whole payload once more with numbers preserved.
func unmarshalManagerQuestionArgumentsReference(raw []byte, args *map[string]any) error {
	var fields, hubFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return json.Unmarshal(raw, args)
	}
	_ = json.Unmarshal(fields["hub"], &hubFields)
	_, fenced := fields["expected_ask_revision"]
	page := false
	numericPageFields := [...]string{"expected_ask_revision", "offset", "limit"}
	for _, key := range numericPageFields {
		if _, present := hubFields[key]; present {
			page = true
			hubFields[key] = json.RawMessage("null")
		}
	}
	if !fenced && !page {
		return json.Unmarshal(raw, args)
	}
	if fenced {
		fields["expected_ask_revision"] = json.RawMessage("null")
	}
	if page {
		hubRaw, err := json.Marshal(hubFields)
		if err != nil {
			return err
		}
		fields["hub"] = hubRaw
	}
	ordinaryRaw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	var ordinary map[string]any
	if err := json.Unmarshal(ordinaryRaw, &ordinary); err != nil {
		return json.Unmarshal(raw, args)
	}
	var exact map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&exact); err != nil {
		return err
	}
	if fenced {
		ordinary["expected_ask_revision"] = exact["expected_ask_revision"]
	}
	hub, _ := ordinary["hub"].(map[string]any)
	exactHub, _ := exact["hub"].(map[string]any)
	for _, key := range numericPageFields {
		if value, present := exactHub[key]; present {
			hub[key] = value
		}
	}
	if *args == nil {
		*args = ordinary
	} else {
		maps.Copy(*args, ordinary)
	}
	return nil
}
