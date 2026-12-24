package hub

import (
	"context"
	"net/http"
	"testing"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/e2ecap"
)

// TestHubSpawnedDaemonAcceptsOnlyItsOwnToken launches two real daemons through
// the Hub spawner while the Hub's own environment carries a bearer token. Each
// daemon mints its own token and publishes it only in its rendezvous entry,
// so neither the inherited token nor a sibling daemon's token admits a
// request.
func TestHubSpawnedDaemonAcceptsOnlyItsOwnToken(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs real daemons")
	}
	const inherited = "hub-environment-token"
	t.Setenv(envvars.EVENERHubToken.Name, inherited)

	first := newDaemonRetirementProcessFixture(t)
	second := newDaemonRetirementProcessFixture(t)
	for _, f := range []*daemonRetirementProcessFixture{first, second} {
		if err := f.awaitStartup(); err != nil {
			t.Fatal(err)
		}
		if f.entry.HubToken == "" || f.entry.HubToken == inherited {
			t.Fatalf("daemon %s published token %q, want a freshly minted one", f.sessionID, f.entry.HubToken)
		}
		if _, err := f.daemonStatus(); err != nil {
			t.Fatalf("daemon %s refused its own published token: %v", f.sessionID, err)
		}
	}
	if first.entry.HubToken == second.entry.HubToken {
		t.Fatal("two hub-spawned daemons share one bearer token")
	}
	for _, tc := range []struct {
		name   string
		target *daemonRetirementProcessFixture
		token  string
	}{
		{name: "inherited hub token", target: first, token: inherited},
		{name: "sibling daemon token", target: first, token: second.entry.HubToken},
		{name: "sibling daemon token reversed", target: second, token: first.entry.HubToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := daemonRPCStatus(t, tc.target.entry.Address, tc.token); got != http.StatusUnauthorized {
				t.Fatalf("daemon answered status %d, want %d", got, http.StatusUnauthorized)
			}
		})
	}
}

func daemonRPCStatus(t *testing.T, address, token string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+address+"/rpc", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}
