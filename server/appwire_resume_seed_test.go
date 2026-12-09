package server

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

// The resume seed for an opted-in ACP root publishes the persisted notes and
// URL carriers so the first read can serve them. It must not publish a
// synthetic conversation start: there is no new turn, and a thread/started
// frame would tell every subscriber the conversation began again. This is a
// negative pin on the seeding shape: the carriers are present and no start
// frame rides beside them.
func TestAppResumeSeedPublishesCarriersWithoutSyntheticStart(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	setAppIdentity(t, srv, "local", "resumed")

	srv.SeedAppResumeState(AppResumeSeed{
		HumanNote: "Resume human note.",
		AgentNote: "Resume agent note.",
		URLs: []appwire.SessionURL{
			{ID: "resume-url", URL: "https://example.invalid/resume"},
		},
	})

	var notes, urls bool
	for _, notification := range srv.AppNotificationsAfter(0, "resumed") {
		switch notification.Notification.Method {
		case appwire.NotifyThreadStarted:
			t.Fatalf("resume seed published %q, want no synthetic conversation start", appwire.NotifyThreadStarted)
		case appwire.NotifyEvenerNotesUpdated:
			notes = true
		case appwire.NotifyEvenerUrlsUpdated:
			urls = true
		}
	}
	if !notes || !urls {
		t.Fatalf("resume seed published notes=%t urls=%t, want both carriers recorded", notes, urls)
	}
}
