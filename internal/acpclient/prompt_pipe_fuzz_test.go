package acpclient

import (
	"encoding/json"
	"fmt"
	"io"
	"testing"
)

// FuzzPromptPipeWrite checks what a cancel waiting for each prompt can observe
// while the peer reads a frame and after it receives the last byte.
func FuzzPromptPipeWrite(f *testing.F) {
	const prompt = "session/prompt"
	f.Add(prompt, "session/cancel", "hello")
	f.Add("session/cancel", prompt, prompt)
	f.Add("initialize", "session/new", "")
	f.Fuzz(func(t *testing.T, first, second, text string) {
		if len(first)+len(second)+len(text) > 1024 {
			t.Skip()
		}
		body, _ := json.Marshal(text)
		params := `,"params":{"sessionId":"s","prompt":[{"type":"text","text":` + string(body) + `}]}}` + "\n"
		var pipe promptPipe
		for turn, method := range []string{first, second} {
			ready := make(chan struct{})
			pipe.pending.Store(&ready)
			prefix := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,`, turn+1)
			name, _ := json.Marshal(method)
			request := prefix + `"method":` + string(name) + params
			match := prefix + `"method":"session/prompt"` + params
			closed := false
			for _, step := range []struct {
				frame string
				ready bool
			}{
				{prefix + `"result":{"method":` + string(name) + `}}` + "\n", false},
				{request[:len(request)-2] + "\n", false}, // missing the envelope's closing brace
				{request, method == prompt},
				{match, true},
				{match, true}, // no pending send remains
			} {
				checkPromptWrite(t, &pipe, step.frame, ready, closed, step.ready)
				closed = step.ready
			}
		}
	})
}

func checkPromptWrite(t *testing.T, pipe *promptPipe, frame string, ready <-chan struct{}, before, after bool) {
	t.Helper()
	r, w := io.Pipe()
	pipe.Writer = w
	go func() {
		n, err := pipe.Write([]byte(frame))
		if n != len(frame) || err != nil {
			t.Errorf("Write = (%d, %v), want (%d, nil)", n, err, len(frame))
		}
		_ = w.Close()
	}()
	isReady := func() bool {
		select {
		case <-ready:
			return true
		default:
			return false
		}
	}
	// The write cannot finish while the last byte is still in the pipe.
	head := make([]byte, len(frame)-1)
	_, headErr := io.ReadFull(r, head)
	readyDuringWrite := isReady()
	tail, tailErr := io.ReadAll(r)
	_ = r.Close()
	if headErr != nil || tailErr != nil || string(append(head, tail...)) != frame {
		t.Fatalf("peer received %q + %q (%v, %v), want %q", head, tail, headErr, tailErr, frame)
	}
	if got := isReady(); readyDuringWrite != before || got != after {
		t.Fatalf("ready during/after write of %q = %t/%t, want %t/%t", frame, readyDuringWrite, got, before, after)
	}
}
