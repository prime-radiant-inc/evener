package hubtool

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"primeradiant.com/evener/appwire"
)

func managerPrevalidationFields(path string, value any) map[string]any {
	if path == "expected_ask_revision" {
		return map[string]any{path: value}
	}
	return map[string]any{"hub": map[string]any{path[len("hub."):]: value}}
}

func FuzzQueueAskRevision(f *testing.F) {
	for _, token := range []string{"0", "9007199254740993", "18446744073709551615", "18446744073709551616", "-1", "1.0", "1e400"} {
		f.Add(token)
	}
	validate := QuestionPrevalidator(nil)
	f.Fuzz(func(t *testing.T, token string) {
		// Restrict the input to a single JSON number, including numbers outside float64.
		if _, err := json.Marshal(json.Number(token)); token == "" || err != nil {
			return
		}
		raw := `{"to":"local:worker","input_mode":"queue","content":"answer","expected_ask_boot_generation":"boot","expected_ask_revision":` + token + `}`
		var args map[string]any
		if err := UnmarshalQuestionArguments([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		want, parseErr := strconv.ParseUint(token, 10, 64)
		err := validate(args)
		if parseErr != nil {
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("invalid ask revision %q: got %v", token, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		request, err := DecodeInput(args)
		if err != nil || request.Queue == nil || request.Queue.ExpectedAskRevision == nil || *request.Queue.ExpectedAskRevision != want {
			t.Fatalf("queue lost ask revision %d: %+v, %v", want, request.Queue, err)
		}
	})
}

func TestManagerQuestionPrevalidationNumbers(t *testing.T) {
	t.Parallel()
	validate := QuestionPrevalidator(nil)
	maxInt := int(^uint(0) >> 1)
	for _, path := range []string{"expected_ask_revision", "hub.expected_ask_revision", "hub.offset", "hub.limit"} {
		valid := []string{"0", "9007199254740993", "18446744073709551615"}
		invalid := []string{"-1", "18446744073709551616", "1.5", "1e0", "1e1000001", "1e-1000001", "-1e1000001"}
		if path == "hub.offset" || path == "hub.limit" {
			valid = []string{"0", "-1", strconv.Itoa(maxInt), strconv.Itoa(-maxInt - 1)}
			invalid = []string{"18446744073709551616", "-18446744073709551616", "1.5", "1e0", "1e1000001", "1e-1000001", "-1e1000001"}
		}
		for _, group := range []struct {
			values []string
			valid  bool
		}{{valid, true}, {invalid, false}} {
			for _, value := range group.values {
				t.Run(path+"/"+value, func(t *testing.T) {
					args := managerPrevalidationFields(path, json.Number(value))
					want := managerPrevalidationFields(path, json.Number(value))
					err := validate(args)
					if group.valid {
						if err != nil {
							t.Fatalf("valid selected number refused: %v", err)
						}
					} else {
						var wire appwire.WireError
						if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
							t.Fatalf("selected number refusal=%T, want InvalidParams", err)
						}
					}
					if !reflect.DeepEqual(args, want) {
						t.Errorf("prevalidation changed selected number or map: got=%#v want=%#v", args, want)
					}
				})
			}
		}
	}
}

func TestManagerQuestionPrevalidationScope(t *testing.T) {
	t.Parallel()
	validate := QuestionPrevalidator(nil)
	for _, raw := range []string{
		`{"expected_ask_revision":"1e1000001","hub":{"offset":"1e-1000001","limit":false}}`,
		`{"expected_ask_revision":null,"hub":{"expected_ask_revision":false,"offset":null,"limit":[]}}`,
		`{"expected_ask_revision":-1,"hub":{"expected_ask_revision":1.5,"offset":-1.5,"limit":2.5}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			var args, want map[string]any
			if err := json.Unmarshal([]byte(raw), &args); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(raw), &want); err != nil {
				t.Fatal(err)
			}
			if err := validate(args); err != nil || !reflect.DeepEqual(args, want) {
				t.Errorf("non-json.Number values changed: args=%#v error=%v", args, err)
			}
		})
	}
	ordinary := map[string]any{
		"offset": json.Number("1e1000001"), "limit": json.Number("1e-1000001"),
		"unrelated": json.Number("1e1000001"),
		"hub":       map[string]any{"expectedAskRevision": json.Number("1e1000001"), "ordinary": json.Number("1e-1000001")},
	}
	if err := validate(ordinary); err != nil {
		t.Fatalf("ordinary numeric field was prevalidated: %v", err)
	}
	calls := 0
	priorError := errors.New("prior-prevalidator-sentinel")
	composed := QuestionPrevalidator(func(map[string]any) error {
		calls++
		return priorError
	})
	// The prior callback's exact error must survive, without wrapping.
	if err := composed(map[string]any{"expected_ask_revision": json.Number("1e1000001")}); !reflect.ValueOf(err).Equal(reflect.ValueOf(priorError)) || calls != 1 {
		t.Fatalf("previous prevalidator error/order changed: error=%v calls=%d", err, calls)
	}
	composed = QuestionPrevalidator(func(args map[string]any) error {
		args["expected_ask_revision"] = json.Number("1e1000001")
		return nil
	})
	var wire appwire.WireError
	if err := composed(map[string]any{}); !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("selected check did not run after previous prevalidator: %T", err)
	}
}

func TestManagerQuestionOrdinaryDecodeDiagnostics(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{"expected_ask_revision":1,"unrelated":1e400}`,
		`{"expected_ask_revision":1e400,"unrelated":1e400}`,
		`{"hub":{"expected_ask_revision":18446744073709551615,"unrelated":1e400}}`,
		`{"hub":{"offset":1e400,"unrelated":1e400}}`,
		`{"hub":{"limit":0,"ordinary":[1e400]}}`,
		`{"expected_ask_revision":1`,
		`{"expected_ask_revision":1} null`,
		`[]`,
		`3`,
	} {
		t.Run(raw, func(t *testing.T) {
			got, want := map[string]any{"seed": float64(7)}, map[string]any{"seed": float64(7)}
			gotErr := UnmarshalQuestionArguments([]byte(raw), &got)
			wantErr := json.Unmarshal([]byte(raw), &want)
			var gotSyntax, wantSyntax *json.SyntaxError
			var gotType, wantType *json.UnmarshalTypeError
			switch {
			case errors.As(wantErr, &wantSyntax):
				if !errors.As(gotErr, &gotSyntax) || gotSyntax.Offset != wantSyntax.Offset {
					t.Errorf("ordinary syntax error changed: got=%#v want=%#v", gotErr, wantErr)
				}
			case errors.As(wantErr, &wantType):
				if !errors.As(gotErr, &gotType) || gotType.Value != wantType.Value || gotType.Type != wantType.Type || gotType.Offset != wantType.Offset || gotType.Struct != wantType.Struct || gotType.Field != wantType.Field {
					t.Errorf("ordinary typed error changed: got=%#v want=%#v", gotErr, wantErr)
				}
			default:
				t.Fatalf("fixture did not trigger an ordinary JSON failure: %T", wantErr)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("ordinary failed-decode view changed: got=%#v want=%#v", got, want)
			}
		})
	}
}
