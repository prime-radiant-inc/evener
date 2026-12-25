//go:build dst

package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"simrt"
	"slices"
	"time"

	"github.com/coder/websocket"

	"primeradiant.com/evener/dst/kernel"
)

// Outcomes of a request.
const (
	agreed  = "agreed"
	refused = "refused"
	unknown = "unknown" // the connection broke before the answer
)

// call sends the hub one request, the way a program would that somebody wrote
// against the documented protocol, and hands on how it ended. It does what the
// clients of the run have no control for.
func (r *Runner) call(method string, params map[string]any, done func(outcome string, result json.RawMessage)) {
	w := r.W
	if r.peer == nil || r.peer.Proc.Exited {
		p, err := w.K.Start(kernel.Spec{Label: "peer", Exe: "client", Argv: []string{"client", "peer"}, Env: w.env()})
		if err != nil {
			w.fault("harness", fmt.Sprintf("peer: %v", err))
			return
		}
		r.peer = &Client{w: w, ID: "peer", Proc: p}
	}
	data := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return string(b)
	}
	frames := []string{
		data(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "evener-appwire-v7",
			"clientInfo": map[string]any{"name": "evener-script", "version": "0"}, "capabilities": map[string]any{"experimentalApi": false}}}),
		data(map[string]any{"method": "initialized", "params": map[string]any{}}),
		data(map[string]any{"id": 2, "method": method, "params": params}),
	}
	s := &socket{asks: map[string]ask{}}
	r.calls++
	simrt.GoOn(r.peer.Proc.Image, func() {
		outcome, result := unknown, json.RawMessage(nil)
		defer func() {
			r.calls--
			if done != nil {
				w.After(0, func() { done(outcome, result) })
			}
		}()
		if v := r.versions; v != nil { // whoever writes a program writes it for the hub that there is
			v.running[r.peer.Proc] = slices.DeleteFunc(slices.Clone(v.hub()), func(n string) bool { return n != protocol })
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ws, _, err := websocket.Dial(ctx, "ws"+w.origin()[len("http"):]+"/rpc", &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
			HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
		})
		if err != nil {
			outcome = refused // the request never left
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(-1)
		for _, f := range frames {
			r.peer.asked(s, f)
			if ws.Write(ctx, websocket.MessageText, []byte(f)) != nil {
				return
			}
		}
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			r.peer.answered(s, data)
			var m struct {
				ID     int
				Result json.RawMessage
				Error  *struct{ Message string }
			}
			if json.Unmarshal(data, &m) != nil || m.ID != 2 {
				continue
			}
			outcome, result = agreed, m.Result
			if m.Error != nil {
				outcome = refused
				w.K.Trace.Note("peer", "refused", method+": "+m.Error.Message)
			}
			_ = ws.Close(websocket.StatusNormalClosure, "")
			return
		}
	})
}

// ask waits for the answer to a request and decodes it into result. It reports
// whether the hub agreed.
func (r *Runner) ask(method string, params map[string]any, result any) bool {
	ok, ended := false, false
	r.call(method, params, func(outcome string, raw json.RawMessage) {
		ended = true
		ok = outcome == agreed && (result == nil || json.Unmarshal(raw, result) == nil)
	})
	r.W.Run(2*time.Minute, func() bool { return ended })
	return ok
}
