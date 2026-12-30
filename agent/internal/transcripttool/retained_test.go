package transcripttool

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/retainedoutput"
)

func TestRetainedPageResult(t *testing.T) {
	t.Parallel()
	page := retainedoutput.Page{
		OffsetBytes:   10,
		BytesReturned: 5,
		TotalBytes:    100,
		Encoding:      "utf8",
		Data:          "hello",
		Continuation:  &retainedoutput.Continuation{OffsetBytes: 15},
	}
	env := retainedPageResult("job:abc", 5, "completed", page)
	if env.TranscriptRef != "job:abc" {
		t.Fatalf("ref = %q", env.TranscriptRef)
	}
	if env.Representation != "raw_bytes" {
		t.Fatalf("representation = %q", env.Representation)
	}
	if env.ContentType != "text/plain" {
		t.Fatalf("content_type = %q", env.ContentType)
	}
	if env.Page.Data != "hello" {
		t.Fatalf("data = %q", env.Page.Data)
	}
	if env.RetainedStartByte != 5 {
		t.Fatalf("retainedStart = %d", env.RetainedStartByte)
	}
	if env.JobStatus != "completed" {
		t.Fatalf("jobStatus = %q", env.JobStatus)
	}
	if env.Continuation == nil || env.Continuation.OffsetBytes != 15 {
		t.Fatalf("continuation = %v", env.Continuation)
	}
}

func TestRetainedPageResultNoContinuation(t *testing.T) {
	t.Parallel()
	page := retainedoutput.Page{
		OffsetBytes:   0,
		BytesReturned: 5,
		TotalBytes:    5,
		Encoding:      "utf8",
		Data:          "hello",
	}
	env := retainedPageResult("job:xyz", 0, "", page)
	if env.Continuation != nil {
		t.Fatalf("expected nil continuation")
	}
}

func TestRetainedSearchResultFor(t *testing.T) {
	t.Parallel()
	t.Run("nil before/after get initialized", func(t *testing.T) {
		result := retainedoutput.SearchEnvelope{
			Matches: []retainedoutput.Match{
				{Line: "match1", Before: nil, After: nil},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "match", ContextLines: 2}
		out := retainedSearchResultFor(args, "running", result)
		if out.TranscriptRef != "job:abc" {
			t.Fatalf("ref = %q", out.TranscriptRef)
		}
		if out.JobStatus != "running" {
			t.Fatalf("status = %q", out.JobStatus)
		}
		if len(out.Matches) != 1 {
			t.Fatalf("expected 1 match")
		}
		if out.Matches[0].Before == nil {
			t.Fatalf("expected Before to be initialized to empty slice")
		}
		if out.Matches[0].After == nil {
			t.Fatalf("expected After to be initialized to empty slice")
		}
	})
	t.Run("with before/after preserved", func(t *testing.T) {
		result := retainedoutput.SearchEnvelope{
			Matches: []retainedoutput.Match{
				{Line: "match1", Before: []string{"ctx1"}, After: []string{"ctx2"}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "match"}
		out := retainedSearchResultFor(args, "", result)
		if len(out.Matches[0].Before) != 1 || out.Matches[0].Before[0] != "ctx1" {
			t.Fatalf("Before not preserved: %v", out.Matches[0].Before)
		}
		if len(out.Matches[0].After) != 1 || out.Matches[0].After[0] != "ctx2" {
			t.Fatalf("After not preserved: %v", out.Matches[0].After)
		}
	})
}

func TestBoundedRetainedSearchResult(t *testing.T) {
	t.Parallel()
	t.Run("within limit", func(t *testing.T) {
		result := retainedoutput.SearchEnvelope{
			Matches: []retainedoutput.Match{
				{Line: "small match", Before: []string{}, After: []string{}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: "small"}
		out, err := boundedRetainedSearchResult(args, "completed", result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.TranscriptRef != "job:abc" {
			t.Fatalf("ref = %q", out.TranscriptRef)
		}
	})
	t.Run("over limit", func(t *testing.T) {
		huge := strings.Repeat("x", MaxChars+1)
		result := retainedoutput.SearchEnvelope{
			Matches: []retainedoutput.Match{
				{Line: huge, Before: []string{}, After: []string{}},
			},
		}
		args := retainedReadArgs{Ref: "job:abc", OutputMatch: huge}
		_, err := boundedRetainedSearchResult(args, "", result)
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: output_match") {
			t.Fatalf("expected too-large error, got %v", err)
		}
	})
}

func TestRetainedReadOperationValues(t *testing.T) {
	t.Parallel()
	if retainedReadDefault != 0 {
		t.Fatalf("retainedReadDefault = %d, want 0", retainedReadDefault)
	}
	if retainedReadPage == retainedReadDefault {
		t.Fatalf("retainedReadPage should differ from default")
	}
	if retainedReadSearch == retainedReadDefault || retainedReadSearch == retainedReadPage {
		t.Fatalf("retainedReadSearch should differ from default and page")
	}
}

func TestRetainedReadArgs(t *testing.T) {
	t.Parallel()
	args := retainedReadArgs{
		Ref:          "job:abc",
		OffsetSet:    true,
		OffsetBytes:  100,
		OutputMatch:  "ERROR",
		ContextLines: 3,
	}
	if args.Ref != "job:abc" {
		t.Fatalf("ref = %q", args.Ref)
	}
}

func TestRetainedPageBodyJSON(t *testing.T) {
	t.Parallel()
	body := retainedPageBody{
		OffsetBytes:   10,
		BytesReturned: 50,
		TotalBytes:    100,
		Encoding:      "utf8",
		Data:          "page data",
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "offset_bytes") {
		t.Fatalf("expected offset_bytes in json")
	}
}

func TestRetainedPageEnvelopeJSON(t *testing.T) {
	t.Parallel()
	env := retainedPageEnvelope{
		TranscriptRef:     "job:abc",
		Representation:    "raw_bytes",
		ContentType:       "text/plain",
		Page:              retainedPageBody{Data: "x"},
		RetainedStartByte: 5,
		JobStatus:         "completed",
		Continuation:      &retainedoutput.Continuation{OffsetBytes: 10},
	}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, want := range []string{"transcript_ref", "representation", "content_type", "page", "retained_start_bytes", "job_status", "continuation"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in json: %s", want, s)
		}
	}
}

func TestRetainedSearchResultJSON(t *testing.T) {
	t.Parallel()
	result := retainedSearchResult{
		TranscriptRef:      "job:abc",
		OutputMatch:        "ERR",
		ContextLines:       2,
		OffsetBytes:        10,
		RetainedStartBytes: 0,
		TotalBytes:         100,
		JobStatus:          "running",
		SearchComplete:     true,
		Matches:            []retainedoutput.Match{{Line: "ERR here", Before: []string{}, After: []string{}}},
		Continuation:       &retainedoutput.Continuation{OffsetBytes: 50},
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, want := range []string{"transcript_ref", "output_match", "context_lines", "offset_bytes", "retained_start_bytes", "total_bytes", "job_status", "search_complete", "matches", "continuation"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in json: %s", want, s)
		}
	}
}
