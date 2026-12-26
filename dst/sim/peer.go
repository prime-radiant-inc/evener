//go:build dst

package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"simrt"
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

// demand is one request of a program.
type demand struct {
	method string
	params map[string]any
}

// reply is how a request ended.
type reply struct {
	outcome string
	result  json.RawMessage
	why     string // what the hub said when it refused
}

// call sends the hub one request and hands on how it ended. It does what the
// clients of the run have no control for.
func (r *Runner) call(method string, params map[string]any, done func(outcome string, result json.RawMessage)) {
	r.talk([]demand{{method, params}}, func(_ int, x reply) {
		if done != nil {
			done(x.outcome, x.result)
		}
	})
}

// talk sends the hub requests on a connection of their own, the way a program
// would that somebody wrote against the documented protocol: one right after
// the other, without waiting for answers. It hands on how each of them ended.
func (r *Runner) talk(demands []demand, heard func(i int, x reply)) {
	w := r.W
	if r.peer == nil || r.peer.Proc.Exited || r.versions != nil && r.versions.parted(r.peer) {
		p, err := w.K.Start(kernel.Spec{Label: "peer", Exe: "client", Argv: []string{"client", "peer"}, Env: w.env()})
		if err != nil {
			w.fault("harness", fmt.Sprintf("peer: %v", err))
			return
		}
		r.peer = &Client{w: w, ID: "peer", Proc: p, failed: map[string]time.Duration{}, conns: map[string]*socket{}}
	}
	data := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return string(b)
	}
	frames := []string{
		data(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "evener-appwire-v7",
			"clientInfo": map[string]any{"name": "evener-script", "version": "0"}, "capabilities": map[string]any{"experimentalApi": false}}}),
		data(map[string]any{"method": "initialized", "params": map[string]any{}}),
	}
	for i, d := range demands {
		frames = append(frames, data(map[string]any{"id": i + 2, "method": d.method, "params": d.params}))
	}
	peer, s := r.peer, &socket{asks: map[string]ask{}}
	r.calls++
	id := fmt.Sprint(w.Now(), " ", r.calls)
	peer.conns[id] = s
	simrt.GoOn(r.peer.Proc.Image, func() {
		replies := make([]*reply, len(demands))
		otherwise := unknown
		tell := func(i int, x reply) {
			replies[i] = &x
			w.After(0, func() { heard(i, x) })
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		defer func() {
			r.calls--
			delete(peer.conns, id)
			if ctx.Err() != nil { // the hub never answered
				for _, x := range s.asks {
					w.took(x)
				}
			}
			for i, x := range replies {
				if x == nil {
					tell(i, reply{outcome: otherwise})
				}
			}
		}()
		ws, _, err := websocket.Dial(ctx, "ws"+w.origin()[len("http"):]+"/rpc", &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
			HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
		})
		if err != nil {
			otherwise = refused // the requests never left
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
		for left := len(demands); left > 0; {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			r.peer.answered(s, data)
			var m struct {
				ID     int
				Result json.RawMessage
				Error  json.RawMessage
			}
			if json.Unmarshal(data, &m) != nil || m.ID < 2 {
				continue
			}
			left--
			x := reply{outcome: agreed, result: m.Result}
			if m.Error != nil {
				var e struct{ Message string }
				_ = json.Unmarshal(m.Error, &e)
				x = reply{refused, m.Error, e.Message}
				w.K.Trace.Note("peer", "refused", demands[m.ID-2].method+": "+e.Message)
			}
			tell(m.ID-2, x)
		}
		_ = ws.Close(websocket.StatusNormalClosure, "")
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
