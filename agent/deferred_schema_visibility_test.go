package agent

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func newSchemaVisibilitySession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai", steps...)
	return newSession(t, withAdapter(adapter), withStateDir(t.TempDir())), adapter
}

func TestDeferredSchemaLookupSuppliesLaterSkill(t *testing.T) {
	t.Parallel()
	const name = "doctor_evener"
	sess, adapter := newSchemaVisibilitySession(t,
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "lookup", Name: "tool_search", Arguments: json.RawMessage(`{"names":["doctor_evener"],"intent":"Inspecting the doctor tool"}`)})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(useSkillCall("skill", "doctoring-evener"))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	)
	if _, err := sess.ProcessInput(tripwireCtx(t), "inspect then load", nil); err != nil {
		t.Fatal(err)
	}
	reqs := threeSchemaRequests(t, adapter)
	if result, ok := liveDelegateToolResult(reqs[2], "skill"); !ok || result.IsError {
		t.Fatalf("skill load failed: present=%v result=%+v", ok, result)
	}
	want := toolcatalog.EncodeLiveToolSchema(toolcatalog.WireDeferredToolDef(sess.reg.Get(name).Definition, sess.toolNameMap()))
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
	sess, adapter := newSchemaVisibilitySession(t)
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

func TestDeferredSchemaDiskBackedNoticeStillVisible(t *testing.T) {
	t.Parallel()
	const name = "read_transcript"
	sess, adapter := newSchemaVisibilitySession(t)
	sess.contextMgr.PreserveRecentTurns = 2
	ctx := tripwireCtx(t)
	for _, input := range []string{"first", "unrelated", "another", "repeat"} {
		if input == "repeat" {
			diskBacked := false
			for _, turn := range residentHistoryCopy(sess) {
				if turn.BodyStub == nil {
					continue
				}
				hydrated, err := sess.hydration.HydrateTurn(ctx, sess.TranscriptPath(), sess.stateDir, turn, true)
				if err != nil {
					t.Fatal(err)
				}
				if len(schemaItemsInText(hydrated.Message.Text(), name)) == 1 {
					diskBacked = true
					break
				}
			}
			if !diskBacked {
				t.Fatal("fixture did not leave the original notice disk-backed between inputs")
			}
		}
		if input == "first" || input == "repeat" {
			adapter.appendSteps(func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(useSkillCall(input, "reading-transcripts"))
			})
		}
		adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 6 {
		t.Fatalf("got %d requests, want 6", len(reqs))
	}
	first := requestNoticeSchemas(reqs[1], name)
	before := requestNoticeSchemas(reqs[4], name)
	if len(first) != 1 || len(before) != 1 || !bytes.Equal(first[0], before[0]) {
		t.Fatal("the complete original definition must still be in the request before reloading the skill")
	}
	after := requestNoticeSchemas(reqs[5], name)
	if len(after) != 1 || !bytes.Equal(after[0], before[0]) {
		t.Errorf("after reloading the skill with its definition still visible: got %d copies, want 1 unchanged", len(after))
	}
}

// Queue the entries during the first model call so communicate drains them
// before the next input loads the skill.
func newSchemaInboxSession(t *testing.T, id string, queueEntries func()) (*Session, *fakeAdapter) {
	t.Helper()
	return newSchemaVisibilitySession(t,
		func(llm.Request) llm.Response {
			queueEntries()
			return agenttest.ToolCallResponse(communicateCall(id, "ok"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(useSkillCall("skill", "reading-transcripts"))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	)
}

func threeSchemaRequests(t *testing.T, adapter *fakeAdapter) []llm.Request {
	t.Helper()
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	return reqs
}

func TestDeferredSchemaClippedCommunicateInbox(t *testing.T) {
	t.Run("tail", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncTail, false) })
	t.Run("tail_with_quoted_notice", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncTail, true) })
	t.Run("head", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncHead, false) })
}

func testClippedSchemaInbox(t *testing.T, strategy schema.TruncationStrategy, withQuote bool) {
	t.Parallel()
	const reader, finder = "read_transcript", "find_session_transcripts"
	var sess *Session
	var first, last, quote string
	sess, adapter := newSchemaInboxSession(t, "terminal", func() {
		sess.steerToolRoundSchemaDisclosures(toolRoundDisclosures{skillNames: []string{"reading-transcripts"}})
		notices := sess.SteeringQueueSnapshot()
		if len(notices) != 1 {
			t.Fatalf("queued %d notices, want 1", len(notices))
		}
		escapedItem := func(name string) string {
			t.Helper()
			items := schemaItemsInText(notices[0].Text, name)
			if len(items) != 1 {
				t.Fatalf("queued %d items for %s, want 1", len(items), name)
			}
			quoted, err := json.Marshal(string(items[0]))
			if err != nil {
				t.Fatal(err)
			}
			return string(quoted[1 : len(quoted)-1])
		}
		first, last = escapedItem(reader), escapedItem(finder)
		limit := utf8.RuneCountInString(last) + 128
		if strategy == schema.TruncHead {
			limit = utf8.RuneCountInString(first) + 256
		}
		if withQuote {
			// The ordinary entry quotes even the original notice's framing.
			if err := sess.Steer(notices[0].Text); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(notices[0].Text)
			if err != nil {
				t.Fatal(err)
			}
			quote = string(encoded[1 : len(encoded)-1])
			limit += utf8.RuneCountInString(quote) + 3 // "," between inbox entries
		}
		sess.reg.OverrideLimits(map[string]schema.ToolOutputLimit{
			"communicate": {MaxChars: limit, Strategy: strategy},
		})
	})
	ctx := tripwireCtx(t)
	for _, input := range []string{"end with a pending notice", "load the skill"} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := threeSchemaRequests(t, adapter)
	inbox := requestToolResult(reqs[1], "terminal")
	notice := inbox
	if withQuote {
		var ok bool
		notice, _, ok = strings.Cut(inbox, `","`+quote+`"`)
		if !ok {
			t.Fatal("fixture lost the separately quoted inbox entry")
		}
	}
	keepsReader := strategy == schema.TruncHead
	if json.Valid([]byte(inbox)) || strings.Contains(notice, first) != keepsReader || strings.Contains(notice, last) == keepsReader || !strings.Contains(inbox, "artifact:") {
		t.Fatal("fixture must retain the selected complete item in a clipped result with an artifact pointer")
	}
	wantReader, wantFinder := 1, 0
	if keepsReader {
		wantReader, wantFinder = 0, 1
	}
	// The artifact pointer is already a real reader trigger before the next
	// skill call. A clipped reader is due there; a retained one stays silent.
	if got := len(requestNoticeSchemas(reqs[1], reader)); got != wantReader {
		t.Errorf("automatic reader definitions at the artifact pointer: got %d, want %d", got, wantReader)
	}
	for name, want := range map[string]int{reader: wantReader, finder: wantFinder} {
		if got := len(requestNoticeSchemas(reqs[2], name)) - len(requestNoticeSchemas(reqs[0], name)); got != want {
			t.Errorf("new %s definitions after inbox clipping: got %d, want %d", name, got, want)
		}
	}
}

func TestDeferredSchemaPartialInboxQuoteCannotStandInForLostNotice(t *testing.T) {
	t.Parallel()
	const name = "read_transcript"
	const begin, quote = "ordinary-entry-start:", "ordinary-quotation:"
	var sess *Session
	var encodedItem string
	sess, adapter := newSchemaInboxSession(t, "inbox", func() {
		sess.steerToolRoundSchemaDisclosures(toolRoundDisclosures{needReadTranscript: true})
		pending := sess.SteeringQueueSnapshot()
		if len(pending) != 1 {
			t.Fatalf("queued %d notices, want 1", len(pending))
		}
		items := schemaItemsInText(pending[0].Text, name)
		if len(items) != 1 {
			t.Fatalf("queued %d definitions, want 1", len(items))
		}
		encoded, err := json.Marshal(string(items[0]))
		if err != nil {
			t.Fatal(err)
		}
		encodedItem = string(encoded[1 : len(encoded)-1])
		ordinary := begin + strings.Repeat("x", len(encoded)+1024) + quote + string(items[0])
		if err := sess.Steer(ordinary); err != nil {
			t.Fatal(err)
		}
		sess.reg.OverrideLimits(map[string]schema.ToolOutputLimit{
			"communicate": {MaxChars: utf8.RuneCountInString(encodedItem) + 256, Strategy: schema.TruncTail},
		})
	})
	for _, input := range []string{"end turn", "load skill"} {
		if _, err := sess.ProcessInput(tripwireCtx(t), input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := threeSchemaRequests(t, adapter)
	inbox := requestToolResult(reqs[1], "inbox")
	if json.Valid([]byte(inbox)) || strings.Contains(inbox, begin) || strings.Count(inbox, encodedItem) != 1 || !strings.Contains(inbox, quote+encodedItem) {
		t.Fatal("fixture must drop the genuine notice and retain the complete item only in the tail of the ordinary quote")
	}
	if got := len(requestNoticeSchemas(reqs[2], name)) - len(requestNoticeSchemas(reqs[0], name)); got != 1 {
		t.Fatalf("automatic definitions after only an ordinary quotation remained: got %d, want 1", got)
	}
}

func TestDeferredSchemaOrdinaryInboxQuoteDoesNotReplaceFirstNotice(t *testing.T) {
	t.Parallel()
	source := newSession(t)
	source.steerToolRoundSchemaDisclosures(toolRoundDisclosures{needReadTranscript: true})
	notice, ok := source.popSteeringHead()
	if !ok {
		t.Fatal("source session did not produce the definition")
	}
	var sess *Session
	sess, adapter := newSchemaInboxSession(t, "inbox", func() {
		if err := sess.Steer(notice.Text); err != nil {
			t.Fatal(err)
		}
	})
	ctx := tripwireCtx(t)
	for _, input := range []string{"end turn", "load skill"} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := threeSchemaRequests(t, adapter)
	var body struct{ Inbox []string }
	if err := json.Unmarshal([]byte(requestToolResult(reqs[1], "inbox")), &body); err != nil || len(body.Inbox) != 1 || body.Inbox[0] != notice.Text {
		t.Fatalf("expected the complete ordinary quote in the inbox: entries=%d err=%v", len(body.Inbox), err)
	}
	if got := len(requestNoticeSchemas(reqs[2], "read_transcript")) - len(requestNoticeSchemas(reqs[1], "read_transcript")); got != 1 {
		t.Fatalf("new automatic definitions after ordinary quote: got %d, want 1", got)
	}
}

func TestDeferredSchemaRecoverySharesBatchWithSiblings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		label, name, args string
		lookup            bool
		wantAuto          int
	}{
		{"parallel failures", "job_status", `{}`, false, 1},
		{"parallel lookup", "job_status", `{}`, true, 0},
		{"lookup after serial failure", "manage_worktree", `{"operation":"bogus"}`, true, 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			dir := t.TempDir()
			initGitRepo(t, dir)
			calls := []llm.ToolCallData{
				{ID: "invalid-1", Name: tc.name, Arguments: json.RawMessage(tc.args)},
				{ID: "invalid-2", Name: tc.name, Arguments: json.RawMessage(tc.args)},
			}
			if tc.lookup {
				args, err := json.Marshal(map[string]any{"names": []string{tc.name}, "intent": "Checking the schema"})
				if err != nil {
					t.Fatal(err)
				}
				calls = append(calls, llm.ToolCallData{ID: "lookup", Name: "tool_search", Arguments: args})
			}
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response { return agenttest.ToolCallResponse(calls...) },
				func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
			)
			sess := newSession(t, withDir(dir), withAdapter(adapter), withStateDir(t.TempDir()), withEnvironmentSnapshot())
			if _, err := sess.ProcessInput(tripwireCtx(t), "try the batch", nil); err != nil {
				t.Fatal(err)
			}
			reqs := adapter.Requests()
			if len(reqs) != 2 {
				t.Fatalf("got %d requests, want 2", len(reqs))
			}
			req := reqs[1]
			auto := len(requestNoticeSchemas(req, tc.name))
			for _, call := range calls {
				result, ok := liveDelegateToolResult(req, call.ID)
				if !ok || result.IsError != (call.ID != "lookup") {
					t.Fatalf("fixture: %s present=%t IsError=%t", call.ID, ok, result.IsError)
				}
				text, _ := result.Content.(string)
				n := len(schemaItemsInText(text, tc.name))
				if call.ID == "lookup" {
					if n != 1 {
						t.Fatalf("explicit lookup returned %d items, want 1", n)
					}
				} else {
					auto += n
				}
			}
			if auto != tc.wantAuto {
				t.Errorf("got %d automatic definitions in the batch, want %d", auto, tc.wantAuto)
			}
		})
	}
}

func TestDeferredSchemaPendingNoticeSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	trigger := toolRoundDisclosures{needReadTranscript: true}
	sess.steerToolRoundSchemaDisclosures(trigger)
	pending := sess.SteeringQueueSnapshot()
	id := sess.ID()
	sess.Close()
	if len(pending) != 1 {
		t.Fatalf("queued %d notices, want 1", len(pending))
	}
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	if items := restored.SteeringQueueSnapshot(); len(items) != 1 || items[0].Text != pending[0].Text {
		t.Fatalf("restored %d notices, want the original notice before any new disclosure", len(items))
	}
	restored.steerToolRoundSchemaDisclosures(trigger)
	items := restored.SteeringQueueSnapshot()
	if len(items) != 1 || items[0].Text != pending[0].Text {
		t.Errorf("repeat trigger on restore left %d queued notices, want only the original", len(items))
	}
}

func TestDeferredSchemaAbandonedNoticeAndUserEchoDoNotSuppressDelivery(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir()))
	trigger := toolRoundDisclosures{needReadTranscript: true}
	sess.steerToolRoundSchemaDisclosures(trigger)
	first, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("fixture did not enqueue a notice")
	}
	// The original was removed without delivery. A user quotes its exact bytes.
	echo := schema.NewTurn(schema.TurnUserInput, llm.User(first.Text))
	sess.recordTurn(echo, echo)
	sess.steerToolRoundSchemaDisclosures(trigger)
	second := sess.SteeringQueueSnapshot()
	if len(second) != 1 || second[0].Text != first.Text {
		t.Errorf("trigger after abandoned delivery left %d notices, want one fresh copy", len(second))
	}
}
