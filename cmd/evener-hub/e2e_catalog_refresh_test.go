package hub

import (
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm/registry"
)

// TestE2E_HubRefreshesTheCatalogUnlessOffline covers the one thing the rest of
// the suite turns off: a hub as users run it asks for the model catalog, and
// comes up although the request is refused.
func TestE2E_HubRefreshesTheCatalogUnlessOffline(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub")
	}
	upstream, err := url.Parse(registry.UpstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	outside := startOutsideProxy(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	startHubStackWithOptions(t, "", "", bin, hubStackOptions{
		ChildEnv: append(os.Environ(), envvars.EVENEROffline.Assignment("0")),
		Outside:  outside,
	})
	testwait.Until(t, "the hub to ask for the model catalog", func() bool {
		return slices.Contains(outside.asked(), upstream.Host+":443")
	})
}
