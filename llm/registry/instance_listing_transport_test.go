package registry

import "testing"

const listingConfig = `
[providers.p]
protocol = "openai-chat"
base_url = "https://x/v1"
[providers.pwithrow]
protocol = "openai-chat"
base_url = "https://x/v1"
default_model = "m"
[providers.pwithrow.models.m]
family = "mm"
`

// A provider without a default model (or with a glob one) lists through its
// own shape; the transport seam still merges the protocol's default endpoint
// paths into the raw head transport.
func TestResolveInstanceListingAndTransport(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, listingConfig)

	res, err := r.ResolveInstanceListing("p")
	if err != nil {
		t.Fatal(err)
	}
	if res.Instance != "p" || res.ModelID != "" {
		t.Fatalf("listing fallback shape = %+v", res)
	}

	transport, err := r.ResolveInstanceTransport("p")
	if err != nil {
		t.Fatal(err)
	}
	if transport.Protocol != ProtocolOpenAIChat {
		t.Fatalf("transport protocol = %q, want %q", transport.Protocol, ProtocolOpenAIChat)
	}
	if transport.Transport.Endpoint == "" {
		t.Fatal("the transport seam must merge the protocol's default endpoint paths")
	}

	if _, err := r.ResolveInstanceTransport("no-such"); err == nil {
		t.Fatal("an unknown instance must be refused")
	}

	// A default row the transport can serve is the launch destination; the
	// transport depth returns the model-less shape with the replayed row
	// riding along.
	rowRes, err := r.ResolveInstanceTransport("pwithrow")
	if err != nil {
		t.Fatal(err)
	}
	if rowRes.Model.ID != "m" {
		t.Fatalf("transport seam resolved row %q, want the default row m", rowRes.Model.ID)
	}
}

// A stale default row must not break the listing and the endpoint view:
// the same fallback listingTransport already makes — the provider's own
// transport — carries them, instead of an error. A Codex-based instance
// whose default names a model the transport does not serve is the shape
// that errors today.
func TestResolveInstanceListingFallsBackWhenDefaultUnresolvable(t *testing.T) {
	t.Parallel()
	const config = "[providers.gw]\n" +
		"base = \"openai-codex\"\n" +
		"default_model = \"gpt-not-a-real-codex-model\"\n"
	r := fixtureLoad(t, nil, config)
	listing, err := r.ResolveInstanceListing("gw")
	if err != nil {
		t.Fatalf("the listing broke on a stale default row: %v", err)
	}
	if listing.Protocol == "" || listing.Transport.BaseURL == "" {
		t.Fatalf("listing = %q/%q; want the provider transport's fallback shape", listing.Protocol, listing.Transport.BaseURL)
	}
	transport, err := r.ResolveInstanceTransport("gw")
	if err != nil {
		t.Fatalf("the endpoint view broke on a stale default row: %v", err)
	}
	if transport.Transport.BaseURL != listing.Transport.BaseURL || transport.Protocol != listing.Protocol {
		t.Fatal("the endpoint view's fallback drifted from the listing's")
	}
}
