package codemode

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
)

func TestCatalog_SearchAndDescribeDTS(t *testing.T) {
	t.Parallel()

	entries := []CatalogEntry{
		{
			CanonicalName:  "read_file",
			WireName:       "read_file",
			NormalizedName: "read_file",
			Summary:        "Read a text, image, or PDF file from disk.",
			ReadOnly:       true,
			Parameters: map[string]any{
				"type":     "object",
				"required": []any{"file_path"},
				"properties": map[string]any{
					"file_path": map[string]any{"type": "string", "description": "Path to file"},
					"offset":    map[string]any{"type": "integer"},
					"limit":     map[string]any{"type": "integer"},
				},
			},
		},
		{
			CanonicalName:  "mcp__github__list_pull_requests",
			WireName:       "mcp__github__list_pull_requests",
			NormalizedName: "mcp__github__list_pull_requests",
			Namespace:      "github",
			Summary:        "List GitHub pull requests for a repository.",
			ReadOnly:       true,
			Parameters: map[string]any{
				"type":     "object",
				"required": []any{"owner", "repo"},
				"properties": map[string]any{
					"owner": map[string]any{"type": "string"},
					"repo":  map[string]any{"type": "string"},
					"state": map[string]any{"type": "string", "enum": []any{"open", "closed", "all"}},
					"labels": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
				},
			},
		},
		{
			CanonicalName:  "mcp__slack__post_message",
			WireName:       "mcp__slack__post_message",
			NormalizedName: "mcp__slack__post_message",
			Namespace:      "slack",
			Summary:        "Send a chat message to a Slack channel.",
			ReadOnly:       false,
			Parameters: map[string]any{
				"type":     "object",
				"required": []any{"channel", "text"},
				"properties": map[string]any{
					"channel": map[string]any{"type": "string"},
					"text":    map[string]any{"type": "string"},
				},
			},
		},
	}

	cat := NewCatalog(entries)

	t.Run("list returns sorted entries with ReadOnly derived from registered tool", func(t *testing.T) {
		t.Parallel()
		items := cat.List()
		if len(items) != 3 {
			t.Fatalf("List() len = %d, want 3", len(items))
		}
		if items[0].Name != "mcp__github__list_pull_requests" || !items[0].ReadOnly {
			t.Fatalf("items[0] = %+v, want github tool with readOnly=true", items[0])
		}
		if items[1].Name != "mcp__slack__post_message" || items[1].ReadOnly {
			t.Fatalf("items[1] = %+v, want slack tool with readOnly=false", items[1])
		}
		if items[2].Name != "read_file" || !items[2].ReadOnly {
			t.Fatalf("items[2] = %+v, want read_file with readOnly=true", items[2])
		}
	})

	t.Run("BM25 search ranks relevant tool first and filters by namespace", func(t *testing.T) {
		t.Parallel()
		matches := cat.Search("pull requests repo", 8, "")
		if len(matches) == 0 || matches[0].Name != "mcp__github__list_pull_requests" {
			t.Fatalf("Search('pull requests repo') = %+v, want github PR tool first", matches)
		}
		// Searching by parameter name ranks read_file first.
		paramMatches := cat.Search("file_path offset", 8, "")
		if len(paramMatches) == 0 || paramMatches[0].Name != "read_file" {
			t.Fatalf("Search('file_path offset') = %+v, want read_file first", paramMatches)
		}
		// Namespace filter restricts results.
		nsMatches := cat.Search("message", 8, "github")
		for _, m := range nsMatches {
			if m.Name != "mcp__github__list_pull_requests" {
				t.Fatalf("namespace=github returned non-github match: %+v", m)
			}
		}

		// MCP server namespace "job" must not match built-in job_* tools or let them consume limit slots.
		jobCat := NewCatalog([]CatalogEntry{
			{CanonicalName: "job_list", WireName: "job_list", NormalizedName: "job_list", Summary: "List jobs"},
			{CanonicalName: "job_status", WireName: "job_status", NormalizedName: "job_status", Summary: "Inspect job status"},
			{CanonicalName: "job_stop", WireName: "job_stop", NormalizedName: "job_stop", Summary: "Stop a job"},
			{CanonicalName: "job__submit", WireName: "job__submit", NormalizedName: "job__submit", Namespace: "job", Summary: "Submit MCP job"},
			{CanonicalName: "job__inspect", WireName: "job__inspect", NormalizedName: "job__inspect", Namespace: "job", Summary: "Inspect MCP job"},
		})
		jobNS := jobCat.Search("", 5, "job")
		if len(jobNS) != 2 || jobNS[0].Name != "job__inspect" || jobNS[1].Name != "job__submit" {
			t.Fatalf("Search('', 5, 'job') = %+v, want only MCP server 'job' tools", jobNS)
		}
		if got := jobCat.Search("list", 2, "job"); len(got) != 0 {
			t.Fatalf("Search('list', 2, 'job') = %+v, want no built-in job_list match under namespace 'job'", got)
		}
		// Unfiltered discovery still finds both built-ins and MCP tools.
		unfiltered := jobCat.Search("job", 10, "")
		if len(unfiltered) < 5 {
			t.Fatalf("unfiltered Search('job') returned %d items, want all 5", len(unfiltered))
		}
	})

	t.Run("describe renders deterministic .d.ts and enforces 16 KiB cap", func(t *testing.T) {
		t.Parallel()
		dts1, err := cat.Describe("mcp__github__list_pull_requests")
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		dts2, err := cat.Describe("mcp__github__list_pull_requests")
		if err != nil {
			t.Fatalf("Describe repeat: %v", err)
		}
		if dts1 != dts2 {
			t.Fatalf("Describe not deterministic:\n1: %s\n2: %s", dts1, dts2)
		}
		for _, token := range []string{
			"declare function mcp__github__list_pull_requests(",
			"owner: string",
			"repo: string",
			"state?: \"open\" | \"closed\" | \"all\"",
			"labels?: Array<string>",
			"Promise<any>",
		} {
			if !strings.Contains(dts1, token) {
				t.Fatalf("Describe output missing %q:\n%s", token, dts1)
			}
		}
		if _, err := cat.Describe("does_not_exist"); !errors.Is(err, ErrToolNotFound) {
			t.Fatalf("Describe unknown err = %v, want ErrToolNotFound", err)
		}

		// Huge schema must be strictly capped at <= 16 KiB.
		hugeProps := make(map[string]any, 600)
		for i := range 600 {
			hugeProps[fmt.Sprintf("field_%04d", i)] = map[string]any{
				"type":        "string",
				"description": strings.Repeat("x", 80),
			}
		}
		bigCat := NewCatalog([]CatalogEntry{{
			CanonicalName:  "huge_tool",
			NormalizedName: "huge_tool",
			Summary:        "A tool with a huge schema.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": hugeProps,
			},
		}})
		bigDTS, err := bigCat.Describe("huge_tool")
		if err != nil {
			t.Fatalf("Describe(huge_tool): %v", err)
		}
		if len(bigDTS) > MaxDescribeBytes {
			t.Fatalf("Describe(huge_tool) len = %d, want <= %d", len(bigDTS), MaxDescribeBytes)
		}
	})
}

func TestCatalog_CompactSummariesAndCoreSynonyms(t *testing.T) {
	t.Parallel()

	longSentence := "First sentence with ellipsis ... still part of sentence one. Second sentence should not appear in list or search."
	over120Runes := strings.Repeat("é", 150) + " trailing words"
	cat := NewCatalog([]CatalogEntry{
		{
			CanonicalName:  "shell",
			NormalizedName: "shell",
			Summary:        "Run Bash (pipefail). Large/background runs return a digest + `job_id` and notify on exit; use `background`, not `&`.",
		},
		{
			CanonicalName:  "read_file",
			NormalizedName: "read_file",
			Summary:        longSentence,
		},
		{
			CanonicalName:  "write_file",
			NormalizedName: "write_file",
			Summary:        over120Runes,
		},
		{
			CanonicalName:  "edit_file",
			NormalizedName: "edit_file",
			Summary:        "Edit a file by replacing substrings.",
		},
		{
			CanonicalName:  "grep",
			NormalizedName: "grep",
			Summary:        "Regex content matcher.",
		},
		{
			CanonicalName:  "glob",
			NormalizedName: "glob",
			Summary:        "Path pattern matcher.",
		},
	})

	t.Run("List and Search compact summaries to first sentence and <= 120 UTF-8 runes", func(t *testing.T) {
		t.Parallel()
		for _, item := range cat.List() {
			if n := utf8.RuneCountInString(item.Summary); n > 120 {
				t.Fatalf("List()[%s].Summary has %d runes (>120): %q", item.Name, n, item.Summary)
			}
			if item.Name == "shell" && item.Summary != "Run Bash (pipefail)." {
				t.Fatalf("List()[shell].Summary = %q, want first sentence only", item.Summary)
			}
			if item.Name == "read_file" && strings.Contains(item.Summary, "Second sentence") {
				t.Fatalf("List()[read_file].Summary leaked second sentence: %q", item.Summary)
			}
			if item.Name == "read_file" && !strings.Contains(item.Summary, "still part of sentence one.") {
				t.Fatalf("List()[read_file].Summary split prematurely on ellipsis: %q", item.Summary)
			}
		}
		searchRes := cat.Search("shell", 8, "")
		if len(searchRes) == 0 || searchRes[0].Summary != "Run Bash (pipefail)." {
			t.Fatalf("Search('shell')[0].Summary = %+v, want compacted first sentence", searchRes)
		}
	})

	t.Run("BM25 synonyms map common aliases to core tools", func(t *testing.T) {
		t.Parallel()
		for query, want := range map[string]string{
			"exec":     "shell",
			"bash":     "shell",
			"terminal": "shell",
			"cat":      "read_file",
			"save":     "write_file",
			"replace":  "edit_file",
			"rg":       "grep",
			"ls":       "glob",
		} {
			matches := cat.Search(query, 3, "")
			if len(matches) == 0 || matches[0].Name != want {
				t.Fatalf("Search(%q) = %+v, want %q first", query, matches, want)
			}
		}
	})
}

func TestCodeCatalog_DescribePreservesPropertiesAlongsideComposition(t *testing.T) {
	t.Parallel()
	mgrSend := hubtool.SendDefinition(tool.DefDelegateSendNamed("communicate"), true, false)
	mgrWatch := hubtool.WatchDefinition(tool.DefJobWatchNamed(nil, "communicate"))
	mgrWatchHub := mgrWatch.Parameters["properties"].(map[string]any)["hub"]
	cat := NewCatalog([]CatalogEntry{
		{
			CanonicalName:  "delegate_send",
			WireName:       "delegate_send",
			NormalizedName: "delegate_send",
			Summary:        mgrSend.Description,
			Parameters:     mgrSend.Parameters,
		},
		{
			CanonicalName:  "job_watch",
			WireName:       "job_watch",
			NormalizedName: "job_watch",
			Summary:        "Watch a Manager target",
			Parameters: map[string]any{
				"type":       "object",
				"required":   []string{"hub"},
				"properties": map[string]any{"hub": mgrWatchHub},
			},
		},
	})

	sendDTS, err := cat.Describe("delegate_send")
	if err != nil {
		t.Fatalf("Describe(delegate_send): %v", err)
	}
	for _, want := range []string{"to: string", "input_mode", "client_mutation_id", "expected_instance_id", "message"} {
		if !strings.Contains(sendDTS, want) {
			t.Fatalf("Describe(delegate_send) missing %q:\n%s", want, sendDTS)
		}
	}
	if len(sendDTS) > MaxDescribeBytes {
		t.Fatalf("Describe(delegate_send) exceeded MaxDescribeBytes: %d", len(sendDTS))
	}

	watchDTS, err := cat.Describe("job_watch")
	if err != nil {
		t.Fatalf("Describe(job_watch): %v", err)
	}
	for _, want := range []string{"hub:", "ref: string", "events", "completion"} {
		if !strings.Contains(watchDTS, want) {
			t.Fatalf("Describe(job_watch) missing %q:\n%s", want, watchDTS)
		}
	}
}
