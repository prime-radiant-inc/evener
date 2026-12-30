package appsource

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

// FuzzRemoteThreadRewrite feeds arbitrary JSON to the decoders that move a
// remote hub's thread into this controller's namespace. A newer hub may send
// fields this one does not know, so the rewrite may change only what it owns:
// the source, the host-local probe facts, the capability mask, and references
// from "local:" to the host's name.
func FuzzRemoteThreadRewrite(f *testing.F) {
	for _, seed := range []string{
		`null`, `{}`, `[]`, `{"evener":null}`, `{"evener":{"ref":7}}`, `{"evener":{"ref":"job:1"}}`,
		`{"id":"t1","source":"local","newer":{"deep":[1,"local:t1"]},"evener":{"ref":"local:t1","parentRef":"local:p","crashed":true,"quietForMs":3,"probeState":"fresh","newer":1.50,"capabilities":{"steer":true}}}`,
		`{"evener":{"ref":"local:t1","pendingEscalations":[{"ref":"local:t1","escalationId":"e","newer":true},{"ref":"proj:p:t"},7],"pendingMutations":[{"actor":{"kind":"manager","managerRef":"local:m","newer":"a"},"newer":"b"}]}}`,
		`{"evener":{"ref":"local:t1","diagnostics":{"jobs":[{"transcriptRef":"job:1","newer":1},{"transcriptRef":"local:c"}],"delegates":[{"childRef":"local:c","message":{"transcriptRef":"local:c"}}]}}}`,
		`{"turns":[{"id":"turn","newer":1,"items":[{"id":"i","newer":2,"type":"toolCall","toolName":"delegate","output":"{\"delegate_id\":\"d\",\"transcript_ref\":\"local:c\",\"newer\":3} note"}]}]}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		source := NewRemoteHubSource("host", nil, nil)
		out, err := source.translateThreadRaw(raw, appwire.ThreadCapabilities{})
		if err != nil {
			return
		}
		before, after := decodeForRewrite(t, raw), decodeForRewrite(t, out)
		if thread, ok := before.(map[string]any); ok {
			thread["source"] = "host"
			if evener, ok := thread["evener"].(map[string]any); ok {
				for _, local := range []string{"quietForMs", "probeState", "crashed"} {
					delete(evener, local)
				}
				if got, ok := after.(map[string]any)["evener"].(map[string]any); ok && evener["capabilities"] != nil {
					evener["capabilities"] = got["capabilities"]
				}
			}
		}
		requireOnlyRefsMoved(t, "thread", before, after)
	})
}

func decodeForRewrite(t *testing.T, raw []byte) any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return value
}

// requireOnlyRefsMoved fails unless after is before with some "local:" strings
// renamed to "host:". A tool's output is JSON inside a string, with optional
// text after it, so a changed string is compared the same way.
func requireOnlyRefsMoved(t *testing.T, path string, before, after any) {
	t.Helper()
	switch was := before.(type) {
	case map[string]any:
		now, ok := after.(map[string]any)
		if !ok || len(now) != len(was) {
			t.Fatalf("%s: %v became %v", path, before, after)
		}
		for key, value := range was {
			got, kept := now[key]
			if !kept {
				t.Fatalf("%s.%s was dropped", path, key)
			}
			requireOnlyRefsMoved(t, path+"."+key, value, got)
		}
	case []any:
		now, ok := after.([]any)
		if !ok || len(now) != len(was) {
			t.Fatalf("%s: %v became %v", path, before, after)
		}
		for i := range was {
			requireOnlyRefsMoved(t, path+"[]", was[i], now[i])
		}
	case string:
		now, ok := after.(string)
		if !ok {
			t.Fatalf("%s: %q became %v", path, was, after)
		}
		if now == was {
			return
		}
		if rest, local := strings.CutPrefix(was, "local:"); local && now == "host:"+rest {
			return
		}
		wasFields, wasText, wasJSON := decodeLeadingJSONObject(was)
		nowFields, nowText, nowJSON := decodeLeadingJSONObject(now)
		if !wasJSON || !nowJSON || wasText != nowText {
			t.Fatalf("%s: %q became %q", path, was, now)
		}
		requireOnlyRefsMoved(t, path+"(json)", rawFields(t, wasFields), rawFields(t, nowFields))
	default:
		if before != after {
			t.Fatalf("%s: %v became %v", path, before, after)
		}
	}
}

func rawFields(t *testing.T, fields map[string]json.RawMessage) map[string]any {
	t.Helper()
	out := make(map[string]any, len(fields))
	for key, raw := range fields {
		out[key] = decodeForRewrite(t, raw)
	}
	return out
}
