package server

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestServerAppWireCarriersKeepOnlyTheirOwnFacets pins both directions of the
// shared notes carrier contract: a notes carrier landing after a facetGoal
// sample fences HumanNote/AgentNote only, and a URLs carrier fences SessionURLs
// only. Pre-fix the one shared generation let either carrier drop the other
// facet's sampled newer value until the next push or full sample.
func TestServerAppWireCarriersKeepOnlyTheirOwnFacets(t *testing.T) {
	type expectation struct {
		goal, human, agent string
		urls               []appwire.SessionURL
	}
	oldURLs := []appwire.SessionURL{{ID: "u_old", URL: "https://old.test/", AddedBy: "agent", AddedAt: 1}}
	newURLs := []appwire.SessionURL{{ID: "u_new", URL: "https://new.test/", AddedBy: "agent", AddedAt: 2}}
	carrierURLs := []appwire.SessionURL{{ID: "u_carrier", URL: "https://carrier.test/", AddedBy: "agent", AddedAt: 3}}
	for _, tc := range []struct {
		name             string
		sample           func(*schema.SessionMeta)
		event            events.SessionEvent
		notify           string
		notifyLabel      string
		atCut, installed expectation
	}{
		{
			name: "notes carrier keeps newer sampled URL list",
			sample: func(meta *schema.SessionMeta) {
				meta.Goal = &schema.GoalSnapshot{Objective: "sampled goal", Status: "active", Iterations: 2}
				meta.SessionURLs = []schema.SessionURL{{ID: "u_new", URL: "https://new.test/", AddedBy: "agent", AddedAt: 2}}
			},
			event: events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: "root", Data: events.NotesUpdatedData{
				HumanNote: "carrier human", AgentNote: "carrier agent",
			}},
			notify:      appwire.NotifyEvenerNotesUpdated,
			notifyLabel: "notes update",
			atCut:       expectation{"seed goal", "carrier human", "carrier agent", oldURLs},
			installed:   expectation{"sampled goal", "carrier human", "carrier agent", newURLs},
		},
		{
			name: "URLs carrier keeps newer sampled notes",
			sample: func(meta *schema.SessionMeta) {
				meta.Goal = &schema.GoalSnapshot{Objective: "sampled goal", Status: "active", Iterations: 2}
				meta.HumanNote, meta.AgentNote = "sampled new human", "sampled new agent"
			},
			event: events.SessionEvent{Kind: events.EventUrlsUpdated, SessionID: "root", Data: events.UrlsUpdatedData{
				URLs: []events.SessionURLData{{ID: "u_carrier", URL: "https://carrier.test/", AddedBy: "agent", AddedAt: 3}},
			}},
			notify:      appwire.NotifyEvenerUrlsUpdated,
			notifyLabel: "urls update",
			atCut:       expectation{"seed goal", "seed human", "seed agent", carrierURLs},
			installed:   expectation{"sampled goal", "sampled new human", "sampled new agent", carrierURLs},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIdentifiedTestServer(t, "local", "root")
			src := publishEnvelope(srv, &stubThreadEnvelopeSource{meta: schema.SessionMeta{
				HumanNote:   "seed human",
				AgentNote:   "seed agent",
				Goal:        &schema.GoalSnapshot{Objective: "seed goal", Status: "active", Iterations: 1},
				SessionURLs: []schema.SessionURL{{ID: "u_old", URL: "https://old.test/", AddedBy: "agent", AddedAt: 1}},
			}})
			tc.sample(&src.meta)
			release := parkTurnEndedCheckpoint(t, srv, "root", func(park func()) { src.parkAfterMeta = park })

			BridgeEvent(srv, tc.event, nil)
			notifications := srv.AppNotificationsAfter(0, "root")
			if len(notifications) == 0 || notifications[len(notifications)-1].Notification.Method != tc.notify {
				t.Fatalf("root notifications = %+v, want %s", notifications, tc.notifyLabel)
			}
			assertEnvelopeCarrierQuad(t, readThreadOverWire(t, srv, "local:root"), "notification cut",
				tc.atCut.goal, tc.atCut.human, tc.atCut.agent, tc.atCut.urls)
			release()
			assertEnvelopeCarrierQuad(t, readThreadOverWire(t, srv, "local:root"), "after checkpoint",
				tc.installed.goal, tc.installed.human, tc.installed.agent, tc.installed.urls)
		})
	}
}

// assertEnvelopeCarrierQuad pins every field the notes/urls carriers share the
// goal facet with, so a fix that opens one direction by dropping another field
// cannot pass: Goal, the notes pair, and the URL list are asserted together.
func assertEnvelopeCarrierQuad(t *testing.T, thread appwire.Thread, stage, wantGoal, wantHuman, wantAgent string, wantURLs []appwire.SessionURL) {
	t.Helper()
	if thread.Evener.Goal == nil {
		t.Fatalf("%s goal = nil, want objective %q", stage, wantGoal)
	}
	if got := thread.Evener.Goal.Objective; got != wantGoal {
		t.Fatalf("%s goal objective = %q, want %q", stage, got, wantGoal)
	}
	if thread.Evener.HumanNote != wantHuman || thread.Evener.AgentNote != wantAgent {
		t.Fatalf("%s notes = %q/%q, want %q/%q", stage, thread.Evener.HumanNote, thread.Evener.AgentNote, wantHuman, wantAgent)
	}
	if !reflect.DeepEqual(thread.Evener.SessionURLs, wantURLs) {
		t.Fatalf("%s urls = %+v, want %+v", stage, thread.Evener.SessionURLs, wantURLs)
	}
}

// TestServerAppWireCheckpointCannotOverwriteConcurrentNotesCarrier mirrors
// TestServerAppWireCheckpointCannotOverwriteConcurrentGoalCarrier for the
// shared-notes carriers: a sampled facetGoal checkpoint taken before a
// notes/urls carrier commits must not overwrite the carrier values on assign.
// The sampled Goal still applies (independent carriers); only the stale notes
// fields are dropped.
func TestServerAppWireCheckpointCannotOverwriteConcurrentNotesCarrier(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "root")
	src := publishEnvelope(srv, &stubThreadEnvelopeSource{meta: schema.SessionMeta{
		HumanNote: "old sampled human",
		AgentNote: "old sampled agent",
		Goal:      &schema.GoalSnapshot{Objective: "old sampled goal", Status: "active", Iterations: 1},
	}})

	release := parkTurnEndedCheckpoint(t, srv, "root", func(park func()) { src.parkAfterMeta = park })

	BridgeEvent(srv, events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: "root", Data: events.NotesUpdatedData{
		HumanNote: "new carrier human", AgentNote: "new carrier agent",
	}}, nil)
	BridgeEvent(srv, events.SessionEvent{Kind: events.EventUrlsUpdated, SessionID: "root", Data: events.UrlsUpdatedData{
		URLs: []events.SessionURLData{{ID: "u1", URL: "https://x.test/y", Label: "x", AddedBy: "agent", AddedAt: 7}},
	}}, nil)
	notifications := srv.AppNotificationsAfter(0, "root")
	if len(notifications) == 0 || notifications[len(notifications)-1].Notification.Method != appwire.NotifyEvenerUrlsUpdated {
		t.Fatalf("root notifications = %+v, want urls update", notifications)
	}
	assertNotes := func(stage string) {
		t.Helper()
		thread := readThreadOverWire(t, srv, "local:root")
		if thread.Evener.HumanNote != "new carrier human" || thread.Evener.AgentNote != "new carrier agent" {
			t.Fatalf("%s notes = %q/%q, want direct carrier", stage, thread.Evener.HumanNote, thread.Evener.AgentNote)
		}
		if len(thread.Evener.SessionURLs) != 1 || thread.Evener.SessionURLs[0].ID != "u1" {
			t.Fatalf("%s urls = %+v, want direct carrier", stage, thread.Evener.SessionURLs)
		}
		if thread.Evener.Goal == nil || thread.Evener.Goal.Objective != "old sampled goal" {
			t.Fatalf("%s goal = %+v, want the checkpoint sample (independent carrier)", stage, thread.Evener.Goal)
		}
	}
	assertNotes("notification cut")
	release()
	assertNotes("after checkpoint")
}

// TestServerAppWireCheckpointStillRepairsNotesWithoutConcurrentCarrier is the
// notes half of TestServerAppWireCheckpointStillRepairsTaskAndGoalWithoutConcurrentCarrier:
// with no overlapping carrier, a checkpoint sample still repairs stale notes.
func TestServerAppWireCheckpointStillRepairsNotesWithoutConcurrentCarrier(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "root")
	src := publishEnvelope(srv, &stubThreadEnvelopeSource{})
	srv.RecordAppEvent(events.SessionEvent{Kind: events.EventNotesUpdated, SessionID: "root", Data: events.NotesUpdatedData{
		HumanNote: "stale carrier human", AgentNote: "stale carrier agent",
	}})

	src.meta.HumanNote = "checkpoint repaired human"
	src.meta.AgentNote = "checkpoint repaired agent"
	BridgeEvent(srv, events.SessionEvent{Kind: events.EventTurnEnded, SessionID: "root"}, nil)

	thread := readThreadOverWire(t, srv, "local:root")
	if thread.Evener.HumanNote != "checkpoint repaired human" || thread.Evener.AgentNote != "checkpoint repaired agent" {
		t.Fatalf("repaired notes = %q/%q", thread.Evener.HumanNote, thread.Evener.AgentNote)
	}
}
