package agent

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestDeferredSchemaLookupSuppliesLaterSkill(t *testing.T) {
	t.Parallel()
	const name = "doctor_evener"
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "lookup", Name: "tool_search", Arguments: json.RawMessage(`{"names":["doctor_evener"],"intent":"Inspecting the doctor tool"}`)})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(useSkillCall("skill", "doctoring-evener"))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	)
	sess := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := sess.ProcessInput(tripwireCtx(t), "inspect then load", nil); err != nil {
		t.Fatal(err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	if result, ok := liveDelegateToolResult(reqs[2], "skill"); !ok || result.IsError {
		t.Fatalf("skill load failed: present=%v result=%+v", ok, result)
	}
	want := encodeLiveToolSchema(wireDeferredToolDef(sess.reg.Get(name).Definition, sess.toolNameMap()))
	for _, req := range reqs[1:] {
		if items := schemaItemsInText(requestToolResult(req, "lookup"), name); len(items) != 1 || string(items[0]) != want {
			t.Fatal("request lost the complete explicit definition")
		}
		if got := len(requestNoticeSchemas(req, name)); got != 0 {
			t.Fatalf("got %d automatic definitions alongside the retained lookup, want 0", got)
		}
	}
}

func TestDeferredSchemaTracksLatestVisibleVersion(t *testing.T) {
	t.Parallel()
	const name = "read_transcript"
	adapter := newFakeAdapter("openai")
	sess := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	ctx := tripwireCtx(t)
	loadAndLookUp := func(label string, wantNew int) json.RawMessage {
		t.Helper()
		id := "lookup-" + label
		adapter.appendSteps(func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(useSkillCall("skill-"+label, "reading-transcripts"))
		})
		adapter.appendSteps(func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "tool_search", Arguments: json.RawMessage(`{"names":["read_transcript"],"intent":"Inspecting the reader"}`)})
		})
		adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
		start := len(adapter.Requests())
		if _, err := sess.ProcessInput(ctx, label, nil); err != nil {
			t.Fatal(err)
		}
		reqs := adapter.Requests()[start:]
		if len(reqs) != 3 {
			t.Fatalf("%s: got %d requests, want 3", label, len(reqs))
		}
		before := requestNoticeSchemas(reqs[0], name)
		after := requestNoticeSchemas(reqs[1], name)
		var lookup []json.RawMessage
		if err := json.NewDecoder(strings.NewReader(requestToolResult(reqs[2], id))).Decode(&lookup); err != nil || len(lookup) != 1 {
			t.Fatalf("%s: explicit lookup returned %d items: %v", label, len(lookup), err)
		}
		if added := len(after) - len(before); added != wantNew {
			t.Errorf("%s: got %d new automatic definitions, want %d", label, added, wantNew)
		} else if added == 1 && !bytes.Equal(after[len(before)], lookup[0]) {
			t.Errorf("%s: automatic and explicit definitions differ", label)
		}
		return lookup[0]
	}
	replace := func(def llm.ToolDefinition) {
		t.Helper()
		rt := sess.reg.Get(def.Name)
		rt.Definition, rt.Schema = def, nil
		if err := sess.reg.Register(*rt); err != nil {
			t.Fatal(err)
		}
		sess.mu.Lock()
		sess.rebuildToolDefsCache()
		sess.mu.Unlock()
	}

	original := sess.reg.Get(name).Definition
	a := loadAndLookUp("first", 1)
	unrelated := sess.reg.Get("job_stop").Definition
	unrelated.Description += " (updated)"
	replace(unrelated)
	loadAndLookUp("unrelated", 0)
	b := original
	b.Parameters = maps.Clone(original.Parameters)
	b.Parameters["minProperties"] = 1
	replace(b)
	if bytes.Equal(loadAndLookUp("constraint", 1), a) {
		t.Fatal("fixture failed to change the wired parameters")
	}
	replace(original)
	if !bytes.Equal(loadAndLookUp("rollback", 1), a) {
		t.Fatal("fixture failed to restore the original wired definition")
	}
	loadAndLookUp("repeat", 0)
	c := original
	c.Description += " (updated)"
	replace(c)
	if bytes.Equal(loadAndLookUp("description", 1), a) {
		t.Fatal("fixture failed to change the wired description")
	}
}
