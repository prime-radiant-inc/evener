package appwire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestInvalidHostFieldCarriesTheBlamedInput pins the shape a dialog reads: the
// standard validation code and prose, with evenerErrorInfo naming the refusal
// kind and data.field naming the input in the wire's own spelling.
func TestInvalidHostFieldCarriesTheBlamedInput(t *testing.T) {
	err := InvalidHostField("address", `host "m4": missing ssh destination`)
	if err.Code != CodeInvalidParams {
		t.Fatalf("Code = %d, want CodeInvalidParams", err.Code)
	}
	data, ok := err.Data.(HostFieldErrorData)
	if !ok {
		t.Fatalf("Data = %T, want HostFieldErrorData", err.Data)
	}
	if data.EvenerErrorInfo != ErrorInvalidHostField || data.Field != "address" {
		t.Fatalf("data = %+v, want the invalidHostField discriminant and field address", data)
	}
	raw, err2 := json.Marshal(err)
	if err2 != nil {
		t.Fatalf("Marshal: %v", err2)
	}
	for _, want := range []string{`"evenerErrorInfo":"invalidHostField"`, `"field":"address"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("wire error = %s, want it to contain %s", raw, want)
		}
	}
	// A refusal that blames the entry as a whole carries no field at all, so a
	// client never looks for an input that does not exist.
	whole := InvalidHostField("", "host cycle")
	rawWhole, err3 := json.Marshal(whole)
	if err3 != nil {
		t.Fatalf("Marshal: %v", err3)
	}
	if strings.Contains(string(rawWhole), `"field"`) {
		t.Fatalf("wire error = %s, want no field for a form-level refusal", rawWhole)
	}
}

// TestWireErrorConstructors asserts each constructor's code (against the literal
// JSON-RPC number, so a mutated CodeX constant is caught), evenerErrorInfo tag, and
// message. errors.go's constructors had no in-package unit coverage.
func TestWireErrorConstructors(t *testing.T) {
	for _, c := range []struct {
		name     string
		err      WireError
		wantCode int
		wantInfo ErrorInfo
		wantMsg  string
	}{
		{"InvalidParams", InvalidParams("bad p"), -32602, ErrorInvalidParams, "bad p"},
		{"InvalidRequest", InvalidRequest("bad r"), -32600, ErrorInvalidParams, "bad r"},
		{"MethodNotFound", MethodNotFound("foo"), -32601, ErrorMethodNotFound, "method not found: foo"},
		{"InternalError", InternalError("boom"), -32603, ErrorInternal, "boom"},
		{"ResourceNotFound", ResourceNotFound("pin section not found"), -32602, ErrorResourceNotFound, "pin section not found"},
		{"Conflict", Conflict("clash"), -32013, ErrorConflict, "clash"},
		{"Unavailable", Unavailable("down"), -32014, ErrorActionUnavailable, "down"},
		{"SessionUnavailable", SessionUnavailable("no sess"), -32014, ErrorSessionUnavailable, "no sess"},
		{"HubLaunchError", HubLaunchError("launch"), -32014, ErrorHubLaunch, "launch"},
		{"QueuedDrainPartial", QueuedDrainPartial("partial"), -32013, ErrorQueuedDrainPartial, "partial"},
		{"InstanceRenamePersisted", InstanceRenamePersisted("leftover"), -32603, ErrorInstanceRenamePersisted, "leftover"},
		{"InstanceRemoveApplied", InstanceRemoveApplied("leftover"), -32603, ErrorInstanceRemoveApplied, "leftover"},
		{"EndpointConflict", EndpointConflict("moved"), -32013, ErrorEndpointConflict, "moved"},
		{"TranscriptHistoryFailed", TranscriptHistoryFailed(7), -32603, ErrorTranscriptHistoryFailed, "thread history failed at entry 7"},
		{"UpgradeRequired", UpgradeRequired("evener-appwire-v5", "evener-appwire-v6"), -32600, ErrorUpgradeRequired, "protocol version \"evener-appwire-v5\" is older than this server's \"evener-appwire-v6\": upgrade required"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.err.Code != c.wantCode {
				t.Errorf("Code = %d, want %d", c.err.Code, c.wantCode)
			}
			if c.err.Message != c.wantMsg {
				t.Errorf("Message = %q, want %q", c.err.Message, c.wantMsg)
			}
			if c.err.Error() != c.wantMsg {
				t.Errorf("Error() = %q, want %q", c.err.Error(), c.wantMsg)
			}
			data, ok := c.err.Data.(ErrorData)
			if !ok {
				t.Fatalf("Data = %T, want ErrorData", c.err.Data)
			}
			if data.EvenerErrorInfo != c.wantInfo {
				t.Errorf("EvenerErrorInfo = %q, want %q", data.EvenerErrorInfo, c.wantInfo)
			}
		})
	}
}

// A permanent history failure must not carry the automatic retry disposition
// the transient index answers do: a client that retried it would loop on a
// transcript that can never be read.
func TestTranscriptHistoryFailedIsNotRetriedAutomatically(t *testing.T) {
	data, ok := TranscriptHistoryFailed(7).Data.(ErrorData)
	if !ok {
		t.Fatalf("Data = %T, want ErrorData", TranscriptHistoryFailed(7).Data)
	}
	if data.RetryDisposition == RetryDispositionAutomatic {
		t.Fatalf("RetryDisposition = %q, want anything but %q", data.RetryDisposition, RetryDispositionAutomatic)
	}
}

func TestTranscriptItemCursorError(t *testing.T) {
	const opaqueCursor = "opaque-cursor-bytes-MUST-NOT-LEAK"
	err := TranscriptItemCursorStale()
	if err.Code != CodeInvalidParams {
		t.Fatalf("Code = %d, want %d", err.Code, CodeInvalidParams)
	}
	if err.Message != "transcript item cursor is stale; refresh the thread" {
		t.Fatalf("Message = %q", err.Message)
	}
	data, ok := err.Data.(ErrorData)
	if !ok {
		t.Fatalf("Data = %T, want ErrorData", err.Data)
	}
	if data.EvenerErrorInfo != ErrorTranscriptItemCursorStale {
		t.Fatalf("EvenerErrorInfo = %q, want %q", data.EvenerErrorInfo, ErrorTranscriptItemCursorStale)
	}
	if data.RetryDisposition != RetryDispositionAutomatic {
		t.Fatalf("RetryDisposition = %q, want %q", data.RetryDisposition, RetryDispositionAutomatic)
	}
	encoded, marshalErr := json.Marshal(err)
	if marshalErr != nil {
		t.Fatalf("marshal WireError: %v", marshalErr)
	}
	if bytes.Contains(encoded, []byte(opaqueCursor)) {
		t.Fatalf("serialized WireError echoes opaque cursor bytes: %s", encoded)
	}
	mutant := err
	mutant.Data = map[string]any{"evenerErrorInfo": ErrorTranscriptItemCursorStale, "cursor": opaqueCursor}
	mutated, marshalErr := json.Marshal(mutant)
	if marshalErr != nil {
		t.Fatalf("marshal mutated WireError: %v", marshalErr)
	}
	if !bytes.Contains(mutated, []byte(opaqueCursor)) {
		t.Fatalf("serialized-byte assertion is not mutation-sensitive: %s", mutated)
	}
}

// A refusal marked not accepted keeps its code, message and category, and says
// the request wasn't carried out and isn't to be retried.
func TestNotAcceptedMarksARefusalKeepingWhatItSaid(t *testing.T) {
	marked := InvalidParams("cwd is not a directory").NotAccepted("mutation-1")
	data, ok := marked.Data.(ErrorData)
	if !ok {
		t.Fatalf("data = %#v, want ErrorData", marked.Data)
	}
	if marked.Code != CodeInvalidParams || marked.Message != "cwd is not a directory" || data.EvenerErrorInfo != ErrorInvalidParams {
		t.Fatalf("marked = %+v, want the refusal's own code, message and category", marked)
	}
	want := ErrorData{
		EvenerErrorInfo:  ErrorInvalidParams,
		ClientMutationID: "mutation-1",
		MutationOutcome:  MutationOutcomeNotAccepted,
		RetryDisposition: RetryDispositionNone,
	}
	if data != want {
		t.Fatalf("data = %+v, want %+v", data, want)
	}
	// Data of another shape gives way to the standard data, so the outcome is
	// always readable.
	other := WireError{Code: CodeInternalError, Message: "boom", Data: map[string]string{"x": "y"}}.NotAccepted("")
	if data, _ := other.Data.(ErrorData); data.MutationOutcome != MutationOutcomeNotAccepted {
		t.Fatalf("data = %#v, want the not-accepted outcome", other.Data)
	}
}

// A refusal whose data wraps the standard data keeps the wrapper: its
// category and its own fields stay, with the outcome marked on the data it
// embeds.
func TestNotAcceptedKeepsWrappedData(t *testing.T) {
	marked := InvalidHostField("hostname", "hostname is taken").NotAccepted("mutation-2")
	data, ok := marked.Data.(HostFieldErrorData)
	if !ok {
		t.Fatalf("data = %#v, want HostFieldErrorData kept", marked.Data)
	}
	want := HostFieldErrorData{
		EvenerErrorInfo:  ErrorInvalidHostField,
		ClientMutationID: "mutation-2",
		MutationOutcome:  MutationOutcomeNotAccepted,
		RetryDisposition: RetryDispositionNone,
		Field:            "hostname",
	}
	if data != want {
		t.Fatalf("data = %+v, want %+v", data, want)
	}
	// On the wire the fields sit side by side, as a client reads them.
	raw, err := json.Marshal(marked.Data)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`"evenerErrorInfo":"invalidHostField"`, `"field":"hostname"`, `"mutationOutcome":"notAccepted"`} {
		if !bytes.Contains(raw, []byte(part)) {
			t.Fatalf("wire data %s lacks %s", raw, part)
		}
	}
	// The error it was marked from is left as it was.
	original := InvalidHostField("hostname", "hostname is taken")
	_ = original.NotAccepted("x")
	if data := original.Data.(HostFieldErrorData); data.MutationOutcome != "" {
		t.Fatalf("original data = %+v, want it unmarked", data)
	}

	lifecycle := WireError{Code: CodeUnavailable, Message: "stopping", Data: LifecycleErrorData{
		ErrorData:       ErrorData{EvenerErrorInfo: ErrorSessionUnavailable},
		LifecycleReason: "stopping",
		Retryable:       true,
	}}.NotAccepted("")
	if data, ok := lifecycle.Data.(LifecycleErrorData); !ok || data.LifecycleReason != "stopping" ||
		data.EvenerErrorInfo != ErrorSessionUnavailable || data.MutationOutcome != MutationOutcomeNotAccepted {
		t.Fatalf("data = %#v, want the lifecycle data kept and marked", lifecycle.Data)
	}
}

// The standard data is read from plain or wrapped error data alike, and from
// nothing else.
func TestErrorDataOfReadsPlainAndWrappedData(t *testing.T) {
	if data, ok := ErrorDataOf(InvalidParams("bad").Data); !ok || data.EvenerErrorInfo != ErrorInvalidParams {
		t.Fatalf("plain = %+v, %v; want its ErrorData", data, ok)
	}
	if data, ok := ErrorDataOf(InvalidHostField("hostname", "taken").Data); !ok || data.EvenerErrorInfo != ErrorInvalidHostField {
		t.Fatalf("wrapped = %+v, %v; want the ErrorData it embeds", data, ok)
	}
	for _, other := range []any{nil, map[string]any{"evenerErrorInfo": "x"}, struct{ Name string }{"x"}} {
		if data, ok := ErrorDataOf(other); ok {
			t.Fatalf("ErrorDataOf(%#v) = %+v, want none", other, data)
		}
	}
}

// TestBackpressureRefusalCarriesTheTransientEnvelope pins the wire shape of
// the hub's high-water backpressure refusal: the unavailable code, the
// connectionBackpressure discriminant, and the mutation envelope that makes
// the shared dispatcher treat the refusal as transient — notAccepted plus an
// automatic retry disposition, which a terminal refusal never pairs. cause
// names the queue's saturation, the one refusal this discriminant carries.
func TestBackpressureRefusalCarriesTheTransientEnvelope(t *testing.T) {
	err := BackpressureRefusal("cmid-7", "the hub's inbound queue is busy and did not accept this message")
	if err.Code != CodeUnavailable {
		t.Fatalf("Code = %d, want CodeUnavailable (-32014)", err.Code)
	}
	if err.Message != "the hub's inbound queue is busy and did not accept this message" {
		t.Fatalf("Message = %q", err.Message)
	}
	want := ErrorData{
		EvenerErrorInfo:  ErrorConnectionBackpressure,
		ClientMutationID: "cmid-7",
		MutationOutcome:  MutationOutcomeNotAccepted,
		RetryDisposition: RetryDispositionAutomatic,
		Cause:            BackpressureCauseQueueSaturated,
	}
	data, ok := err.Data.(ErrorData)
	if !ok || data != want {
		t.Fatalf("Data = %#v, want %+v", err.Data, want)
	}
	encoded, marshalErr := json.Marshal(err)
	if marshalErr != nil {
		t.Fatalf("marshal WireError: %v", marshalErr)
	}
	const originalWire = `{"code":-32014,"message":"the hub's inbound queue is busy and did not accept this message","data":{"evenerErrorInfo":"connectionBackpressure","clientMutationId":"cmid-7","mutationOutcome":"notAccepted","retryDisposition":"automatic","cause":"queueSaturated"}}`
	if string(encoded) != originalWire {
		t.Fatalf("automatic refusal wire = %s, want %s", encoded, originalWire)
	}
	for _, part := range []string{
		`"evenerErrorInfo":"connectionBackpressure"`,
		`"clientMutationId":"cmid-7"`,
		`"mutationOutcome":"notAccepted"`,
		`"retryDisposition":"automatic"`,
		`"cause":"queueSaturated"`,
	} {
		if !bytes.Contains(encoded, []byte(part)) {
			t.Fatalf("wire error %s lacks %s", encoded, part)
		}
	}
	hardCap := HardCapRefusal("cmid-8", "queue full")
	hardData, ok := hardCap.Data.(ErrorData)
	if !ok || hardCap.Code != CodeUnavailable || hardCap.Message != "queue full" || hardData != (ErrorData{
		EvenerErrorInfo: ErrorConnectionBackpressure, ClientMutationID: "cmid-8", MutationOutcome: MutationOutcomeNotAccepted,
		RetryDisposition: RetryDispositionNone, Cause: BackpressureCauseQueueSaturated,
	}) {
		t.Fatalf("hard-cap refusal = %+v, want notAccepted with no automatic retry", hardCap)
	}
	hardEncoded, marshalErr := json.Marshal(hardCap)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	const hardCapWire = `{"code":-32014,"message":"queue full","data":{"evenerErrorInfo":"connectionBackpressure","clientMutationId":"cmid-8","mutationOutcome":"notAccepted","retryDisposition":"none","cause":"queueSaturated"}}`
	if string(hardEncoded) != hardCapWire {
		t.Fatalf("hard-cap refusal wire = %s, want %s", hardEncoded, hardCapWire)
	}
}

// TestRetrySafeMutationMethod pins the retry-safe set the hub refuses in band
// for backpressure; the TypeScript dispatcher takes the same list from the
// generated RETRY_SAFE_MUTATION_METHODS. thread/start is the known exclusion
// (it can refuse after the session spawned, #3184) and ping is a connection
// method, never a mutation.
func TestRetrySafeMutationMethod(t *testing.T) {
	known := map[string]bool{}
	for _, m := range Methods {
		known[m.Name] = true
	}
	for _, name := range RetrySafeMutationMethods {
		if !known[name] {
			t.Errorf("retry-safe method %q is not in the method catalog", name)
		}
		if !RetrySafeMutationMethod(name) {
			t.Errorf("RetrySafeMutationMethod(%q) = false, want true", name)
		}
	}
	for _, name := range []string{MethodThreadStart, MethodPing, "turn/bogus", ""} {
		if RetrySafeMutationMethod(name) {
			t.Errorf("RetrySafeMutationMethod(%q) = true, want false", name)
		}
	}
}

// Every method ValidateMutationParams requires a clientMutationId for is
// deduplicated by that id on the daemon, so a resend is a replay no-op and the
// method is retry-safe.
func TestMutationsRequiringClientMutationIDAreRetrySafe(t *testing.T) {
	for method, fields := range mutationRequiredFields {
		if !slices.Contains(fields, "clientMutationId") {
			continue
		}
		if !RetrySafeMutationMethod(method) {
			t.Errorf("%q requires clientMutationId but is not retry-safe", method)
		}
	}
}

// A wire client decodes error data as the typed ErrorData on some paths and as
// a generic map on others, and a typed refusal may embed ErrorData. The
// decoded read and the mutation stamp treat every such shape alike.
func TestDecodedErrorDataReadsAndStampsEveryShape(t *testing.T) {
	typed := ErrorData{EvenerErrorInfo: ErrorSessionUnavailable, ClientMutationID: "m1", Cause: "c"}
	shapes := map[string]any{
		"typed": typed,
		"map": map[string]any{
			"evenerErrorInfo": string(ErrorSessionUnavailable), "clientMutationId": "m1", "cause": "c",
		},
		"embedded": HostFieldErrorData{ErrorData: typed, Field: "address"},
	}
	for name, data := range shapes {
		t.Run(name, func(t *testing.T) {
			got, ok := DecodedErrorData(data)
			if !ok || got != typed {
				t.Fatalf("DecodedErrorData = %+v, %v; want %+v", got, ok, typed)
			}
		})
	}
	for _, other := range []any{nil, "text", struct{ Name string }{"x"}} {
		if got, ok := DecodedErrorData(other); ok && got != (ErrorData{}) {
			t.Fatalf("DecodedErrorData(%#v) = %+v, want none", other, got)
		}
	}

	for _, name := range []string{"typed", "map"} {
		t.Run("stamp "+name, func(t *testing.T) {
			original := shapes[name]
			stamped, ok := WireError{Data: original}.WithMutation("m2", MutationOutcomeUnknown, RetryDispositionBlocked)
			if !ok {
				t.Fatal("WithMutation refused a shape it stamps")
			}
			got, _ := DecodedErrorData(stamped.Data)
			if got.ClientMutationID != "m2" || got.MutationOutcome != MutationOutcomeUnknown ||
				got.RetryDisposition != RetryDispositionBlocked || got.EvenerErrorInfo != ErrorSessionUnavailable || got.Cause != "c" {
				t.Fatalf("stamped = %+v, want the three fields set and the rest kept", got)
			}
			if before, _ := DecodedErrorData(original); before.ClientMutationID != "m1" {
				t.Fatalf("original data was modified: %+v", before)
			}
			idOnly, _ := WireError{Data: original}.WithMutation("m3", "", "")
			got, _ = DecodedErrorData(idOnly.Data)
			if got.ClientMutationID != "m3" || got.MutationOutcome != "" || got.RetryDisposition != "" {
				t.Fatalf("id-only stamp = %+v, want only the id changed", got)
			}
		})
	}
	for _, other := range []any{nil, HostFieldErrorData{ErrorData: typed}, "text"} {
		if _, ok := (WireError{Data: other}).WithMutation("m2", "", ""); ok {
			t.Fatalf("WithMutation stamped %#v, want it left alone", other)
		}
	}
}

func TestOutlineUnsupportedCarriesItsDistinctDiscriminant(t *testing.T) {
	err := OutlineUnsupported()
	if err.Code != CodeInvalidParams {
		t.Fatalf("OutlineUnsupported code = %d, want CodeInvalidParams (%d)", err.Code, CodeInvalidParams)
	}
	if err.Code == CodeMethodNotFound {
		t.Fatal("OutlineUnsupported must never read as an unknown method")
	}
	data, ok := DecodedErrorData(err.Data)
	if !ok || data.EvenerErrorInfo != ErrorOutlineUnsupported {
		t.Fatalf("OutlineUnsupported data = %+v, %v; want %q", data, ok, ErrorOutlineUnsupported)
	}
	if !IsOutlineUnsupported(err) {
		t.Fatal("IsOutlineUnsupported rejected the constructor's own error")
	}
	if !IsOutlineUnsupported(fmt.Errorf("wrapped: %w", err)) {
		t.Fatal("IsOutlineUnsupported did not unwrap")
	}
	decoded := WireError{Code: CodeInvalidParams, Message: "refused", Data: map[string]any{
		"evenerErrorInfo": string(ErrorOutlineUnsupported),
	}}
	if !IsOutlineUnsupported(decoded) {
		t.Fatal("IsOutlineUnsupported rejected a wire-decoded discriminant")
	}
	if IsOutlineUnsupported(InvalidParams("bad")) {
		t.Fatal("IsOutlineUnsupported accepted a different invalid-params error")
	}
	if IsOutlineUnsupported(WireError{Code: CodeMethodNotFound, Message: "unknown method"}) {
		t.Fatal("IsOutlineUnsupported accepted an unknown-method error")
	}
}

func TestHarnessMissingErrorDataDiagnosticIsOptional(t *testing.T) {
	decode := func(data any) map[string]any {
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return got
	}

	bare := decode(HarnessUnavailable("m", "prog", "install").Data)
	for _, key := range []string{"diagnostic", "diagnosticText"} {
		if _, present := bare[key]; present {
			t.Fatalf("%q present on a failure that built no diagnostic: %v", key, bare)
		}
	}

	data := HarnessUnavailable("m", "prog", "install").Data.(HarnessMissingErrorData)
	data.Diagnostic = &HarnessDiagnostic{ID: "h", Class: "harness_error"}
	data.DiagnosticText = "TEXT-MARKER"
	got := decode(data)
	diagnostic, ok := got["diagnostic"].(map[string]any)
	if !ok || diagnostic["class"] != "harness_error" {
		t.Fatalf("diagnostic = %v, want class harness_error", got["diagnostic"])
	}
	if got["diagnosticText"] != "TEXT-MARKER" {
		t.Fatalf("diagnosticText = %v, want round trip", got["diagnosticText"])
	}
}

// The hub's voice bridge keeps speech when a read is cut by a replaced daemon
// connection. That classification relies on these read errors carrying the
// automatic retry marker; a plain SessionUnavailable is fatal there.
func TestRetryableSessionUnavailableIsAutomaticallyRetryable(t *testing.T) {
	err := RetryableSessionUnavailable("relay connection ended before route publication")
	if err.Code != CodeUnavailable {
		t.Fatalf("code = %d, want unavailable", err.Code)
	}
	data, ok := DecodedErrorData(err.Data)
	if !ok || data.EvenerErrorInfo != ErrorSessionUnavailable || data.RetryDisposition != RetryDispositionAutomatic {
		t.Fatalf("data = %+v, want sessionUnavailable with automatic retry", data)
	}
}

func TestManagerCreatePostSpawnFailurePreservesOriginalData(t *testing.T) {
	original := WireError{Code: CodeConflict, Message: "read confirmation failed", Data: struct {
		ErrorData
		Detail string `json:"detail"`
	}{ErrorData: ErrorData{EvenerErrorInfo: ErrorConflict, ClientMutationID: "original-id", Cause: "ownerRead", RetryDisposition: RetryDispositionAutomatic}, Detail: "retained"}}
	partial := original.WithThreadStartPartial("local:created", "instance-1")
	if partial.Code != original.Code || partial.Message != original.Message {
		t.Fatalf("original envelope changed: %+v", partial)
	}
	if _, ok := partial.Data.(ThreadStartPartialErrorData); !ok {
		t.Fatalf("partial data is %T, want typed partial data", partial.Data)
	}
	encoded, err := json.Marshal(partial.Data)
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		ThreadStartPartialErrorData
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatal(err)
	}
	if data.EvenerErrorInfo != ErrorConflict || data.ClientMutationID != "original-id" || data.Cause != "ownerRead" || data.Detail != "retained" || data.RetryDisposition != RetryDispositionBlocked || data.CreatedRef != "local:created" || data.CreatedInstanceID != "instance-1" {
		t.Fatalf("classified partial data: %s", encoded)
	}
	if RetrySafeMutationMethod(MethodThreadStart) {
		t.Fatal("thread/start must not be an automatic retry-safe mutation")
	}
}
