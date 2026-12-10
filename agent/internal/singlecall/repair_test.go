package singlecall_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

func TestCallerOneShotRepair(t *testing.T) {
	t.Parallel()

	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"mood":   map[string]any{"type": "string", "enum": []any{"pos", "neg", "neutral"}},
			"ok":     map[string]any{"type": "boolean"},
			"amount": map[string]any{"type": "number", "minimum": 0, "maximum": 10000},
			"count":  map[string]any{"type": "integer", "minimum": 0, "maximum": 10},
		},
		"required": []any{"mood", "ok", "amount", "count"},
	}

	t.Run("out-of-range value triggers exactly one tool-less repair call", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				if len(req.Tools) != 0 || !req.RequireNoTools {
					t.Errorf("repair/query request must enforce zero tools: tools=%d requireNoTools=%v", len(req.Tools), req.RequireNoTools)
				}
				n := calls.Add(1)
				if n == 1 {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message:  llm.Assistant(`{"mood":"pos","ok":true,"amount":50,"count":11}`),
						Usage:    llm.Usage{InputTokens: 30, OutputTokens: 10, TotalTokens: 40},
					}, nil
				}
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"mood":"pos","ok":true,"amount":50,"count":9}`),
					Usage:    llm.Usage{InputTokens: 60, OutputTokens: 12, TotalTokens: 72},
				}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt:           "score this",
			Schema:           schema,
			MaxSchemaRepairs: 1,
		})
		if res.Err != nil {
			t.Fatalf("Query failed after 1-shot repair: %v", res.Err)
		}
		want := map[string]any{"mood": "pos", "ok": true, "amount": float64(50), "count": float64(9)}
		if !reflect.DeepEqual(res.Data, want) {
			t.Fatalf("Data = %#v, want %#v", res.Data, want)
		}
		reqs := adapter.Requests()
		if len(reqs) != 2 {
			t.Fatalf("provider requests = %d, want 2", len(reqs))
		}
		if res.Usage.InputTokens != 90 || res.Usage.OutputTokens != 22 || res.Usage.TotalTokens != 112 {
			t.Fatalf("Usage = %+v, want summed 90/22/112 across both attempts", res.Usage)
		}
		// Repair prompt must include the bad reply and validation error path.
		repairMsg := reqs[1].Messages[len(reqs[1].Messages)-1].Text()
		if !strings.Contains(repairMsg, "/count") && !strings.Contains(repairMsg, "maximum") {
			t.Fatalf("repair prompt missing validation details: %q", repairMsg)
		}
	})

	t.Run("failed repair caps at 1 retry and returns SchemaValidationError with summed usage", func(t *testing.T) {
		t.Parallel()
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"mood":"pos","ok":true,"amount":50,"count":99}`),
					Usage:    llm.Usage{InputTokens: 25, OutputTokens: 5, TotalTokens: 30},
				}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})
		res := caller.Query(context.Background(), singlecall.Request{
			Prompt:           "score",
			Schema:           schema,
			MaxSchemaRepairs: 1,
		})
		if _, ok := errors.AsType[*singlecall.SchemaValidationError](res.Err); !ok {
			t.Fatalf("Err = %v, want *SchemaValidationError", res.Err)
		}
		if len(adapter.Requests()) != 2 {
			t.Fatalf("provider requests = %d, want exactly 2", len(adapter.Requests()))
		}
		if res.Usage.TotalTokens != 60 {
			t.Fatalf("Usage = %+v, want summed TotalTokens=60", res.Usage)
		}
	})

	t.Run("multi-byte oversized replies clip on UTF-8 rune boundaries", func(t *testing.T) {
		t.Parallel()
		// Oversized multi-byte UTF-8 bad reply must clip cleanly on a rune boundary during repair.
		hugeBad := strings.Repeat("é", 10_000) // 20,000 bytes, straddles 16 KiB boundary
		var calls atomic.Int32
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				if calls.Add(1) == 1 {
					return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant(hugeBad)}, nil
				}
				return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant(`{"mood":"pos","ok":true,"amount":1,"count":1}`)}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})
		res := caller.Query(context.Background(), singlecall.Request{Prompt: "utf8", Schema: schema, MaxSchemaRepairs: 1})
		if res.Err != nil {
			t.Fatalf("utf8 repair failed: %v", res.Err)
		}
		reqs := adapter.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		prevAssistant := reqs[1].Messages[len(reqs[1].Messages)-2].Text()
		if !utf8Valid(prevAssistant) {
			t.Fatalf("clipped repair assistant message contains invalid UTF-8")
		}
	})
}

func utf8Valid(s string) bool {
	for _, r := range s {
		if r == '\uFFFD' {
			return false
		}
	}
	return true
}

func TestCallerRepairSharesOneAPIAttemptGroup(t *testing.T) {
	t.Parallel()

	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"score": map[string]any{"type": "integer", "minimum": 0, "maximum": 10},
		},
		"required": []any{"score"},
	}

	logPath := filepath.Join(t.TempDir(), "api.jsonl")
	logger, err := llm.NewAPILogger(logPath)
	if err != nil {
		t.Fatalf("NewAPILogger: %v", err)
	}

	parentGroup := llm.NewAPIAttemptGroup("ag_parent_attempt_group")
	ctx := llm.WithAPIAttemptGroup(context.Background(), parentGroup)

	var calls atomic.Int32
	adapter := &recordingAdapter{
		provider: "openai",
		respond: func(callCtx context.Context, req llm.Request) (llm.Response, error) {
			startedAt := time.Unix(1_700_000_000, 0).UTC()
			n := calls.Add(1)
			resp := llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant(`{"score":7}`),
				Usage:    llm.Usage{InputTokens: 60, OutputTokens: 12, TotalTokens: 72},
			}
			if n == 1 {
				resp.Message = llm.Assistant(`{"score":99}`)
				resp.Usage = llm.Usage{InputTokens: 30, OutputTokens: 10, TotalTokens: 40}
			}
			attempt := llm.BeginAPIAttempt(callCtx, llm.APIAttemptMeta{
				ProviderInstance: "openai",
				RequestModel:     req.Model,
				Method:           http.MethodPost,
				Endpoint:         "https://openai.invalid/v1/responses",
				RequestBody:      []byte(`{"input":"score"}`),
				StartedAt:        startedAt,
			})
			attempt.Complete(llm.APIAttemptResult{
				StatusCode:   http.StatusOK,
				ResponseBody: []byte(resp.Text()),
				Response:     &resp,
				Outcome:      apilog.AttemptSuccess,
				FinishedAt:   startedAt.Add(time.Millisecond),
			})
			return resp, nil
		},
	}
	client := clientWith(adapter)
	client.Use(logger)
	caller := singlecall.New(singlecall.Config{
		Client:  client,
		Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
	})

	res := caller.Query(ctx, singlecall.Request{
		Prompt:           "score",
		Schema:           schema,
		MaxSchemaRepairs: 1,
	})
	if res.Err != nil {
		t.Fatalf("Query failed after repair: %v", res.Err)
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("Close API logger: %v", err)
	}

	f, err := os.Open(logPath)
	if err != nil {
		t.Fatalf("Open API log: %v", err)
	}
	defer f.Close()
	dec := apilog.NewDecoder(f, 4<<20)
	var attempts []apilog.APIAttemptRecord
	var settlements []apilog.APIAttemptGroupSettlement
	for {
		rec, decErr := dec.Next()
		if errors.Is(decErr, io.EOF) {
			break
		}
		if decErr != nil {
			t.Fatalf("decode API log: %v", decErr)
		}
		switch r := rec.(type) {
		case apilog.APIAttemptRecord:
			attempts = append(attempts, r)
		case apilog.APIAttemptGroupSettlement:
			settlements = append(settlements, r)
		}
	}
	if len(attempts) != 2 {
		t.Fatalf("attempt count = %d, want 2 (initial + repair)", len(attempts))
	}
	if len(settlements) != 1 {
		t.Fatalf("settlement count = %d, want 1 shared group settlement", len(settlements))
	}
	if attempts[0].AttemptGroupID == "" || attempts[0].AttemptGroupID != attempts[1].AttemptGroupID {
		t.Fatalf("attempt groups = (%q, %q), want one shared non-empty group across query and repair", attempts[0].AttemptGroupID, attempts[1].AttemptGroupID)
	}
	if attempts[0].AttemptGroupID == parentGroup.ID {
		t.Fatalf("attempt group %q reused the caller's parent group; want a detached group", attempts[0].AttemptGroupID)
	}
	if res.AttemptGroupID != attempts[0].AttemptGroupID {
		t.Fatalf("res.AttemptGroupID = %q, want shared group %q", res.AttemptGroupID, attempts[0].AttemptGroupID)
	}
	if settlements[0].AttemptGroupID != res.AttemptGroupID || settlements[0].FinalAttemptCount != 2 || settlements[0].Outcome != apilog.AttemptSuccess {
		t.Fatalf("settlement = %+v, want group=%q count=2 outcome=%q", settlements[0], res.AttemptGroupID, apilog.AttemptSuccess)
	}
	if res.Usage.TotalTokens != 112 {
		t.Fatalf("Usage = %+v, want summed TotalTokens=112 across both attempts", res.Usage)
	}
}
