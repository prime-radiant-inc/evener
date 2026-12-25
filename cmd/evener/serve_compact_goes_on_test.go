package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// gatedCompactionProvider answers every turn at once and, once armed, holds the
// next call until its context ends.
type gatedCompactionProvider struct {
	armed   atomic.Bool
	entered chan struct{}
}

func (p *gatedCompactionProvider) Name() string { return "openai" }

func (p *gatedCompactionProvider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if response, ok := scriptedSessionNamerResponse(p.Name(), req); ok {
		return response, nil
	}
	if p.armed.Load() {
		p.entered <- struct{}{}
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	return scriptedCommunicate("done"), nil
}

func (p *gatedCompactionProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// Every client of a daemon sees a compaction whose own client left, may stop or
// clear it, and sees the thread rest once it is over.
func TestRunServeCompactionGoesOnWithoutItsClient(t *testing.T) {
	stop := func(t *testing.T, call func(string, any) error, instance string) {
		if err := call(appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
			Ref: "local:" + instance, ClientMutationID: "stop", ExpectedInstanceID: instance,
		}); err != nil {
			t.Errorf("Stop: %v", err)
		}
	}
	clearThread := func(t *testing.T, call func(string, any) error, instance string) {
		if err := call(appwire.MethodThreadClear, appwire.ThreadClearParams{
			Ref: "local:" + instance, ClientMutationID: "clear", ExpectedInstanceID: instance,
		}); err != nil {
			t.Errorf("Clear: %v", err)
		}
	}
	for name, end := range map[string]func(*testing.T, func(string, any) error, string){"stop": stop, "clear": clearThread} {
		t.Run(name, func(t *testing.T) {
			model := &gatedCompactionProvider{entered: make(chan struct{}, 4)}
			deps, state, args := newClearServeDeps(t)
			deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
				client := llm.NewClient()
				client.Register(model)
				return client, func() error { return nil }, nil
			}
			deps.serveHTTP = func(*http.Server, net.Listener) error {
				defer state.srv.shutdown()
				// TRIPWIRE: scripted in-process provider; only fires on a hang.
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				call := func(ctx context.Context, method string, params any) error {
					raw, err := json.Marshal(params)
					if err != nil {
						return err
					}
					_, err = state.srv.AppServer().Router().Dispatch(ctx, appwire.Request{Method: method, Params: raw})
					return err
				}
				sess := state.session(0)
				for range 8 {
					if _, err := sess.ProcessInput(ctx, "work", nil); err != nil {
						t.Errorf("ProcessInput: %v", err)
						return http.ErrServerClosed
					}
				}
				// The server learns from the session's events that a turn ended, and
				// ProcessInput does not wait for that.
				testwait.Until(t, "the last turn to end at the server", func() bool {
					return readServerThread(t, state.srv.Server).Thread.Status.Type == appwire.ThreadStatusIdle
				})
				model.armed.Store(true)

				client, leave := context.WithCancel(ctx)
				defer leave()
				left := make(chan error, 1)
				go func() {
					left <- call(client, appwire.MethodThreadCompactStart, appwire.ThreadCompactStartParams{Ref: "local:" + sess.ID()})
				}()
				select {
				case <-model.entered:
				case err := <-left:
					t.Errorf("the compaction asked for no summary: %v", err)
					return http.ErrServerClosed
				}
				leave()
				<-left

				thread := readServerThread(t, state.srv.Server).Thread
				caps := thread.Evener.Capabilities
				if thread.Status.Type != appwire.ThreadStatusActive || !caps.Interrupt || !caps.Clear || !caps.Send {
					t.Errorf("a client that comes back reads status %q, interrupt %t, clear %t, send %t; want a running thread that can be stopped, cleared and written to",
						thread.Status.Type, caps.Interrupt, caps.Clear, caps.Send)
				}
				end(t, func(method string, params any) error { return call(ctx, method, params) }, sess.ID())
				if got := readServerThread(t, state.srv.Server).Thread.Status.Type; got != appwire.ThreadStatusIdle {
					t.Errorf("status after %s = %q, want idle", name, got)
				}
				return http.ErrServerClosed
			}
			if err := runServeWithDeps(args, deps); err != nil {
				t.Fatalf("runServeWithDeps: %v", err)
			}
		})
	}
}
