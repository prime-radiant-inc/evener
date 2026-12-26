package appprojector

import (
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

func TestProject_NotesUpdatedProjection(t *testing.T) {
	cases := []struct {
		name  string
		human string
		agent string
	}{
		{"populated notes", "h", "a"},
		{"cleared notes", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewAppEventProjector("th1", "local:th1")
			out := p.Project(events.SessionEvent{
				Kind: events.EventNotesUpdated,
				Data: events.NotesUpdatedData{HumanNote: tc.human, AgentNote: tc.agent},
			})
			if len(out) != 1 || out[0].Method != appwire.NotifyEvenerNotesUpdated {
				t.Fatalf("want one evener/notes/updated notification, got %+v", out)
			}
			params, ok := out[0].Params.(appwire.NotesUpdatedParams)
			if !ok || params.ThreadID != "th1" || params.Ref != "local:th1" ||
				params.HumanNote != tc.human || params.AgentNote != tc.agent {
				t.Fatalf("params = %+v, want notes human=%q agent=%q", out[0].Params, tc.human, tc.agent)
			}
		})
	}
}

func TestProject_UrlsUpdatedProjection(t *testing.T) {
	cases := []struct {
		name string
		urls []events.SessionURLData
	}{
		{
			name: "populated urls",
			urls: []events.SessionURLData{
				{ID: "u1", URL: "https://x.test/y", Label: "why", AddedBy: "agent", AddedAt: 42},
			},
		},
		{"empty urls", []events.SessionURLData{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewAppEventProjector("th1", "local:th1")
			out := p.Project(events.SessionEvent{
				Kind: events.EventUrlsUpdated,
				Data: events.UrlsUpdatedData{URLs: tc.urls},
			})
			if len(out) != 1 || out[0].Method != appwire.NotifyEvenerUrlsUpdated {
				t.Fatalf("want one evener/urls/updated notification, got %+v", out)
			}
			params, ok := out[0].Params.(appwire.UrlsUpdatedParams)
			if !ok || params.ThreadID != "th1" || params.Ref != "local:th1" || len(params.URLs) != len(tc.urls) {
				t.Fatalf("params = %+v, want %d url entries", out[0].Params, len(tc.urls))
			}
			for i, want := range tc.urls {
				got := params.URLs[i]
				if got.ID != want.ID || got.URL != want.URL || got.Label != want.Label ||
					got.AddedBy != want.AddedBy || got.AddedAt != want.AddedAt {
					t.Fatalf("url entry = %+v, want %+v", got, want)
				}
			}
		})
	}
}

func TestProject_NotesUpdated(t *testing.T) {
	p := NewAppEventProjector("th1", "local:th1")
	out := p.Project(events.SessionEvent{
		Kind: events.EventNotesUpdated,
		Data: events.NotesUpdatedData{HumanNote: "h", AgentNote: "a"},
	})
	if len(out) != 1 || out[0].Method != appwire.NotifyEvenerNotesUpdated {
		t.Fatalf("want one evener/notes/updated notification, got %+v", out)
	}
	params, ok := out[0].Params.(appwire.NotesUpdatedParams)
	if !ok || params.HumanNote != "h" || params.AgentNote != "a" {
		t.Fatalf("params = %+v", out[0].Params)
	}
}

func TestProject_NotesUpdatedClear(t *testing.T) {
	p := NewAppEventProjector("th1", "local:th1")
	out := p.Project(events.SessionEvent{
		Kind: events.EventNotesUpdated,
		Data: events.NotesUpdatedData{},
	})
	if len(out) != 1 || out[0].Method != appwire.NotifyEvenerNotesUpdated {
		t.Fatalf("want one evener/notes/updated clear notification, got %+v", out)
	}
	params, ok := out[0].Params.(appwire.NotesUpdatedParams)
	if !ok || params.ThreadID != "th1" || params.Ref != "local:th1" || params.HumanNote != "" || params.AgentNote != "" {
		t.Fatalf("params = %+v, want empty notes", out[0].Params)
	}
}

func TestProject_UrlsUpdated(t *testing.T) {
	p := NewAppEventProjector("th1", "local:th1")
	out := p.Project(events.SessionEvent{
		Kind: events.EventUrlsUpdated,
		Data: events.UrlsUpdatedData{URLs: []events.SessionURLData{
			{ID: "u1", URL: "https://x.test/y", Label: "why", AddedBy: "agent", AddedAt: 42},
		}},
	})
	if len(out) != 1 || out[0].Method != appwire.NotifyEvenerUrlsUpdated {
		t.Fatalf("want one evener/urls/updated notification, got %+v", out)
	}
	params, ok := out[0].Params.(appwire.UrlsUpdatedParams)
	if !ok || params.ThreadID != "th1" || params.Ref != "local:th1" || len(params.URLs) != 1 {
		t.Fatalf("params = %+v, want one url entry", out[0].Params)
	}
	got := params.URLs[0]
	if got.ID != "u1" || got.URL != "https://x.test/y" || got.Label != "why" || got.AddedBy != "agent" || got.AddedAt != 42 {
		t.Fatalf("url entry = %+v, want mapped fields", got)
	}
}

func TestProject_UrlsUpdatedEmpty(t *testing.T) {
	p := NewAppEventProjector("th1", "local:th1")
	out := p.Project(events.SessionEvent{
		Kind: events.EventUrlsUpdated,
		Data: events.UrlsUpdatedData{URLs: []events.SessionURLData{}},
	})
	if len(out) != 1 || out[0].Method != appwire.NotifyEvenerUrlsUpdated {
		t.Fatalf("want one evener/urls/updated empty notification, got %+v", out)
	}
	params, ok := out[0].Params.(appwire.UrlsUpdatedParams)
	if !ok || params.ThreadID != "th1" || params.Ref != "local:th1" || len(params.URLs) != 0 {
		t.Fatalf("params = %+v, want empty url list", out[0].Params)
	}
}
