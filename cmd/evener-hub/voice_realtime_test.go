package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/test/e2e/fakellm"
)

func realtimeCommittedInput(t *testing.T, v *VoiceRealtime, p realtimePeer) string {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- v.BeginInput(t.Context()) }()
	if p.read()["type"] != "input_audio_buffer.clear" {
		t.Fatal("missing input clear")
	}
	p.send(`{"type":"input_audio_buffer.cleared"}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	pcm := []byte{0, 0, 255, 127, 0, 128}
	if err := v.AppendPCM(t.Context(), pcm); err != nil {
		t.Fatal(err)
	}
	appendEvent := p.read()
	if appendEvent["type"] != "input_audio_buffer.append" || appendEvent["audio"] != base64.StdEncoding.EncodeToString(pcm) {
		t.Fatal("PCM changed on wire")
	}
	type committed struct {
		id  string
		err error
	}
	result := make(chan committed, 1)
	go func() { id, e := v.CommitInput(t.Context()); result <- committed{id, e} }()
	if p.read()["type"] != "input_audio_buffer.commit" {
		t.Fatal("missing commit")
	}
	select {
	case <-result:
		t.Fatal("commit returned without provider item identity")
	case <-time.After(10 * time.Millisecond):
	}
	p.send(`{"type":"input_audio_buffer.committed","previous_item_id":null,"item_id":"input-7"}`)
	r := <-result
	if r.err != nil || r.id != "input-7" {
		t.Fatalf("commit = %q, %v", r.id, r.err)
	}
	return r.id
}

func TestVoiceRealtimeCompletedInterpretation(t *testing.T) {
	for _, tc := range []struct {
		name, status, itemStatus, args string
		extra                          bool
		want                           bool
	}{
		{"completed", "completed", "completed", `{"text":"opaque request"}`, false, true},
		{"cancelled", "cancelled", "completed", `{"text":"opaque request"}`, false, false},
		{"incomplete", "incomplete", "completed", `{"text":"opaque request"}`, false, false},
		{"partial_item", "completed", "in_progress", `{"text":"opaque request"}`, false, false},
		{"malformed", "completed", "completed", `{"text":`, false, false},
		{"unknown_field", "completed", "completed", `{"text":"x","action":"execute"}`, false, false},
		{"duplicate_key", "completed", "completed", `{"text":"x","text":"y"}`, false, false},
		{"empty", "completed", "completed", `{"text":"  "}`, false, false},
		{"additional_call", "completed", "completed", `{"text":"x"}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, p := openRealtimeTest(t)
			id := realtimeCommittedInput(t, v, p)
			type result struct {
				value VoiceInterpretation
				err   error
			}
			done := make(chan result, 1)
			go func() { r, e := v.Interpret(t.Context(), "turn-9", id); done <- result{r, e} }()
			request := p.read()
			r := request["response"].(map[string]any)
			if request["type"] != "response.create" || r["conversation"] != "none" {
				t.Fatalf("interpretation was not out-of-band: %#v", request)
			}
			input := r["input"].([]any)
			ref := input[0].(map[string]any)
			tools := r["tools"].([]any)
			modalities := r["output_modalities"].([]any)
			if len(input) != 1 || ref["id"] != "input-7" || ref["type"] != "item_reference" || len(tools) != 1 || tools[0].(map[string]any)["name"] != "submit_utterance" || len(modalities) != 1 || modalities[0] != "text" {
				t.Fatal("interpretation request exceeded authority")
			}
			p.send(`{"type":"response.created","response":{"id":"resp-8","status":"in_progress","metadata":{"turn_id":"turn-9","input_item_id":"input-7"}}}`)
			p.send(`{"type":"response.function_call_arguments.done","response_id":"resp-8","item_id":"call-item-3","call_id":"call-4","name":"submit_utterance","arguments":"{\"text\":\"not yet committed\"}"}`)
			select {
			case <-done:
				t.Fatal("arguments.done admitted an intent")
			case <-time.After(10 * time.Millisecond):
			}
			// A stale terminal response cannot supply the current request's intent.
			p.send(`{"type":"response.done","response":{"id":"old-response","status":"completed","metadata":{"turn_id":"turn-9","input_item_id":"input-7"},"output":[]}}`)
			args, _ := json.Marshal(tc.args)
			item := `{"id":"call-item-3","type":"function_call","status":"` + tc.itemStatus + `","name":"submit_utterance","call_id":"call-4","arguments":` + string(args) + `}`
			output := item
			if tc.extra {
				output += "," + item
			}
			wire := `{"type":"response.done","response":{"id":"resp-8","status":"` + tc.status + `","metadata":{"turn_id":"turn-9","input_item_id":"input-7"},"output":[` + output + `],"usage":{"input_tokens":11,"output_tokens":3,"total_tokens":14}}}`
			p.send(wire)
			got := <-done
			if tc.want {
				if got.err != nil || got.value.Text != "opaque request" || got.value.ResponseID != "resp-8" || got.value.Usage.TotalTokens != 14 {
					t.Fatalf("interpretation=%+v err=%v", got.value, got.err)
				}
			} else if got.err == nil {
				t.Fatalf("unsafe completed response admitted: %+v", got.value)
			}
			// Duplicate completion cannot admit the consumed input a second time.
			p.send(wire)
			if _, e := v.Interpret(t.Context(), "turn-9", id); e == nil {
				t.Fatal("duplicate interpretation admitted")
			}
		})
	}
}

func TestVoiceRealtimeInputClearLostAckAndEOF(t *testing.T) {
	for _, eof := range []bool{false, true} {
		t.Run(map[bool]string{false: "lost_ack", true: "eof"}[eof], func(t *testing.T) {
			v, p := openRealtimeTest(t)
			done := make(chan error, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			go func() { done <- v.BeginInput(ctx) }()
			p.read()
			if eof {
				_ = p.conn.CloseNow()
			}
			err := <-done
			var typed *VoiceRealtimeError
			if !errors.As(err, &typed) || !typed.ReplaceConnection {
				t.Fatalf("missing replacement requirement: %v", err)
			}
		})
	}
}

func TestVoiceRealtimeSessionConfiguration(t *testing.T) {
	cfg, peers := realtimeTestServer(t)
	type outcome struct {
		client *VoiceRealtime
		err    error
	}
	opened := make(chan outcome, 1)
	go func() { c, e := OpenVoiceRealtime(t.Context(), t.Context(), cfg); opened <- outcome{c, e} }()
	peer := <-peers
	request := peer.read()
	peer.send(`{"type":"session.updated","session":{"type":"realtime","audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":null},"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"marin"}},"tools":[],"output_modalities":["text"]}}`)
	result := <-opened
	if result.err != nil {
		t.Fatal(result.err)
	}
	t.Cleanup(func() { _ = result.client.Close() })
	session, _ := request["session"].(map[string]any)
	audio, _ := session["audio"].(map[string]any)
	input, _ := audio["input"].(map[string]any)
	output, _ := audio["output"].(map[string]any)
	format, _ := input["format"].(map[string]any)
	turn, hasTurn := input["turn_detection"]
	if request["type"] != "session.update" || session["type"] != "realtime" || !hasTurn || turn != nil || format["type"] != "audio/pcm" || format["rate"] != float64(24000) || output["voice"] != "marin" {
		t.Fatalf("session missing app-owned endpointing or configured PCM/voice: %#v", request)
	}
	if result.client.Capabilities().ExactReading || result.client.Capabilities().ConnectionLimit != 60*time.Minute {
		t.Fatal("incorrect adapter capability declaration")
	}
}

func TestVoiceRealtimeWaitsForSessionUpdated(t *testing.T) {
	cfg, peers := realtimeTestServer(t)
	opened := make(chan *VoiceRealtime, 1)
	go func() { c, _ := OpenVoiceRealtime(t.Context(), t.Context(), cfg); opened <- c }()
	peer := <-peers
	peer.read()
	peer.send(`{"type":"session.created","session":{"id":"session-initial"}}`)
	select {
	case c := <-opened:
		if c != nil {
			_ = c.Close()
		}
		t.Fatal("opened before provider acknowledged session.update")
	case <-time.After(30 * time.Millisecond):
	}
	peer.send(`{"type":"session.updated","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":null},"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"marin"}},"tools":[],"output_modalities":["text"]}}`)
	c := <-opened
	if c == nil {
		t.Fatal("acknowledged setup failed")
	}
	_ = c.Close()
}

func realtimeSpeak(t *testing.T, v *VoiceRealtime, p realtimePeer, delivery, generation, response string) {
	t.Helper()
	n, err := strconv.ParseUint(generation, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- v.Speak(t.Context(), delivery, n, "canonical sentinel") }()
	r := p.read()["response"].(map[string]any)
	input := r["input"].([]any)
	message := input[0].(map[string]any)
	content := message["content"].([]any)
	if r["conversation"] != "auto" || r["tool_choice"] != "none" || len(r["tools"].([]any)) != 0 || len(input) != 1 || len(content) != 1 || content[0].(map[string]any)["text"] != "canonical sentinel" {
		t.Fatal("speech included authority or noncanonical context")
	}
	p.send(`{"type":"response.created","response":{"id":"` + response + `","status":"in_progress","metadata":{"delivery_id":"` + delivery + `","generation":"` + generation + `"}}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
func realtimeNextEvent(t *testing.T, v *VoiceRealtime) VoiceRealtimeEvent {
	t.Helper()
	select {
	case e, ok := <-v.Events():
		if !ok {
			t.Fatal("event stream closed")
		}
		return e
	case <-time.After(time.Second):
		t.Fatal("provider output never reached consumer")
		return VoiceRealtimeEvent{}
	}
}
func TestVoiceRealtimeSpeechOutputNotPlayback(t *testing.T) {
	v, p := openRealtimeTest(t)
	realtimeSpeak(t, v, p, "delivery-1", "1", "speech-1")
	p.send(`{"type":"response.output_item.added","response_id":"speech-1","output_index":0,"item":{"id":"audio-1","type":"message","role":"assistant","status":"in_progress","content":[]}}`)
	p.send(`{"type":"response.output_audio.delta","response_id":"speech-1","item_id":"audio-1","content_index":0,"delta":"AAABAA=="}`)
	e := realtimeNextEvent(t, v)
	if e.Kind != "audio" || e.Generation != 1 || e.DeliveryID != "delivery-1" || e.ResponseID != "speech-1" || e.ItemID != "audio-1" || !bytes.Equal(e.PCM, []byte{0, 0, 1, 0}) {
		t.Fatalf("PCM event=%+v", e)
	}
	p.send(`{"type":"response.output_audio_transcript.done","response_id":"speech-1","item_id":"audio-1","content_index":0,"transcript":"generated text, not playback"}`)
	e = realtimeNextEvent(t, v)
	if e.Kind != "transcript_done" || e.Transcript != "generated text, not playback" {
		t.Fatalf("transcript=%+v", e)
	}
	p.send(`{"type":"response.output_audio.done","response_id":"speech-1","item_id":"audio-1","content_index":0}`)
	p.send(`{"type":"response.done","response":{"id":"speech-1","status":"completed","metadata":{"delivery_id":"delivery-1","generation":"1"},"output":[{"id":"audio-1","type":"message","status":"completed"}],"usage":{"input_tokens":2,"output_tokens":5,"total_tokens":7}}}`)
	e = realtimeNextEvent(t, v)
	if e.Kind != "output_done" || e.Status != "completed" {
		t.Fatalf("completion=%+v", e)
	}
	e = realtimeNextEvent(t, v)
	if e.Kind != "usage" || e.Usage.TotalTokens != 7 {
		t.Fatalf("usage=%+v", e)
	}
	select {
	case e := <-v.Events():
		t.Fatalf("extra event, playback must remain external: %+v", e)
	case <-time.After(10 * time.Millisecond):
	}
}

func TestVoiceRealtimeInterruptAcknowledgesPlayedTimeline(t *testing.T) {
	v, p := openRealtimeTest(t)
	realtimeSpeak(t, v, p, "delivery-1", "1", "speech-1")
	p.send(`{"type":"response.output_item.added","response_id":"speech-1","item":{"id":"audio-1","type":"message"}}`)
	pcm := base64.StdEncoding.EncodeToString(make([]byte, 200))
	p.send(`{"type":"response.output_audio.delta","response_id":"speech-1","item_id":"audio-1","content_index":0,"delta":"` + pcm + `"}`)
	if e := realtimeNextEvent(t, v); e.Kind != "audio" {
		t.Fatalf("expected generated audio: %+v", e)
	}
	done := make(chan error, 1)
	go func() { done <- v.Interrupt(t.Context(), 1, map[string]int64{"audio-1": 49}) }()
	cancel := p.read()
	if cancel["type"] != "response.cancel" || cancel["response_id"] != "speech-1" {
		t.Fatalf("cancel=%#v", cancel)
	}
	select {
	case <-done:
		t.Fatal("interrupt succeeded without cancel acknowledgement")
	case <-time.After(10 * time.Millisecond):
	}
	// This item was generated but never played, including after the local fence.
	p.send(`{"type":"response.output_item.added","response_id":"speech-1","item":{"id":"audio-2","type":"message"}}`)
	p.send(`{"type":"response.output_audio.delta","response_id":"speech-1","item_id":"audio-2","content_index":0,"delta":"AAABAA=="}`)
	p.send(`{"type":"response.done","response":{"id":"speech-1","status":"cancelled","metadata":{"delivery_id":"delivery-1","generation":"1"},"output":[{"id":"audio-1","type":"message"},{"id":"audio-2","type":"message"}]}}`)
	for _, item := range []struct {
		id string
		ms int
	}{{"audio-1", 2}, {"audio-2", 0}} {
		trunc := p.read()
		if trunc["type"] != "conversation.item.truncate" || trunc["item_id"] != item.id || trunc["content_index"] != float64(0) || trunc["audio_end_ms"] != float64(item.ms) {
			t.Fatalf("truncate must use played floor milliseconds: %#v", trunc)
		}
		select {
		case <-done:
			t.Fatal("interrupt succeeded without truncate acknowledgement")
		case <-time.After(10 * time.Millisecond):
		}
		p.send(`{"type":"conversation.item.truncated","item_id":"` + item.id + `","content_index":0,"audio_end_ms":` + strconv.Itoa(item.ms) + `}`)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-v.Events():
		t.Fatalf("fenced output leaked: %+v", e)
	case <-time.After(10 * time.Millisecond):
	}
	realtimeSpeak(t, v, p, "delivery-2", "2", "speech-2")
	p.send(`{"type":"response.output_audio.delta","response_id":"speech-1","item_id":"audio-1","content_index":0,"delta":"AAABAA=="}`)
	p.send(`{"type":"response.output_item.added","response_id":"speech-2","item":{"id":"audio-3","type":"message"}}`)
	p.send(`{"type":"response.output_audio.delta","response_id":"speech-2","item_id":"audio-3","content_index":0,"delta":"AgADAA=="}`)
	e := realtimeNextEvent(t, v)
	if e.Kind != "audio" || e.Generation != 2 || e.ItemID != "audio-3" {
		t.Fatalf("stale generation leaked: %+v", e)
	}
}

func TestVoiceRealtimeTruncateRequiresReplacement(t *testing.T) {
	for _, mode := range []string{"lost_ack", "wrong_timeline", "refused", "eof"} {
		t.Run(mode, func(t *testing.T) {
			v, p := openRealtimeTest(t)
			realtimeSpeak(t, v, p, "delivery-1", "1", "speech-1")
			p.send(`{"type":"response.output_item.added","response_id":"speech-1","item":{"id":"audio-1","type":"message"}}`)
			p.send(`{"type":"response.output_audio.delta","response_id":"speech-1","item_id":"audio-1","content_index":0,"delta":"AAABAA=="}`)
			realtimeNextEvent(t, v)
			// Generated completion is not proof of playback. It still needs trim to 0.
			p.send(`{"type":"response.done","response":{"id":"speech-1","status":"completed","metadata":{"delivery_id":"delivery-1","generation":"1"},"output":[{"id":"audio-1","type":"message"}]}}`)
			if e := realtimeNextEvent(t, v); e.Kind != "output_done" {
				t.Fatalf("done=%+v", e)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- v.Interrupt(ctx, 1, nil) }()
			trunc := p.read()
			if trunc["type"] != "conversation.item.truncate" || trunc["audio_end_ms"] != float64(0) {
				t.Fatalf("completed unheard audio not truncated: %#v", trunc)
			}
			switch mode {
			case "wrong_timeline":
				p.send(`{"type":"conversation.item.truncated","item_id":"audio-1","content_index":0,"audio_end_ms":1}`)
			case "refused":
				p.send(`{"type":"error","error":{"type":"invalid_request_error","code":"unsupported","message":"PROVIDER-PRIVATE-SENTINEL"}}`)
			case "eof":
				_ = p.conn.CloseNow()
			}
			err := <-done
			var typed *VoiceRealtimeError
			if !errors.As(err, &typed) || !typed.ReplaceConnection || strings.Contains(err.Error(), "PROVIDER-PRIVATE-SENTINEL") {
				t.Fatalf("unsafe reconciliation error: %v", err)
			}
			if e := v.Speak(t.Context(), "delivery-2", 2, "must not reuse"); !errors.As(e, &typed) || !typed.ReplaceConnection {
				t.Fatalf("unreconciled connection hid replacement requirement: %v", e)
			}
		})
	}
}

func TestVoiceRealtimeQueuePressure(t *testing.T) {
	t.Run("microphone", func(t *testing.T) {
		v, p := openRealtimeTest(t)
		done := make(chan error, 1)
		go func() { done <- v.BeginInput(t.Context()) }()
		p.read()
		p.send(`{"type":"input_audio_buffer.cleared"}`)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		err := v.AppendPCM(t.Context(), make([]byte, (64<<10)+2))
		var typed *VoiceRealtimeError
		if !errors.As(err, &typed) || !typed.ReplaceConnection {
			t.Fatalf("oversized microphone frame not aborted: %v", err)
		}
		if _, err := v.CommitInput(t.Context()); err == nil {
			t.Fatal("partial microphone turn committed")
		}
	})
	t.Run("speaker", func(t *testing.T) {
		v, p := openRealtimeTest(t)
		realtimeSpeak(t, v, p, "delivery-1", "1", "speech-1")
		p.send(`{"type":"response.output_item.added","response_id":"speech-1","item":{"id":"audio-1","type":"message"}}`)
		// Do not consume Events. Exactly 33 chunks exceed the documented 32 slots.
		for range 33 {
			p.send(`{"type":"response.output_audio.delta","response_id":"speech-1","item_id":"audio-1","content_index":0,"delta":"AAABAA=="}`)
		}
		testwait.Receive(t, "the reader to abort on output overflow", v.readerDone)
		e := realtimeNextEvent(t, v)
		if e.Kind != "error" || e.Err.Reason != "output_overflow" || !e.Err.ReplaceConnection {
			t.Fatalf("pressure result=%+v", e)
		}
		if _, ok := <-v.Events(); ok {
			t.Fatal("overflow retained playable partial output")
		}
	})
}

func TestVoiceRealtimeMalformedEventClosesReader(t *testing.T) {
	v, p := openRealtimeTest(t)
	p.send(`{"type":`)
	e := realtimeNextEvent(t, v)
	if e.Kind != "error" || e.Err.Reason != "malformed_event" {
		t.Fatalf("malformed event=%+v", e)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := <-v.Events(); ok {
		t.Fatal("closed reader retained events")
	}
}

func TestVoiceRealtimeCloseRetiresConnection(t *testing.T) {
	v, p := openRealtimeTest(t)
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-v.readerDone:
	default:
		t.Fatal("Close returned before the reader finished")
	}
	event := realtimeNextEvent(t, v)
	if event.Kind != "error" || event.Err == nil || event.Err.Reason != "closed" || !event.Err.ReplaceConnection {
		t.Fatalf("close event=%+v", event)
	}
	if err := v.Err(); !errors.Is(err, event.Err) {
		t.Fatalf("terminal error=%v, event error=%v", err, event.Err)
	}
	if _, ok := <-v.Events(); ok {
		t.Fatal("closed reader retained events")
	}
	if err := v.BeginInput(t.Context()); !errors.Is(err, event.Err) {
		t.Fatalf("closed connection accepted input or changed terminal error: %v", err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.conn.Read(t.Context()); err == nil {
		t.Fatal("provider connection remained open")
	}
}

func TestVoiceRealtimeRejectsUnsafeSessionAcknowledgement(t *testing.T) {
	cfg, peers := realtimeTestServer(t)
	done := make(chan error, 1)
	go func() {
		v, err := OpenVoiceRealtime(t.Context(), t.Context(), cfg)
		if v != nil {
			_ = v.Close()
		}
		done <- err
	}()
	p := <-peers
	p.read()
	p.send(`{"type":"session.updated","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":{"type":"server_vad","create_response":true}},"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"marin"}},"tools":[],"output_modalities":["text"]}}`)
	if err := <-done; err == nil {
		t.Fatal("provider enabled automatic responses but adapter opened")
	}
}

func TestVoiceRealtimeControlDoesNotWaitForProvider(t *testing.T) {
	v, p := openRealtimeTest(t)
	speak := make(chan error, 1)
	go func() { speak <- v.Speak(t.Context(), "delivery-1", 1, "canonical sentinel") }()
	if p.read()["type"] != "response.create" {
		t.Fatal("speech request never reached provider")
	}
	// The provider withholds response.created. Interrupt must fence and close,
	// not wait behind Speak's acknowledgement deadline or invent a response ID.
	interrupted := make(chan error, 1)
	go func() { interrupted <- v.Interrupt(t.Context(), 1, nil) }()
	select {
	case err := <-interrupted:
		var typed *VoiceRealtimeError
		if !errors.As(err, &typed) || !typed.ReplaceConnection || typed.Reason != "control_busy" {
			t.Fatalf("control=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("control starved behind pending speech")
	}
	if err := <-speak; err == nil {
		t.Fatal("unacknowledged speech succeeded")
	}
}

func TestVoiceRealtimeConcurrentMicrophoneAbortsPartialTurn(t *testing.T) {
	v, p := openRealtimeTest(t)
	done := make(chan error, 1)
	go func() { done <- v.BeginInput(t.Context()) }()
	p.read()
	p.send(`{"type":"input_audio_buffer.cleared"}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := v.AppendPCM(t.Context(), []byte{0, 0}); err != nil {
		t.Fatal(err)
	}
	p.read()
	go func() { _, err := v.CommitInput(t.Context()); done <- err }()
	if p.read()["type"] != "input_audio_buffer.commit" {
		t.Fatal("commit not pending")
	}
	err := v.AppendPCM(t.Context(), []byte{1, 0})
	var typed *VoiceRealtimeError
	if !errors.As(err, &typed) || typed.Reason != "input_backpressure" || !typed.ReplaceConnection {
		t.Fatalf("concurrent PCM not aborted: %v", err)
	}
	if err := <-done; err == nil {
		t.Fatal("aborted partial turn committed")
	}
}

func TestVoiceRealtimeLifetimeCancellationClosesReader(t *testing.T) {
	cfg, peers := realtimeTestServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		v   *VoiceRealtime
		err error
	}
	done := make(chan result, 1)
	go func() { v, err := OpenVoiceRealtime(ctx, ctx, cfg); done <- result{v, err} }()
	p := <-peers
	p.read()
	p.send(`{"type":"session.updated","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":null},"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"marin"}},"tools":[],"output_modalities":["text"]}}`)
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	cancel()
	select {
	case <-r.v.readerDone:
	case <-time.After(time.Second):
		t.Fatal("cancelled reader leaked")
	}
	if err := r.v.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestVoiceRealtimeBoundsResponseIdentity(t *testing.T) {
	v, p := openRealtimeTest(t)
	done := make(chan error, 1)
	go func() { done <- v.Speak(t.Context(), "delivery-1", 1, "canonical sentinel") }()
	p.read()
	p.send(`{"type":"response.created","response":{"id":"` + strings.Repeat("x", 257) + `","status":"in_progress","metadata":{"delivery_id":"delivery-1","generation":"1"}}}`)
	err := <-done
	var typed *VoiceRealtimeError
	if !errors.As(err, &typed) || !typed.ReplaceConnection {
		t.Fatalf("unbounded response identity admitted: %v", err)
	}
}

// The hub owns voiceArm, so a thread's read and its status frames answer the
// same, and an older hub's silence is preserved as absent rather than false.
func TestVoiceArmCapabilityFollowsTheHubAnswer(t *testing.T) {
	frame := func(capabilities string) appwire.Notification {
		return appwire.Notification{
			Method: appwire.NotifyThreadStatusChanged,
			Params: json.RawMessage(`{"threadId":"t1","status":{"type":"idle"},"capabilities":` + capabilities + `}`),
		}
	}
	decode := func(n appwire.Notification) map[string]json.RawMessage {
		var params struct {
			Capabilities map[string]json.RawMessage `json:"capabilities"`
		}
		if err := json.Unmarshal(n.Params, &params); err != nil {
			t.Fatal(err)
		}
		return params.Capabilities
	}
	if caps := decode(stampStatusCapabilities(frame(`{"send":true}`), relayCapabilityAnswers{voiceArm: true})); string(caps["voiceArm"]) != "true" || string(caps["send"]) != "true" {
		t.Fatalf("stamped capabilities = %v, want voiceArm beside the daemon's send", caps)
	}
	if caps := decode(stampStatusCapabilities(frame(`{"send":true,"voiceArm":true}`), relayCapabilityAnswers{})); string(caps["voiceArm"]) != "false" {
		t.Fatalf("stamped capabilities = %v, want a stale voiceArm replaced with false", caps)
	}
	other := appwire.Notification{Method: appwire.NotifyThreadNameChanged, Params: json.RawMessage(`{"threadId":"t1"}`)}
	if got := stampStatusCapabilities(other, relayCapabilityAnswers{voiceArm: true}); string(got.Params) != string(other.Params) {
		t.Fatalf("a non-status frame changed: %s", got.Params)
	}
}

// A session that cannot arm reads false, and a hub without an OpenAI voice
// instance reports false for every session.
func TestHubVoiceArmReportsSessionAndProvider(t *testing.T) {
	armable := appwire.EvenerThread{
		InstanceID: "i1", Manager: true, MutationStateAuthoritative: true,
		Capabilities:           appwire.ThreadCapabilities{VoicePresentationContextV1: true},
		ConversationProvenance: &appwire.ConversationProvenanceState{Version: 1, Authoritative: true, InstanceID: "i1"},
	}
	// A hub with no provider registry cannot run voice.
	if got := hubVoiceArm(hubcore.WebConfig{}, appwire.Thread{Evener: armable}); got {
		t.Fatalf("voiceArm = true without a voice instance")
	}
	notLive := armable
	notLive.MutationStateAuthoritative = false
	if hubVoiceArm(hubcore.WebConfig{}, appwire.Thread{Evener: notLive}) {
		t.Fatalf("voiceArm = true for a session with no live manager")
	}
	oldProvenance := armable
	oldProvenance.ConversationProvenance = &appwire.ConversationProvenanceState{Version: 1, InstanceID: "i1"}
	if hubVoiceArm(hubcore.WebConfig{}, appwire.Thread{Evener: oldProvenance}) {
		t.Fatalf("voiceArm = true for a non-authoritative provenance")
	}
}

// input_abort must retire only incomplete input, not the native socket. A
// cancelled provider setup must drain before the next Talk can use its work slot.
func TestE2E_VoiceInputAbortKeepsSocketUsable(t *testing.T) {
	for _, phase := range []string{"input_idle", "input_overflow", "input_start_timeout", "capture_interrupted"} {
		t.Run(phase, func(t *testing.T) {
			f := newVoiceCorrectionStack(t)
			f.device.send(`{"type":"input_start","sequence":1}`)
			var peer realtimePeer
			if phase == "input_start_timeout" {
				select {
				case peer = <-f.peers:
				case <-f.ctx.Done():
					t.Fatal("provider setup did not start")
				}
				if peer.read()["type"] != "session.update" {
					t.Fatal("provider setup did not reach its acknowledgement boundary")
				}
			} else {
				peer = f.openSpeaker(t)
				if peer.read()["type"] != "input_audio_buffer.clear" {
					t.Fatal("Talk did not reach provider input setup")
				}
				if phase != "capture_interrupted" {
					peer.send(`{"type":"input_audio_buffer.cleared"}`)
					voiceJourneyEvent(t, f.device, "input_started")
					if phase == "input_overflow" {
						f.device.send(`{"type":"audio","sequence":1,"frame":0,"pcm":"//8="}`)
						if peer.read()["type"] != "input_audio_buffer.append" {
							t.Fatal("partial input did not reach the provider")
						}
					}
				}
			}
			f.device.send(fmt.Sprintf(`{"type":"input_abort","sequence":1,"reason":%q}`, phase))
			f.device.send(`{"type":"input_start","sequence":2}`)
			f.device.send(`{"type":"renew"}`)
			// Renewal is an ordered positive socket barrier. An input_failed
			// packet or a disconnect fails immediately, not by waiting for silence.
			voiceJourneyEvent(t, f.device, "renewed")
			aborted, err := f.journal.CreateTurn(f.ctx, f.armed.BindingID, f.armed.Epoch, 1)
			if err != nil || aborted.State != hubcore.VoiceTurnAborted {
				t.Fatalf("input abort did not settle its journal turn: %+v %v", aborted, err)
			}
			fresh := f.openSpeaker(t)
			if fresh.read()["type"] != "input_audio_buffer.clear" {
				t.Fatal("fresh Talk did not clear provider input")
			}
			fresh.send(`{"type":"input_audio_buffer.cleared"}`)
			started := voiceJourneyEvent(t, f.device, "input_started")
			turnID, _ := started["turnId"].(string)
			if turnID == "" || turnID == aborted.ID || started["sequence"] != float64(2) {
				t.Fatal("fresh Talk reused the aborted input identity")
			}
			f.device.send(`{"type":"audio","sequence":2,"frame":0,"pcm":"AAABAA=="}`)
			f.device.send(`{"type":"input_end","sequence":2}`)
			// Once input_end owns interpretation, a delayed capture abort must
			// leave that work intact rather than discard or duplicate its intent.
			f.device.send(`{"type":"input_abort","sequence":2,"reason":"capture_interrupted"}`)
			f.device.send(`{"type":"renew"}`)
			voiceJourneyEvent(t, f.device, "renewed")
			if fresh.read()["type"] != "input_audio_buffer.append" || fresh.read()["type"] != "input_audio_buffer.commit" {
				t.Fatal("fresh utterance did not reach the provider")
			}
			fresh.send(`{"type":"input_audio_buffer.committed","item_id":"abort-fresh-input"}`)
			interpret := fresh.read()
			response, _ := interpret["response"].(map[string]any)
			metadata, _ := response["metadata"].(map[string]any)
			if interpret["type"] != "response.create" || metadata["turn_id"] != turnID {
				t.Fatal("fresh interpretation used the wrong journal turn")
			}
			meta, err := json.Marshal(metadata)
			if err != nil {
				t.Fatal(err)
			}
			const text = "abort-fresh-utterance-571"
			fresh.send(fmt.Sprintf(`{"type":"response.created","response":{"id":"abort-fresh-response","status":"in_progress","metadata":%s}}`, meta))
			fresh.send(fmt.Sprintf(`{"type":"response.done","response":{"id":"abort-fresh-response","status":"completed","metadata":%s,"output":[{"id":"abort-fresh-call-item","type":"function_call","status":"completed","name":"submit_utterance","call_id":"abort-fresh-call","arguments":"{\"text\":\"%s\"}"}]}}`, meta, text))
			accepted := voiceJourneyEvent(t, f.device, "intent")
			if accepted["turnId"] != turnID || accepted["custody"] != hubcore.VoiceIntentAccepted {
				t.Fatal("fresh utterance was not admitted on the original socket")
			}
			if request := f.next(t); !request.Contains(text) {
				t.Fatal("manager did not consume the fresh utterance")
			}
			intents, _, err := f.journal.ListIntents(f.ctx, f.armed.BindingID, 0, 10)
			if err != nil || len(intents) != 1 || intents[0].TurnID != turnID {
				t.Fatalf("aborted input produced an intent: %+v %v", intents, err)
			}
		})
	}
}

// input_abort must defer closing a provider captured by retired Interrupt until
// its result arrives, even when an earlier delivery has already fully played.
func TestE2E_VoiceInputAbortDefersProviderCloseUntilRetiredWorkSettles(t *testing.T) {
	f := newVoiceCorrectionStack(t)
	const reply = "abort-played-reply-613"
	f.admit(t, "abort-played-input-613", false)
	f.next(t).RespondToolCall("communicate", communicateArgs(reply))
	f.waitRead(t, "played reply committed and manager idle", func(read appwire.ThreadReadResponse) bool {
		return read.Thread.Evener.ActiveTurnID == "" && voiceCorrectionItem(read, reply).ID != ""
	})
	peer, delivery := voiceStartSpeech(t, f, reply)
	const responseID, itemID = "abort-played-response", "abort-played-item"
	pcm := base64.StdEncoding.EncodeToString(make([]byte, 960))
	voiceCorrectionAudio(peer, delivery, responseID, itemID, pcm)
	voiceCorrectionDone(peer, delivery, responseID, itemID)
	f.expectFinishedAudio(t, delivery, pcm)
	f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":480,"complete":true}`, delivery.ID, delivery.PresentationGeneration, itemID))
	f.waitDelivery(t, delivery.ID, func(d hubcore.SpeechDelivery) bool {
		return d.OutputComplete && len(d.Items) == 1 && d.Items[0].PlaybackComplete && d.Items[0].PlayedSamples == 480
	})
	f.device.send(`{"type":"input_start","sequence":1}`)
	if peer.read()["type"] != "input_audio_buffer.clear" {
		t.Fatal("Talk did not reuse the played delivery's provider")
	}
	peer.send(`{"type":"input_audio_buffer.cleared"}`)
	voiceJourneyEvent(t, f.device, "input_started")
	f.device.send(`{"type":"audio","sequence":1,"frame":0,"pcm":"//8="}`)
	if peer.read()["type"] != "input_audio_buffer.append" {
		t.Fatal("capture was not mid-utterance before pause")
	}
	t.Log("pause precondition reached: prior delivery fully played, same provider accepted microphone PCM")
	// Native pause sends these controls back to back. Withhold the provider's
	// truncation acknowledgement so the retired job still owns the connection.
	f.device.send(fmt.Sprintf(`{"type":"interrupt","generation":%d,"playedSamples":{%q:480}}`, delivery.PresentationGeneration, itemID))
	f.device.send(`{"type":"input_abort","sequence":1,"reason":"capture_interrupted"}`)
	f.device.send(`{"type":"renew"}`)
	voiceJourneyEvent(t, f.device, "stop")
	_, raw, err := peer.conn.Read(f.ctx)
	if err != nil {
		t.Fatalf("input_abort closed the provider before retired Interrupt could settle: %v", err)
	}
	var truncate map[string]any
	if err := json.Unmarshal(raw, &truncate); err != nil {
		t.Fatal(err)
	}
	if truncate["type"] != "conversation.item.truncate" || truncate["item_id"] != itemID || truncate["audio_end_ms"] != float64(20) {
		t.Fatalf("retired job did not reach the played-sample acknowledgement boundary: %v", truncate)
	}
	// Renewal proves the loop consumed input_abort without input_failed or
	// disconnect. Ping proves its provider remains live before Interrupt settles.
	voiceJourneyEvent(t, f.device, "renewed")
	aborted, err := f.journal.CreateTurn(f.ctx, f.armed.BindingID, f.armed.Epoch, 1)
	if err != nil || aborted.State != hubcore.VoiceTurnAborted {
		t.Fatalf("pause did not abort its partial utterance: %+v %v", aborted, err)
	}
	closed := make(chan error, 1)
	go func() {
		_, _, err := peer.conn.Read(f.ctx)
		closed <- err
	}()
	pingCtx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	if err := peer.conn.Ping(pingCtx); err != nil {
		t.Fatalf("input_abort closed the provider while retired Interrupt still awaited truncation: %v", err)
	}
	peer.send(fmt.Sprintf(`{"type":"conversation.item.truncated","item_id":%q,"content_index":0,"audio_end_ms":20}`, itemID))
	select {
	case err := <-closed:
		if err == nil || f.ctx.Err() != nil {
			t.Fatalf("retired provider was not closed after acknowledgement: %v", err)
		}
	case <-f.ctx.Done():
		t.Fatal("provider close did not follow the retired result")
	}
	stored := f.delivery(t, delivery.ID)
	if stored.Interrupted || !stored.OutputComplete || !stored.Items[0].PlaybackComplete || stored.Items[0].PlayedSamples != 480 {
		t.Fatalf("pause lost fully played delivery evidence: %+v", stored)
	}
	voiceAbortFreshUtterance(t, f, aborted.ID)
}

// Closing an aborted input's provider must discard its bound speech state,
// preserving rendered evidence and stopping unfinished playback without another
// provider Interrupt. Neither a later pause nor fresh speech can use that owner.
func TestE2E_VoiceInputAbortDropsClosedProviderSpeechState(t *testing.T) {
	for _, scenario := range []string{"rendered_interrupt", "rendered_fresh_reply", "unfinished_interrupt"} {
		t.Run(scenario, func(t *testing.T) {
			f := newVoiceCorrectionStack(t)
			const reply, freshReply = "idle-abort-reply-641", "idle-abort-fresh-reply-643"
			f.admit(t, "idle-abort-input-641", false)
			f.next(t).RespondToolCall("communicate", communicateArgs(reply))
			f.waitRead(t, "reply committed and manager idle", func(read appwire.ThreadReadResponse) bool {
				return read.Thread.Evener.ActiveTurnID == "" && voiceCorrectionItem(read, reply).ID != ""
			})
			peer, delivery := voiceStartSpeech(t, f, reply)
			const response, item = "idle-abort-response", "idle-abort-item"
			pcm := base64.StdEncoding.EncodeToString(make([]byte, 960))
			voiceCorrectionAudio(peer, delivery, response, item, pcm)
			voiceCorrectionDone(peer, delivery, response, item)
			f.expectFinishedAudio(t, delivery, pcm)
			rendered := scenario != "unfinished_interrupt"
			played := 240
			if rendered {
				played = 480
			}
			f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":%d,"complete":%t}`, delivery.ID, delivery.PresentationGeneration, item, played, rendered))
			f.waitDelivery(t, delivery.ID, func(d hubcore.SpeechDelivery) bool {
				return d.OutputComplete && len(d.Items) == 1 && d.Items[0].PlayedSamples == int64(played) && d.Items[0].PlaybackComplete == rendered
			})
			f.device.send(`{"type":"input_start","sequence":1}`)
			if peer.read()["type"] != "input_audio_buffer.clear" {
				t.Fatal("idle Talk did not reuse the original speech provider")
			}
			peer.send(`{"type":"input_audio_buffer.cleared"}`)
			voiceJourneyEvent(t, f.device, "input_started")
			f.device.send(`{"type":"input_abort","sequence":1,"reason":"input_idle"}`)
			f.device.send(`{"type":"renew"}`)
			generation := delivery.PresentationGeneration
			if !rendered {
				stop := f.device.read()
				if stop["type"] != "stop" {
					t.Fatalf("idle abort did not stop unfinished playback before renewal: %v", stop)
				}
				generation = uint64(stop["generation"].(float64))
				if generation <= delivery.PresentationGeneration {
					t.Fatal("idle abort did not fence unfinished speech")
				}
			}
			if event := f.device.read(); event["type"] != "renewed" {
				t.Fatalf("idle abort did not preserve the socket and completed-playback fence: %v", event)
			}
			closed, cancel := context.WithTimeout(f.ctx, 5*time.Second)
			_, _, err := peer.conn.Read(closed)
			timedOut := closed.Err() != nil
			cancel()
			if err == nil || timedOut {
				t.Fatalf("idle abort did not close its provider: %v", err)
			}
			aborted, err := f.journal.CreateTurn(f.ctx, f.armed.BindingID, f.armed.Epoch, 1)
			if err != nil || aborted.State != hubcore.VoiceTurnAborted {
				t.Fatalf("idle abort did not settle its journal turn: %+v %v", aborted, err)
			}
			stored := f.delivery(t, delivery.ID)
			if stored.Interrupted == rendered || !stored.OutputComplete || stored.Items[0].PlaybackComplete != rendered || stored.Items[0].PlayedSamples != int64(played) {
				t.Fatalf("provider retirement changed playback evidence: %+v", stored)
			}
			t.Logf("idle-abort boundary reached: prior reply rendered=%v, input aborted, provider closed", rendered)
			if scenario != "rendered_fresh_reply" {
				f.device.send(fmt.Sprintf(`{"type":"interrupt","generation":%d,"playedSamples":{}}`, generation))
				voiceJourneyEvent(t, f.device, "stop")
				f.device.send(`{"type":"renew"}`)
				voiceJourneyEvent(t, f.device, "renewed")
			}
			fresh, request := voiceAbortFreshUtterance(t, f, aborted.ID)
			request.RespondToolCall("communicate", communicateArgs(freshReply))
			freshStart := voiceJourneyEvent(t, f.device, "speech_start")
			d := f.speechRequest(t, fresh, freshStart, freshReply)
			if d.ID == delivery.ID || d.PresentationGeneration <= generation {
				t.Fatal("fresh reply reused closed-provider speech state")
			}
			voiceCorrectionAudio(fresh, d, "idle-abort-fresh-response", "idle-abort-fresh-item", "AQACAA==")
			voiceCorrectionDone(fresh, d, "idle-abort-fresh-response", "idle-abort-fresh-item")
			f.expectFinishedAudio(t, d, "AQACAA==")
		})
	}
}

func voiceAbortFreshUtterance(t *testing.T, f *voiceCorrectionStack, abortedID string) (realtimePeer, *fakellm.Call) {
	t.Helper()
	f.device.send(`{"type":"input_start","sequence":2}`)
	fresh := f.openSpeaker(t)
	if fresh.read()["type"] != "input_audio_buffer.clear" {
		t.Fatal("fresh Talk did not clear replacement provider input")
	}
	fresh.send(`{"type":"input_audio_buffer.cleared"}`)
	started := voiceJourneyEvent(t, f.device, "input_started")
	turnID, _ := started["turnId"].(string)
	if turnID == "" || turnID == abortedID || started["sequence"] != float64(2) {
		t.Fatal("fresh Talk reused the aborted input identity")
	}
	f.device.send(`{"type":"audio","sequence":2,"frame":0,"pcm":"AAABAA=="}`)
	f.device.send(`{"type":"input_end","sequence":2}`)
	if fresh.read()["type"] != "input_audio_buffer.append" || fresh.read()["type"] != "input_audio_buffer.commit" {
		t.Fatal("fresh utterance did not reach the replacement provider")
	}
	fresh.send(`{"type":"input_audio_buffer.committed","item_id":"abort-retired-fresh-input"}`)
	interpret := fresh.read()
	response, _ := interpret["response"].(map[string]any)
	metadata, _ := response["metadata"].(map[string]any)
	if interpret["type"] != "response.create" || metadata["turn_id"] != turnID {
		t.Fatal("fresh interpretation used the wrong journal turn")
	}
	meta, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	const text = "abort-retired-fresh-utterance-617"
	fresh.send(fmt.Sprintf(`{"type":"response.created","response":{"id":"abort-retired-fresh-response","status":"in_progress","metadata":%s}}`, meta))
	fresh.send(fmt.Sprintf(`{"type":"response.done","response":{"id":"abort-retired-fresh-response","status":"completed","metadata":%s,"output":[{"id":"abort-retired-fresh-call-item","type":"function_call","status":"completed","name":"submit_utterance","call_id":"abort-retired-fresh-call","arguments":"{\"text\":\"%s\"}"}]}}`, meta, text))
	accepted := voiceJourneyEvent(t, f.device, "intent")
	if accepted["turnId"] != turnID || accepted["custody"] != hubcore.VoiceIntentAccepted {
		t.Fatal("fresh utterance was not admitted on the original socket")
	}
	request := f.next(t)
	if !request.Contains(text) {
		t.Fatal("manager did not consume the fresh utterance")
	}
	intents, _, err := f.journal.ListIntents(f.ctx, f.armed.BindingID, 0, 10)
	if err != nil || len(intents) != 1 || intents[0].TurnID != turnID {
		t.Fatalf("pause produced an intent for aborted audio: %+v %v", intents, err)
	}
	return fresh, request
}

type voiceDeletionRecords struct {
	binding    hubcore.VoiceBinding
	turnID     string
	deliveryID string
}

type voiceDeletionFixture struct {
	web        *WebServer
	stateDir   string
	projectID  string
	projectDir string
	targetID   string
	siblingID  string
	target     voiceDeletionRecords
	sibling    voiceDeletionRecords
}

func newVoiceDeletionFixture(t *testing.T, opened, retired bool) voiceDeletionFixture {
	t.Helper()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "projects", project.ID)
	targetID, siblingID := projectDeleteCanonicalSessionIDs[0], projectDeleteCanonicalSessionIDs[1]
	writeSession(t, stateDir, targetID, project.CanonicalPath)
	writeSession(t, stateDir, siblingID, project.CanonicalPath)
	past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(root, "projects", "*"), filepath.Join(root, "index.db")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{StateDir: root, HubStateRoot: filepath.Join(root, "hub"), Past: past, Roster: hubcore.NewRosterWithEntries()})
	t.Cleanup(web.voice.close)
	var journal *hubcore.VoiceJournal
	if opened {
		journal, err = web.voice.store()
	} else {
		journal, err = hubcore.NewVoiceJournal(web.cfg.HubStateRoot)
	}
	if err != nil {
		t.Fatal(err)
	}
	target := seedVoiceDeletionRecords(t, journal, targetID)
	sibling := seedVoiceDeletionRecords(t, journal, siblingID)
	if retired {
		if err := journal.RetireBinding(t.Context(), target.binding.ID, target.binding.Epoch); err != nil {
			t.Fatal(err)
		}
	}
	if !opened {
		if err := journal.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return voiceDeletionFixture{web: web, stateDir: stateDir, projectID: project.ID, projectDir: project.CanonicalPath, targetID: targetID, siblingID: siblingID, target: target, sibling: sibling}
}

func seedVoiceDeletionRecords(t *testing.T, journal *hubcore.VoiceJournal, id string) voiceDeletionRecords {
	t.Helper()
	ctx := t.Context()
	binding := hubcore.VoiceBinding{ID: "binding-" + id, Ref: localAppRef(id), InstanceID: "instance", Epoch: "epoch", DeviceID: "device", ExpiresAt: time.Now().Add(time.Hour), Active: true}
	if err := journal.CreateBinding(ctx, binding, false); err != nil {
		t.Fatal(err)
	}
	delivery := hubcore.SpeechDelivery{ID: "delivery-" + id, BindingID: binding.ID, Epoch: binding.Epoch, InstanceID: binding.InstanceID, CanonicalSourceItemID: "source", CanonicalText: "canonical-" + id, OriginatingRequestID: "request", FrontierID: "frontier", PresentationGeneration: 2}
	if err := journal.CreateSpeechDelivery(ctx, delivery); err != nil {
		t.Fatal(err)
	}
	spoken := "spoken-" + id
	if _, err := journal.UpdateSpeechDelivery(ctx, delivery.ID, hubcore.SpeechDeliveryUpdate{Epoch: binding.Epoch, PresentationGeneration: 2, GeneratedTranscript: &spoken}); err != nil {
		t.Fatal(err)
	}
	turn, err := journal.CreateTurn(ctx, binding.ID, binding.Epoch, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.CommitTurnInput(ctx, turn.ID, "provider-item"); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.PrepareIntent(ctx, turn.ID, appwire.MethodTurnStart, "input-"+id, "mutation-"+id); err != nil {
		t.Fatal(err)
	}
	return voiceDeletionRecords{binding: binding, turnID: turn.ID, deliveryID: delivery.ID}
}

func assertVoiceDeletionRecords(t *testing.T, journal *hubcore.VoiceJournal, records voiceDeletionRecords, present bool) {
	t.Helper()
	_, bindingErr := journal.Binding(t.Context(), records.binding.ID)
	_, turnErr := journal.Turn(t.Context(), records.turnID)
	intent, intentErr := journal.Intent(t.Context(), records.turnID)
	speech, speechErr := journal.SpeechDelivery(t.Context(), records.deliveryID)
	for kind, err := range map[string]error{"binding": bindingErr, "turn": turnErr, "intent": intentErr, "speech": speechErr} {
		if present && err != nil {
			t.Errorf("surviving %s inaccessible: %v", kind, err)
		}
		if !present && !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("deleted session %s remains readable, error=%v", kind, err)
		}
	}
	if present && (intent.Text == "" || speech.CanonicalText == "" || speech.GeneratedTranscript == "") {
		t.Error("surviving session lost its voice text")
	}
}

func TestVoiceSessionDeletionPurgesJournal(t *testing.T) {
	for _, opened := range []bool{false, true} {
		for _, retired := range []bool{false, true} {
			t.Run(fmt.Sprintf("opened=%v/retired=%v", opened, retired), func(t *testing.T) {
				f := newVoiceDeletionFixture(t, opened, retired)
				response := mustDeleteSession(t, f.web, f.targetID)
				if len(response.Deleted) != 1 || response.Deleted[0] != f.targetID || len(response.Skipped) != 0 {
					t.Fatalf("deletion did not execute: %+v", response)
				}
				for _, suffix := range []string{".meta.json", ".transcript.jsonl"} {
					if _, err := os.Stat(filepath.Join(f.stateDir, "sessions", f.targetID+suffix)); !os.IsNotExist(err) {
						t.Fatalf("session deletion not exercised: %v", err)
					}
				}
				journal, err := f.web.voice.store()
				if err != nil {
					t.Fatal(err)
				}
				assertVoiceDeletionRecords(t, journal, f.target, false)
				assertVoiceDeletionRecords(t, journal, f.sibling, true)
				// An acknowledged delete stays idempotent with no row left in Past.
				if retry := mustDeleteSession(t, f.web, f.targetID); len(retry.Deleted) != 0 || len(retry.Skipped) != 0 {
					t.Fatalf("retry: %+v", retry)
				}
			})
		}
	}
}

func TestVoiceSessionDeletionRefusalPreservesJournal(t *testing.T) {
	f := newVoiceDeletionFixture(t, true, false)
	f.web.cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{SessionID: f.targetID, Status: "active"})
	response := mustDeleteSession(t, f.web, f.targetID)
	if len(response.Deleted) != 0 || len(response.Skipped) != 1 {
		t.Fatalf("live deletion was not refused: %+v", response)
	}
	journal, err := f.web.voice.store()
	if err != nil {
		t.Fatal(err)
	}
	assertVoiceDeletionRecords(t, journal, f.target, true)
	assertVoiceDeletionRecords(t, journal, f.sibling, true)
}

func TestVoiceProjectDeletionPurgesJournal(t *testing.T) {
	f := newVoiceDeletionFixture(t, false, true)
	response, err := dispatchProjectDelete(t, f.web, appwire.ProjectDeleteParams{Key: f.projectID, WorkingDir: f.projectDir})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Deleted) != 2 || len(response.Skipped) != 0 {
		t.Fatalf("project deletion did not execute: %+v", response)
	}
	journal, err := f.web.voice.store()
	if err != nil {
		t.Fatal(err)
	}
	assertVoiceDeletionRecords(t, journal, f.target, false)
	assertVoiceDeletionRecords(t, journal, f.sibling, false)
}

func TestVoiceSessionDeletionRetriesJournalFailure(t *testing.T) {
	f := newVoiceDeletionFixture(t, false, false)
	path := filepath.Join(f.web.cfg.HubStateRoot, "voice", "journal.db")
	backup := path + ".preserved"
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := dispatchSessionDelete(t, f.web, appwire.SessionDeleteParams{Ref: localAppRef(f.targetID)})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInternalError {
		t.Fatalf("journal failure was not reported: %v", err)
	}
	if _, ok := f.web.cfg.Past.Find(f.targetID); ok {
		t.Fatal("test did not reach post-artifact cleanup")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, path); err != nil {
		t.Fatal(err)
	}
	response := mustDeleteSession(t, f.web, f.targetID)
	if len(response.Deleted) != 0 || len(response.Skipped) != 0 {
		t.Fatalf("retry: %+v", response)
	}
	journal, err := f.web.voice.store()
	if err != nil {
		t.Fatal(err)
	}
	assertVoiceDeletionRecords(t, journal, f.target, false)
	assertVoiceDeletionRecords(t, journal, f.sibling, true)
}

func TestVoiceSessionDeletionMetadataMissPreservesDecisionsUntilRecovery(t *testing.T) {
	for _, scenario := range []string{"live", "unconfirmed", "discovery-error", "corrupt", "missing", "reserved"} {
		t.Run(scenario, func(t *testing.T) {
			f := newVoiceDeletionFixture(t, true, false)
			dbPath := filepath.Join(f.web.cfg.StateDir, "decisions.db")
			f.web.cfg.Archive = closeOnCleanup(t, hubcore.NewArchiveStore(dbPath))
			f.web.cfg.Favorite = closeOnCleanup(t, hubcore.NewFavoriteStore(dbPath))
			seedProjectDeleteDecisions(t, f.web.cfg.Archive, f.web.cfg.Favorite, f.projectID, f.targetID, f.siblingID)
			metaPath := schema.SessionMetaPath(f.stateDir, f.targetID)
			original, err := os.ReadFile(metaPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(metaPath, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			recoverOwner := func() {}
			switch scenario {
			case "live":
				f.web.cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{SessionID: f.targetID, Status: "active"})
				recoverOwner = func() { f.web.cfg.Roster = hubcore.NewRosterWithEntries() }
			case "unconfirmed", "discovery-error":
				runDir := t.TempDir()
				if scenario == "unconfirmed" {
					writeRendezvous(t, runDir, rendezvous.Entry{PID: os.Getpid(), SessionID: f.targetID, ThreadID: f.targetID})
					f.web.cfg.Roster = liveClaimRoster(runDir, &fakeProber{shouldFail: true})
					f.web.cfg.Roster.Refresh()
					if len(f.web.cfg.Roster.UnconfirmedEntries()) != 1 {
						t.Fatal("missing unconfirmed claim")
					}
					recoverOwner = func() {
						if err := rendezvous.Remove(runDir, os.Getpid()); err != nil {
							t.Fatal(err)
						}
						f.web.cfg.Roster.Refresh()
					}
				} else {
					claim := filepath.Join(runDir, "1.json")
					if err := os.WriteFile(claim, []byte("{"), 0o600); err != nil {
						t.Fatal(err)
					}
					f.web.cfg.Roster = hubcore.NewRoster(runDir, &fakeProber{})
					f.web.cfg.Roster.Refresh()
					if f.web.cfg.Roster.OwnershipError() == nil {
						t.Fatal("missing discovery error")
					}
					recoverOwner = func() {
						if err := os.Remove(claim); err != nil {
							t.Fatal(err)
						}
						f.web.cfg.Roster.Refresh()
					}
				}
			case "missing", "reserved":
				if err := os.Remove(metaPath); err != nil {
					t.Fatal(err)
				}
				if scenario == "missing" {
					break
				}
				owner, err := llm.NewSessionAPILogger(f.stateDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = owner.Close() })
				if err := owner.ReserveSession(f.targetID); err != nil {
					t.Fatal(err)
				}
				recoverOwner = func() {
					if err := owner.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.web.cfg.Past = closeOnCleanup(t, hubcore.NewPastIndexWithDB(f.web.cfg.Past.StateGlob(), filepath.Join(f.web.cfg.StateDir, "cold.db")))
			// The configured history may live outside the default state root.
			// Neither absence nor reservations may be inferred from that root.
			f.web.cfg.StateDir = t.TempDir()
			if _, ok := f.web.cfg.Past.Find(f.targetID); ok {
				t.Fatal("metadata miss not exercised")
			}
			response := mustDeleteSession(t, f.web, f.targetID)
			if len(response.Deleted) != 0 || len(response.Skipped) != 1 || response.Skipped[0].ID != f.targetID {
				t.Errorf("uncertain or owned target not refused: %+v", response)
			}
			if scenario == "reserved" && len(response.Skipped) == 1 && response.Skipped[0].Kind != appwire.SkipKindLive {
				t.Errorf("reservation not detected: %+v", response.Skipped)
			}
			journal, err := f.web.voice.store()
			if err != nil {
				t.Fatal(err)
			}
			assertVoiceDeletionRecords(t, journal, f.target, true)
			assertVoiceDeletionRecords(t, journal, f.sibling, true)
			assertArchiveDecisionPresent(t, f.web.cfg.Archive, "session", f.targetID, true)
			assertProjectDeleteDecisionPresent(t, dbPath, "session", f.targetID, true)
			if _, err := os.Stat(schema.SessionTranscriptPath(f.stateDir, f.targetID)); err != nil {
				t.Fatal(err)
			}
			recoverOwner()
			if err := os.WriteFile(metaPath, original, 0o600); err != nil {
				t.Fatal(err)
			}
			response = mustDeleteSession(t, f.web, f.targetID)
			if len(response.Deleted) != 1 || response.Deleted[0] != f.targetID || len(response.Skipped) != 0 {
				t.Fatalf("ordinary deletion did not recover: %+v", response)
			}
			assertVoiceDeletionRecords(t, journal, f.target, false)
			assertVoiceDeletionRecords(t, journal, f.sibling, true)
			assertArchiveDecisionAbsent(t, f.web.cfg.Archive, "session", f.targetID)
			assertProjectDeleteDecisionAbsent(t, dbPath, "session", f.targetID)
			assertArchiveDecisionPresent(t, f.web.cfg.Archive, "session", f.siblingID, true)
			assertProjectDeleteDecisionPresent(t, dbPath, "session", f.siblingID, true)
		})
	}
}

func TestVoiceSessionDeletionAbsentHistoryRespectsReservation(t *testing.T) {
	f := newVoiceDeletionFixture(t, true, false)
	if response := mustDeleteSession(t, f.web, f.targetID); len(response.Deleted) != 1 {
		t.Fatalf("initial deletion not exercised: %+v", response)
	}
	if _, err := os.Stat(filepath.Join(schema.SessionsDir(f.stateDir), f.targetID+schema.SessionMetaTombstoneSuffix)); err != nil {
		t.Fatal(err)
	}
	journal, err := f.web.voice.store()
	if err != nil {
		t.Fatal(err)
	}
	// Retained journal rows model cleanup still pending after artifact deletion.
	f.target = seedVoiceDeletionRecords(t, journal, f.targetID)
	owner, err := llm.NewSessionAPILogger(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if err := owner.ReserveSession(f.targetID); err != nil {
		t.Fatal(err)
	}
	f.web.cfg.Past = closeOnCleanup(t, hubcore.NewPastIndexWithDB(f.web.cfg.Past.StateGlob(), filepath.Join(t.TempDir(), "cold.db")))
	f.web.cfg.StateDir = t.TempDir()
	if _, ok := f.web.cfg.Past.Find(f.targetID); ok {
		t.Fatal("metadata miss not exercised")
	}
	response := mustDeleteSession(t, f.web, f.targetID)
	if len(response.Deleted) != 0 || len(response.Skipped) != 1 || response.Skipped[0].Kind != appwire.SkipKindLive {
		t.Errorf("tombstoned reservation not protected: %+v", response)
	}
	assertVoiceDeletionRecords(t, journal, f.target, true)
	assertVoiceDeletionRecords(t, journal, f.sibling, true)
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	response = mustDeleteSession(t, f.web, f.targetID)
	if len(response.Deleted) != 0 || len(response.Skipped) != 0 {
		t.Fatalf("absent-history retry did not recover: %+v", response)
	}
	assertVoiceDeletionRecords(t, journal, f.target, false)
	assertVoiceDeletionRecords(t, journal, f.sibling, true)
	if _, err := os.Stat(schema.SessionAPILogPath(f.stateDir, f.targetID)); !os.IsNotExist(err) {
		t.Fatalf("retry left an API-log artifact: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.web.cfg.StateDir, "projects", "sessions")); !os.IsNotExist(err) {
		t.Fatalf("retry reserved the wrong bucket: %v", err)
	}
}

func TestVoiceSessionDeletionGenuinelyAbsentHistory(t *testing.T) {
	f := newVoiceDeletionFixture(t, true, false)
	journal, err := f.web.voice.store()
	if err != nil {
		t.Fatal(err)
	}
	id := projectDeleteCanonicalSessionIDs[2]
	records := seedVoiceDeletionRecords(t, journal, id)
	if _, ok := f.web.cfg.Past.Find(id); ok {
		t.Fatal("absent history not exercised")
	}
	response := mustDeleteSession(t, f.web, id)
	if len(response.Deleted) != 0 || len(response.Skipped) != 0 {
		t.Fatalf("absent history: %+v", response)
	}
	assertVoiceDeletionRecords(t, journal, records, false)
	assertVoiceDeletionRecords(t, journal, f.target, true)
	assertVoiceDeletionRecords(t, journal, f.sibling, true)
}

// A voice history or renewal read must not accept saved history when the live
// daemon read fails: the retryable transport error has to reach the bridge so
// it can hold speech instead of closing on a daemonless authority response.
func TestLiveOnlyReadRejectsSavedHistoryAfterOutage(t *testing.T) {
	const id = "02wMz5Txv5aIxgf9yVdd0N"
	root := t.TempDir()
	state := filepath.Join(root, "projects", "project-voice-0000000000")
	if err := os.MkdirAll(filepath.Join(state, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(state, "sessions", id+".transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(schema.Turn{
		Format: schema.TurnFormatIdentity, TurnID: "turn_saved",
		TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput,
		Message: llm.User("saved history"),
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	indexPastTranscriptForTest(t, state, id)
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{Past: past}
	params := appwire.ThreadReadParams{
		Ref: "local:" + id, IncludeTurns: true, ItemLimit: 40, LiveOnly: true,
	}
	outage := appwire.RetryableSessionUnavailable("relay connection ended before route publication")
	if _, ok, err := unavailableThreadReadResponse(t.Context(), cfg, appsource.NewRegistry(), params); err != nil || ok {
		t.Fatalf("live-only read served saved history after an outage: ok=%v err=%v", ok, err)
	}
	if allowsPastFallbackAfterLiveReadFailure(nil, params, outage) {
		t.Fatal("a live-only read allowed saved-history fallback after a relay outage")
	}
}

// A live-only read that loses its relay, then blocks through the hub's retry
// budget, must surface the retryable outage rather than the budget's
// DeadlineExceeded: the bridge classifies only the former as an outage, and a
// deadline here would close it and interrupt speech.
func TestLiveOnlyReadPreservesRetryableOutagePastRetryBudget(t *testing.T) {
	var calls atomic.Int32
	client, _, sessionID := newLiveReadHub(t, func(string) (appsource.RelayReadResult, error) {
		return appsource.RelayReadResult{}, appwire.RetryableSessionUnavailable("unexpected source read")
	}, hubcore.RelayLifecycleHooks{ReadThreadFailure: func(ctx context.Context, _ appwire.ThreadReadParams) error {
		if calls.Add(1) == 1 {
			return appwire.RetryableSessionUnavailable("relay connection ended before route publication")
		}
		<-ctx.Done()
		return ctx.Err()
	}})
	_, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: "local:" + sessionID, IncludeTurns: true,
		ItemLimit: appwire.TranscriptItemPageLimit, LiveOnly: true,
	})
	if err == nil {
		t.Fatal("live-only read succeeded after its source failed")
	}
	if !voiceRelayOutage(err) {
		t.Fatalf("retry budget replaced the retryable outage with %T %v", err, err)
	}
}

// A retry that dies on the budget must not replace a terminal verdict the read
// returned as the deadline fired: only the budget's own DeadlineExceeded keeps
// the earlier retryable failure.
func TestLiveOnlyReadBudgetKeepsTerminalVerdict(t *testing.T) {
	var calls atomic.Int32
	client, _, sessionID := newLiveReadHub(t, func(string) (appsource.RelayReadResult, error) {
		return appsource.RelayReadResult{}, appwire.RetryableSessionUnavailable("unexpected source read")
	}, hubcore.RelayLifecycleHooks{ReadThreadFailure: func(ctx context.Context, _ appwire.ThreadReadParams) error {
		if calls.Add(1) == 1 {
			return appwire.RetryableSessionUnavailable("relay connection ended before route publication")
		}
		<-ctx.Done()
		return appwire.InvalidParams("cursor is no longer valid")
	}})
	_, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: "local:" + sessionID, IncludeTurns: true,
		ItemLimit: appwire.TranscriptItemPageLimit, LiveOnly: true,
	})
	if err == nil {
		t.Fatal("live-only read succeeded after a terminal retry failure")
	}
	if voiceRelayOutage(err) {
		t.Fatalf("the retry budget masked a terminal verdict with %T %v", err, err)
	}
}

// A live-only read that loses its relay must return the retryable outage before
// ownership recovery: a roster-backed hub would otherwise run an unbudgeted
// re-read and replace the outage with a daemonless Unavailable, which the voice
// bridge treats as terminal.
func TestLiveOnlyReadPreservesOutageBeforeOwnershipRecovery(t *testing.T) {
	var calls atomic.Int32
	client, _, sessionID := newDaemonLiveReadHub(t, func(string, int32) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{}, appwire.Unavailable("ownership recovery read")
	}, true, hubcore.RelayLifecycleHooks{ReadThreadFailure: func(ctx context.Context, _ appwire.ThreadReadParams) error {
		switch calls.Add(1) {
		case 1:
			return appwire.RetryableSessionUnavailable("relay connection ended before route publication")
		case 2:
			<-ctx.Done()
			return ctx.Err()
		default:
			return appwire.Unavailable("ownership recovery re-read failed")
		}
	}})
	_, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: "local:" + sessionID, IncludeTurns: true,
		ItemLimit: appwire.TranscriptItemPageLimit, LiveOnly: true,
	})
	if err == nil || !voiceRelayOutage(err) {
		t.Fatalf("live-only read after ownership recovery = %T %v, want the retryable outage", err, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("relay reads = %d, want 2 (the retry budget, no ownership re-read)", got)
	}
}

// A replaced socket retires its subscription under a concurrent baseline read,
// and the relay marks that refusal automatically retryable. The read that
// proves the live manager waits it out rather than failing on the first shot:
// the #6291 shape without a live stack.
func TestReadLiveManagerRetriesRetryableRefusal(t *testing.T) {
	var calls int
	// pollRead waits between reads on the stack's notifications channel and its
	// context, so a stub stack needs a real client and a live context.
	read := (&voiceCorrectionStack{ctx: context.Background(), client: appwire.NewClient(nil), instance: "instance"}).readLiveManagerAfter(t, "baseline after device close", func() (appwire.ThreadReadResponse, error) {
		calls++
		if calls <= 2 {
			return appwire.ThreadReadResponse{}, appwire.RetryableSessionUnavailable("thread subscription is unavailable")
		}
		return appwire.ThreadReadResponse{
			BootGeneration: "boot",
			Thread: appwire.Thread{Evener: appwire.EvenerThread{
				InstanceID: "instance", Manager: true, MutationStateAuthoritative: true,
				ConversationProvenance: &appwire.ConversationProvenanceState{Authoritative: true},
			}},
		}, nil
	})
	if calls != 3 || read.Thread.Evener.InstanceID != "instance" {
		t.Fatalf("retryable refusal did not converge on the live manager: calls=%d", calls)
	}
}

func TestVoicePlaybackProgressRefreshesOnCompletion(t *testing.T) {
	t.Parallel()
	for _, outputComplete := range []bool{false, true} {
		t.Run(fmt.Sprintf("outputComplete=%v", outputComplete), func(t *testing.T) {
			ctx := t.Context()
			journal, err := hubcore.NewVoiceJournal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = journal.Close() })
			binding := hubcore.VoiceBinding{ID: "binding", Ref: "local:manager", InstanceID: "instance", Epoch: "epoch", Active: true, ExpiresAt: time.Now().Add(time.Hour)}
			if err := journal.CreateBinding(ctx, binding, false); err != nil {
				t.Fatal(err)
			}
			delivery := hubcore.SpeechDelivery{ID: "delivery", BindingID: binding.ID, Epoch: binding.Epoch, InstanceID: binding.InstanceID, CanonicalSourceItemID: "source", CanonicalText: "fixture-591", OriginatingRequestID: "request", FrontierID: "frontier", PresentationGeneration: 2}
			if err := journal.CreateSpeechDelivery(ctx, delivery); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"first", "second"} {
				item := hubcore.SpeechDeliveryItem{ResponseID: "response", ItemID: id, GeneratedSamples: 480, QueuedSamples: 480}
				if _, err := journal.UpdateSpeechDelivery(ctx, delivery.ID, hubcore.SpeechDeliveryUpdate{Epoch: binding.Epoch, PresentationGeneration: 2, Item: &item}); err != nil {
					t.Fatal(err)
				}
			}
			delivery, err = journal.UpdateSpeechDelivery(ctx, delivery.ID, hubcore.SpeechDeliveryUpdate{Epoch: binding.Epoch, PresentationGeneration: 2, OutputComplete: outputComplete})
			if err != nil {
				t.Fatal(err)
			}
			bridge := voiceBridge{ctx: ctx, journal: journal, binding: binding, delivery: &delivery}
			record := func(item string, samples int64, complete, refresh bool) {
				t.Helper()
				if err := bridge.recordPlayed(voiceControl{DeliveryID: delivery.ID, Generation: 2, ItemID: item, Samples: samples, Complete: complete}); err != nil {
					t.Fatal(err)
				}
				if bridge.refresh != refresh {
					t.Errorf("item=%s samples=%d complete=%v refresh=%v, want %v", item, samples, complete, bridge.refresh, refresh)
				}
				stored, err := journal.SpeechDelivery(ctx, delivery.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, got := range stored.Items {
					if got.ItemID == item && (got.PlayedSamples != samples || got.PlaybackComplete != complete) {
						t.Fatalf("progress was not persisted: %+v", got)
					}
				}
				bridge.refresh = false
			}
			record("first", 240, false, false)
			record("first", 240, false, false)
			record("first", 480, true, false)
			record("first", 480, true, false)
			// A pending history/provenance refresh must survive progress updates.
			bridge.refresh = true
			record("second", 240, false, true)
			record("second", 480, false, false)
			record("second", 480, true, outputComplete)
			record("second", 480, true, false)
			if bridge.playbackFinished() != outputComplete {
				t.Fatal("playback completion lost the provider-completion boundary")
			}
		})
	}
}

func TestVoicePresentationRejectsPublicInput(t *testing.T) {
	server := newHubAppServer(hubcore.WebConfig{}, appsource.NewRegistry())
	for _, method := range []string{appwire.MethodThreadStart, appwire.MethodTurnStart, appwire.MethodTurnSteer, appwire.MethodTurnQueue, appwire.MethodTurnDrainAsSteer} {
		t.Run(method, func(t *testing.T) {
			// The missing source makes dispatch past this boundary observable without
			// launching work. These are otherwise valid platform evidence fields.
			params := map[string]any{
				"ref": "missing:thread", "expectedInstanceId": "instance", "clientMutationId": "mutation",
				"input": []any{map[string]any{"type": "text", "text": "REFERENCE-149", "voicePresentation": map[string]any{
					"version": 1, "deliveryId": "delivery", "bindingId": "binding", "epoch": "epoch", "instanceId": "instance",
					"canonicalSourceItemId": "source", "originatingRequestId": "request", "frontierId": "frontier",
					"runGeneration": 1, "presentationGeneration": 1, "generatedTranscript": "SPEECH-151",
					"transcriptTruncated": false, "outputComplete": false, "interrupted": true, "sampleRateHz": 24000,
					"items": []any{map[string]any{"responseId": "response", "itemId": "item", "generatedSamples": 480, "queuedSamples": 480, "playedSamples": 240, "playbackComplete": false}},
				}}},
			}
			_, err := exactDispatch(context.Background(), t, server, method, params)
			wire, ok := wireErrorFromError(err)
			if !ok || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("public presentation reached session routing: %v", err)
			}
		})
	}
}

func TestVoicePresentationRequiresOriginalManagerCapability(t *testing.T) {
	t.Parallel()
	b := voiceBridge{binding: hubcore.VoiceBinding{Ref: "local:manager", InstanceID: "instance"}}
	read := appwire.ThreadReadResponse{Snapshot: &appwire.SnapshotIdentity{Incarnation: "history"}}
	read.Thread.Evener.Ref = b.binding.Ref
	read.Thread.Evener.InstanceID = b.binding.InstanceID
	read.Thread.Evener.Manager = true
	read.Thread.Evener.MutationStateAuthoritative = true
	read.Thread.Evener.ConversationProvenance = &appwire.ConversationProvenanceState{Version: 1, InstanceID: b.binding.InstanceID, Authoritative: true}
	if b.validSpeechRead(read) {
		t.Fatal("bridge accepted a manager that cannot preserve presentation context")
	}
	read.Thread.Evener.Capabilities.VoicePresentationContextV1 = true
	if !b.validSpeechRead(read) {
		t.Fatal("capable original manager was refused")
	}
	read.Thread.Evener.InstanceID = "replacement"
	if b.validSpeechRead(read) {
		t.Fatal("replacement instance inherited the binding")
	}
}

func TestPickOpenAIVoiceProvider(t *testing.T) {
	instances := []registry.Instance{
		{Name: "openai-codex", ProviderID: "openai-codex", Base: "openai-codex", Protocol: registry.ProtocolOpenAIResponses},
		{Name: "openai", ProviderID: "openai", Base: "openai", Protocol: registry.ProtocolOpenAIResponses},
		{Name: "groq", ProviderID: "groq", Base: "groq", Protocol: registry.ProtocolOpenAIChat},
		{Name: "anthropic", Protocol: registry.ProtocolAnthropic},
	}
	for _, test := range []struct {
		name        string
		defaultName string
		want        string
	}{
		{name: "openai-default", defaultName: "openai", want: "openai"},
		// A Codex login speaks the OpenAI protocol but not OpenAI's Realtime endpoint.
		{name: "skips-codex-default", defaultName: "openai-codex", want: "openai"},
		{name: "openai-compatible-default-falls-through", defaultName: "groq", want: "openai"},
		{name: "non-openai-default-falls-through", defaultName: "anthropic", want: "openai"},
		{name: "no-default-falls-to-openai", want: "openai"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := pickOpenAIVoiceProvider(test.defaultName, instances)
			if err != nil || got != test.want {
				t.Fatalf("pick = %q, %v, want %q", got, err, test.want)
			}
		})
	}
	if _, err := pickOpenAIVoiceProvider("", []registry.Instance{{Name: "anthropic", Protocol: registry.ProtocolAnthropic}}); err == nil {
		t.Fatal("no OpenAI-transport instance must refuse voice rather than name a non-Realtime provider")
	}
	if _, err := pickOpenAIVoiceProvider("groq", []registry.Instance{
		{Name: "groq", ProviderID: "groq", Base: "groq", Protocol: registry.ProtocolOpenAIChat},
	}); err == nil {
		t.Fatal("an OpenAI-compatible instance must not be chosen as the Realtime provider")
	}
	// An instance whose base is named "openai" but whose endpoint is a gateway
	// (Lunaroute, Groq's OpenAI shim) has no Realtime endpoint; first-party
	// OpenAI wins even when the gateway is the hub's default.
	gateway := registry.Instance{
		Name: "lunaroute", ProviderID: "lunaroute", Base: "openai", Protocol: registry.ProtocolOpenAIResponses,
		BaseURL: "https://gw.lunaroute.com/v1",
	}
	firstParty := registry.Instance{
		Name: "openai", ProviderID: "openai", Base: "openai", Protocol: registry.ProtocolOpenAIResponses,
		BaseURL: "https://api.openai.com/v1",
	}
	if got, err := pickOpenAIVoiceProvider("lunaroute", []registry.Instance{gateway, firstParty}); err != nil || got != "openai" {
		t.Fatalf("gateway default pick = %q, %v, want openai", got, err)
	}
	if _, err := pickOpenAIVoiceProvider("lunaroute", []registry.Instance{gateway}); err == nil {
		t.Fatal("an OpenAI-protocol gateway alone must not be chosen as the Realtime provider")
	}
	// An explicitly configured OpenAI instance with no credential cannot reach
	// the Realtime endpoint, so it must not make voice look available.
	credentialless := registry.Instance{
		Name: "openai", ProviderID: "openai", Base: "openai", Protocol: registry.ProtocolOpenAIResponses,
		BaseURL: "https://api.openai.com/v1", Auth: registry.AuthBearer, CredentialSource: "none",
	}
	if _, err := pickOpenAIVoiceProvider("openai", []registry.Instance{credentialless}); err == nil {
		t.Fatal("a credentialless OpenAI instance must not be chosen as the Realtime provider")
	}
	credentialed := credentialless
	credentialed.Name, credentialed.ProviderID, credentialed.CredentialSource = "house", "openai", "api_key"
	if got, err := pickOpenAIVoiceProvider("openai", []registry.Instance{credentialless, credentialed}); err != nil || got != "house" {
		t.Fatalf("credentialless default pick = %q, %v, want the credentialed instance", got, err)
	}
}

func TestVoiceSpeechTextRequiresExactSuccessfulPendingQuestion(t *testing.T) {
	t.Parallel()
	base := appwire.ThreadItem{
		Type: "commandExecution", ToolName: "ask_user", Status: appwire.TurnStatusCompleted,
		TurnID: "execution", CallID: "call", Text: "UNTRUSTED-TEXT-17", ArgumentsJSON: `{"question":"ORIGINAL-ARGUMENTS-19"}`,
		Raw: json.RawMessage(`{"version":1,"questions":[{"question":"EXECUTED-QUESTION-23","options":[{"label":"OPTION-A-29"},{"label":"OPTION-B-31"}]}]}`),
	}
	pending := appwire.PendingAskState{Version: 1, InstanceID: "instance", Revision: 1, Calls: []appwire.PendingAskCall{{TurnID: "execution", CallID: "call"}}}
	for _, name := range []string{"exact", "resolved", "different_call", "different_execution", "different_instance", "unknown", "failed", "in_progress", "prevalidation", "error", "other_tool", "other_type", "missing_canonical", "legacy", "invalid_json", "empty_questions", "empty_question", "empty_option", "future_state", "future_pending"} {
		t.Run(name, func(t *testing.T) {
			item := base
			state := appwire.ClonePendingAsk(&pending)
			switch name {
			case "resolved":
				state.Calls = nil
			case "different_call":
				state.Calls[0].CallID = "another-call"
			case "different_execution":
				state.Calls[0].TurnID = "another-execution"
			case "different_instance":
				state.InstanceID = "another-instance"
			case "unknown":
				state = nil
			case "failed":
				item.Status = appwire.TurnStatusFailed
			case "in_progress":
				item.Status = appwire.TurnStatusInProgress
			case "prevalidation":
				item.PrevalOnly = true
			case "error":
				item.Error = "execution-failure"
			case "other_tool":
				item.ToolName = "delegate"
			case "other_type":
				item.Type = "systemMessage"
			case "missing_canonical":
				item.Raw = nil
			case "legacy":
				item.Raw = json.RawMessage(`{"questions":[{"question":"LEGACY-QUESTION-37"}]}`)
			case "invalid_json":
				item.Raw = json.RawMessage(`{"version":`)
			case "empty_questions":
				item.Raw = json.RawMessage(`{"version":1,"questions":[]}`)
			case "empty_question":
				item.Raw = json.RawMessage(`{"version":1,"questions":[{"question":" "}]}`)
			case "empty_option":
				item.Raw = json.RawMessage(`{"version":1,"questions":[{"question":"QUESTION-41","options":[{}]}]}`)
			case "future_state":
				item.Raw = json.RawMessage(`{"version":2,"questions":[{"question":"FUTURE-QUESTION-43"}]}`)
			case "future_pending":
				state.Version = 2
			}
			text := voiceSpeechText(item, state, "instance")
			if name == "exact" {
				if !strings.Contains(text, "EXECUTED-QUESTION-23") || strings.Contains(text, "UNTRUSTED-TEXT-17") || strings.Contains(text, "ORIGINAL-ARGUMENTS-19") {
					t.Fatal("question selection used noncanonical public content")
				}
			} else if text != "" {
				t.Fatalf("ineligible %s source became speech", name)
			}
		})
	}
}

func TestVoiceAskPageDriftUsesHistoryRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		info appwire.ErrorInfo
		want bool
	}{
		{appwire.ErrorAskFenceMismatch, true},
		{appwire.ErrorTranscriptItemCursorStale, true},
		{appwire.ErrorAskFenceUnsupportedOnDaemon, false},
		{appwire.ErrorConflict, false},
	} {
		err := appwire.WireError{Code: appwire.CodeConflict, Data: appwire.ErrorData{EvenerErrorInfo: tc.info}}
		if got := voiceHistoryCursorStale(err); got != tc.want {
			t.Errorf("history recovery for %s=%v, want %v", tc.info, got, tc.want)
		}
	}
}

// TestVoiceSpeechTextReadsLegacyDetailOptionState: ask state recorded by a
// pre-2026-12-04 binary serializes options with the old `detail` key; an ask
// still pending across the upgrade keeps speaking its option text.
func TestVoiceSpeechTextReadsLegacyDetailOptionState(t *testing.T) {
	t.Parallel()
	item := appwire.ThreadItem{
		Type: "commandExecution", ToolName: "ask_user", Status: appwire.TurnStatusCompleted,
		TurnID: "execution", CallID: "call",
		Raw: json.RawMessage(`{"version":1,"questions":[{"question":"Ship today?","options":[{"label":"Yes","detail":"Ready now"},{"label":"No","description":"Needs more time"}]}]}`),
	}
	pending := appwire.PendingAskState{Version: 1, InstanceID: "instance", Revision: 1, Calls: []appwire.PendingAskCall{{TurnID: "execution", CallID: "call"}}}
	got := voiceSpeechText(item, appwire.ClonePendingAsk(&pending), "instance")
	for _, want := range []string{"Ship today?", "Yes. Ready now", "No. Needs more time"} {
		if !strings.Contains(got, want) {
			t.Fatalf("speech %q missing %q", got, want)
		}
	}
}

// A voice connection carries the same provider credentials as a model request,
// so it follows redirects under the same rule.
func TestVoiceProviderRedirects(t *testing.T) {
	const bearer, gatewayKey = "Bearer key-secret", "gw-secret"
	for _, tc := range []struct {
		name             string
		fromTLS, toTLS   bool
		sameHost         bool
		reached          bool
		wantAuth, wantGW string
	}{
		{name: "https to http", fromTLS: true},
		{name: "https to another https port", fromTLS: true, toTLS: true, reached: true},
		{name: "https on one host", fromTLS: true, sameHost: true, reached: true, wantAuth: bearer, wantGW: gatewayKey},
		{name: "http on one host", sameHost: true, reached: true, wantAuth: bearer, wantGW: gatewayKey},
		{name: "http upgrade to https on another port", toTLS: true, reached: true, wantAuth: bearer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var received http.Header
			target := func(w http.ResponseWriter, r *http.Request) {
				received = r.Header.Clone()
				w.WriteHeader(http.StatusTeapot)
			}
			start := func(tls bool, h http.HandlerFunc) *httptest.Server {
				server := httptest.NewUnstartedServer(h)
				if tls {
					server.StartTLS()
				} else {
					server.Start()
				}
				t.Cleanup(server.Close)
				return server
			}
			destination := ""
			if !tc.sameHost {
				destination = start(tc.toTLS, target).URL
			}
			gateway := start(tc.fromTLS, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/target" {
					target(w, r)
					return
				}
				http.Redirect(w, r, destination+"/target", http.StatusTemporaryRedirect)
			})

			config := filepath.Join(t.TempDir(), "providers.toml")
			if err := os.WriteFile(config, []byte(`[providers.gateway]
base = "openai-compatible"
base_url = "`+gateway.URL+`/v1"
api_key = "key-secret"

[providers.gateway.credential_headers]
X-Gateway-Key = "gw-secret"
`), 0o600); err != nil {
				t.Fatal(err)
			}
			web := &WebServer{auth: newTestAuthController(t, t.TempDir(), t.TempDir(), config)}
			endpoint, header, client, err := web.voiceProvider(t.Context(), "gateway")
			if err != nil {
				t.Fatal(err)
			}
			if header.Get("Authorization") != bearer || header.Get("X-Gateway-Key") != gatewayKey {
				t.Fatal("the resolved provider credentials are missing from the voice request")
			}
			// Every httptest TLS server shares one certificate; trust it.
			trusting := httptest.NewTLSServer(nil)
			t.Cleanup(trusting.Close)
			client.Transport = trusting.Client().Transport

			// The target answers no handshake, so the connection always fails.
			if _, err := OpenVoiceRealtime(t.Context(), t.Context(), VoiceRealtimeConfig{
				Endpoint: "ws" + strings.TrimPrefix(endpoint, "http"), Header: header, HTTPClient: client, Model: "m", Voice: "marin",
			}); err == nil {
				t.Fatal("voice connected to a server that refuses the handshake")
			}
			if (received != nil) != tc.reached {
				t.Fatalf("redirect target reached = %t, want %t", received != nil, tc.reached)
			}
			if got := received.Get("Authorization"); got != tc.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tc.wantAuth)
			}
			if got := received.Get("X-Gateway-Key"); got != tc.wantGW {
				t.Errorf("X-Gateway-Key = %q, want %q", got, tc.wantGW)
			}
		})
	}
}

// providerEvent must accumulate chunks in memory and flush the complete pending
// snapshot at milestones, including played receipts and disconnect retirement.
func TestE2E_VoiceSpeechCountersPersistOnlyAtMilestones(t *testing.T) {
	for _, terminal := range []string{"output_done", "interrupt", "disconnect"} {
		t.Run(terminal, func(t *testing.T) {
			f := newVoiceCorrectionStack(t)
			// Count actual INSERT/UPDATE writes in SQLite, not calls to a mocked
			// journal or the bridge's own bookkeeping.
			// The hub also writes this journal. Apply bounded busy waiting to every
			// connection so counter setup and reads wait for its writer to finish.
			dsn := url.URL{Scheme: "file", Path: filepath.Join(f.stack.home, "state", "evener", "voice", "journal.db"), RawQuery: "_pragma=busy_timeout(5000)"}
			db, err := sql.Open("sqlite", dsn.String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			_, err = db.ExecContext(f.ctx, `CREATE TABLE speech_writes (n INTEGER NOT NULL);
INSERT INTO speech_writes VALUES (0);
CREATE TRIGGER count_speech_insert AFTER INSERT ON voice_speech BEGIN UPDATE speech_writes SET n=n+1; END;
CREATE TRIGGER count_speech_update AFTER UPDATE ON voice_speech BEGIN UPDATE speech_writes SET n=n+1; END;`)
			if err != nil {
				t.Fatal(err)
			}
			writes := 0
			checkWrites := func(boundary string, changed bool) {
				t.Helper()
				var count int
				if err := db.QueryRowContext(f.ctx, `SELECT n FROM speech_writes`).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if (changed && count <= writes) || (!changed && count != writes) {
					t.Fatalf("%s: speech journal writes=%d, previous=%d, want changed=%v; persist counters only at durable milestones", boundary, count, writes, changed)
				}
				writes = count
			}
			const reply = "milestone-reply-631"
			f.admit(t, "milestone-input-631", false)
			f.next(t).RespondToolCall("communicate", communicateArgs(reply))
			peer, delivery := voiceStartSpeech(t, f, reply)
			checkWrites("delivery start", true)
			const response, first, second = "milestone-response", "milestone-first", "milestone-second"
			const samples = 240
			pcm := base64.StdEncoding.EncodeToString(make([]byte, samples*2))
			voiceCorrectionAudio(peer, delivery, response, first, pcm)
			voiceJourneyEvent(t, f.device, "audio")
			checkWrites("first item", true)
			assertStored := func(text string, items []hubcore.SpeechDeliveryItem, complete, interrupted bool) {
				t.Helper()
				d := f.delivery(t, delivery.ID)
				if d.GeneratedTranscript != text || !reflect.DeepEqual(d.Items, items) || d.OutputComplete != complete || d.Interrupted != interrupted {
					t.Fatalf("durable delivery lost milestone evidence: %+v, want transcript=%q items=%+v complete=%v interrupted=%v", d, text, items, complete, interrupted)
				}
			}
			firstItem := hubcore.SpeechDeliveryItem{ResponseID: response, ItemID: first, GeneratedSamples: samples, QueuedSamples: samples}
			assertStored("", []hubcore.SpeechDeliveryItem{firstItem}, false, false)
			audio := func(item string) {
				t.Helper()
				voiceCorrectionDelta(peer, response, item, pcm)
				got := voiceJourneyEvent(t, f.device, "audio")
				if got["itemId"] != item || got["pcm"] != pcm {
					t.Fatal("chunk did not reach the device")
				}
			}
			transcript := func(item, text string) {
				t.Helper()
				peer.send(fmt.Sprintf(`{"type":"response.output_audio_transcript.delta","response_id":%q,"item_id":%q,"content_index":0,"delta":%q}`, response, item, text))
				got := voiceJourneyEvent(t, f.device, "speech_text")
				if got["itemId"] != item || got["text"] != text {
					t.Fatal("transcript delta did not reach the device")
				}
			}
			var transcriptText strings.Builder
			for i := range 3 {
				audio(first)
				checkWrites("intermediate audio chunk", false)
				delta := fmt.Sprintf("segment-%d|", i)
				transcript(first, delta)
				transcriptText.WriteString(delta)
				checkWrites("intermediate transcript chunk", false)
			}
			text := transcriptText.String()
			assertStored("", []hubcore.SpeechDeliveryItem{firstItem}, false, false)
			peer.send(fmt.Sprintf(`{"type":"response.output_item.added","response_id":%q,"item":{"id":%q,"type":"message"}}`, response, second))
			audio(second)
			checkWrites("new item flushes earlier chunks", true)
			firstItem.GeneratedSamples, firstItem.QueuedSamples = samples*4, samples*4
			secondItem := hubcore.SpeechDeliveryItem{ResponseID: response, ItemID: second, GeneratedSamples: samples, QueuedSamples: samples}
			assertStored(text, []hubcore.SpeechDeliveryItem{firstItem, secondItem}, false, false)
			audio(first)
			audio(second)
			peer.send(fmt.Sprintf(`{"type":"response.output_audio_transcript.done","response_id":%q,"item_id":%q,"content_index":0,"transcript":%q}`, response, first, text+"tail|"))
			if got := voiceJourneyEvent(t, f.device, "speech_text"); got["text"] != "tail|" {
				t.Fatal("transcript completion lost its unsent suffix")
			}
			text += "tail|"
			checkWrites("audio and transcript completion chunks", false)
			// This played watermark exceeds the last persisted generated count.
			// Receipt validation must use the buffered counters, not stale SQLite.
			firstItem.GeneratedSamples, firstItem.QueuedSamples, firstItem.PlayedSamples = samples*5, samples*5, samples*5
			secondItem.GeneratedSamples, secondItem.QueuedSamples = samples*2, samples*2
			f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":%d}`, delivery.ID, delivery.PresentationGeneration, first, firstItem.PlayedSamples))
			f.device.send(`{"type":"renew"}`)
			voiceJourneyEvent(t, f.device, "renewed")
			checkWrites("played receipt", true)
			assertStored(text, []hubcore.SpeechDeliveryItem{firstItem, secondItem}, false, false)
			audio(second)
			transcript(second, "second-tail|")
			text += "second-tail|"
			checkWrites("chunks after played receipt", false)
			secondItem.GeneratedSamples, secondItem.QueuedSamples = samples*3, samples*3
			switch terminal {
			case "output_done":
				voiceCorrectionDone(peer, delivery, response, first)
				for _, item := range []string{first, second} {
					if got := voiceJourneyEvent(t, f.device, "speech_end"); got["itemId"] != item {
						t.Fatal("output completion lost an audio item")
					}
				}
				voiceJourneyEvent(t, f.device, "delivery_end")
				checkWrites("provider output_done", true)
				assertStored(text, []hubcore.SpeechDeliveryItem{firstItem, secondItem}, true, false)
				for _, item := range []hubcore.SpeechDeliveryItem{firstItem, secondItem} {
					f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":%d,"complete":true}`, delivery.ID, delivery.PresentationGeneration, item.ItemID, item.QueuedSamples))
				}
				f.device.send(`{"type":"renew"}`)
				voiceJourneyEvent(t, f.device, "renewed")
				checkWrites("playback completion receipts", true)
				firstItem.PlaybackComplete, secondItem.PlaybackComplete = true, true
				secondItem.PlayedSamples = secondItem.QueuedSamples
				assertStored(text, []hubcore.SpeechDeliveryItem{firstItem, secondItem}, true, false)
			case "interrupt":
				f.device.send(fmt.Sprintf(`{"type":"interrupt","generation":%d,"playedSamples":{}}`, delivery.PresentationGeneration))
				voiceJourneyEvent(t, f.device, "stop")
				checkWrites("interrupt", true)
				assertStored(text, []hubcore.SpeechDeliveryItem{firstItem, secondItem}, false, true)
				// An acknowledgement arriving after retirement must not overwrite
				// buffered counts or remove the interruption evidence.
				secondItem.PlayedSamples = samples * 2
				f.device.send(fmt.Sprintf(`{"type":"played","deliveryId":%q,"generation":%d,"itemId":%q,"samples":%d}`, delivery.ID, delivery.PresentationGeneration, second, secondItem.PlayedSamples))
				f.device.send(`{"type":"renew"}`)
				voiceJourneyEvent(t, f.device, "renewed")
				checkWrites("late played receipt", true)
				assertStored(text, []hubcore.SpeechDeliveryItem{firstItem, secondItem}, false, true)
			case "disconnect":
				if err := f.device.conn.CloseNow(); err != nil {
					t.Fatal(err)
				}
				f.waitDelivery(t, delivery.ID, func(d hubcore.SpeechDelivery) bool { return d.Interrupted })
				checkWrites("disconnect retirement", true)
				assertStored(text, []hubcore.SpeechDeliveryItem{firstItem, secondItem}, false, true)
			}
		})
	}
}

// A read killed by a replaced daemon connection must be treated as a relay
// outage, not as a fatal speech error: the bridge keeps the delivery and waits
// for recovery's resync (#5696). The relay marks that read automatically
// retryable; other session-unavailable errors, which have no recovery read,
// stay fatal. The message carries the client's method prefix.
func TestVoiceRelayOutageRecognizesReplacedConnection(t *testing.T) {
	replaced := appwire.WireError{
		Code:    appwire.CodeUnavailable,
		Message: "relay connection ended before route publication",
		Data: appwire.ErrorData{
			EvenerErrorInfo:  appwire.ErrorSessionUnavailable,
			RetryDisposition: appwire.RetryDispositionAutomatic,
		},
	}
	replaced.Message = "appwire thread/read: " + replaced.Message
	if !voiceRelayOutage(replaced) {
		t.Fatal("a read that lost its daemon connection was not classified as a relay outage")
	}
	if voiceRelayOutage(appwire.SessionUnavailable("thread not found")) {
		t.Fatal("a terminal session-unavailable error was classified as a relay outage")
	}
	if voiceRelayOutage(errors.New("boom")) {
		t.Fatal("an ordinary error was classified as a relay outage")
	}
	if voiceRelayOutage(appwire.InvalidParams("bad cursor")) {
		t.Fatal("an invalid-params refusal was classified as a relay outage")
	}
}

func TestVoiceReconcileOutagePacing(t *testing.T) {
	b := &voiceBridge{reconcileTimer: time.NewTimer(time.Hour)}
	b.reconcileTimer.Stop()
	b.paceReconcile()
	if !b.reconcile {
		t.Fatal("a paced outage did not re-arm reconciliation")
	}
	if b.reconcileDue(time.Now()) {
		t.Fatal("a paced outage retry was due immediately")
	}
	if !b.reconcileDue(time.Now().Add(voiceReconcileOutageDelay)) {
		t.Fatal("a paced outage retry never became due")
	}
	b.reconcileNow()
	if !b.reconcileDue(time.Now()) {
		t.Fatal("a resync re-arm did not read promptly")
	}
}
