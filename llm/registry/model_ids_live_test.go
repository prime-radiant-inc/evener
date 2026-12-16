package registry

import (
	"slices"
	"testing"
)

const additiveModelOverlay = `
[providers.openai.models."overlay-only"]
context_window = 222000
`

const additiveModelConfig = `
[providers.openai.models."user-only"]
context_window = 333000
`

func additiveModelRegistry(t *testing.T) *Registry {
	t.Helper()
	return fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "sk-test"}, additiveModelConfig, WithOverlay(overlayWith(additiveModelOverlay)))
}

func TestModelIDs_LiveHidesBaseCatalogAndKeepsAdditiveRows(t *testing.T) {
	t.Parallel()
	r := additiveModelRegistry(t)
	r.ApplyLive("openai", []Model{{ID: "live-only"}})

	got, err := r.ModelIDs("openai")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"live-only", "overlay-only", "user-only"} {
		if !slices.Contains(got, want) {
			t.Errorf("ModelIDs(openai) = %v, want additive row %q", got, want)
		}
	}
	if slices.Contains(got, "gpt-4o") {
		t.Fatalf("ModelIDs(openai) = %v, base snapshot row gpt-4o must be hidden by a usable live listing", got)
	}
}

func TestModelIDs_EmptyLiveListingFallsBackToBaseCatalog(t *testing.T) {
	t.Parallel()
	r := additiveModelRegistry(t)
	r.ApplyLive("openai", nil)

	got, err := r.ModelIDs("openai")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"gpt-4o", "overlay-only", "user-only"} {
		if !slices.Contains(got, want) {
			t.Errorf("ModelIDs(openai) = %v, want fallback row %q", got, want)
		}
	}
}

func TestModelIDs_AppliesListingVisibility(t *testing.T) {
	t.Parallel()
	noTools := false
	r := cutoverRegistry(t, nil, map[string]Provider{
		"work": {
			Base: "openai", APIKey: "k", InheritModels: new(false),
			Models: map[string]Model{
				"visible":  {},
				"hidden":   {Hidden: true},
				"disabled": {Disabled: new(true)},
			},
		},
		"tools": {
			Base: "openai", APIKey: "k", InheritModels: new(false),
			Models: map[string]Model{"no-tools": {}},
		},
	})
	r.ApplyLive("tools", []Model{{ID: "no-tools", Caps: Caps{Tools: &noTools}}})

	work, err := r.ModelIDs("work")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"visible"}; !slices.Equal(work, want) {
		t.Fatalf("ModelIDs(work) = %v, want %v", work, want)
	}
	all, err := r.AllModelIDs("work")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"disabled", "hidden", "visible"}; !slices.Equal(all, want) {
		t.Fatalf("AllModelIDs(work) = %v, want every candidate id %v", all, want)
	}
	tools, err := r.ModelIDs("tools")
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 0 {
		t.Fatalf("ModelIDs(tools) = %v, want no-tools hidden by the live listing", tools)
	}
}

func TestModelIDs_AuthoritativeRosterHidesUnlistedRows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rows []Model
		want []string
	}{
		{name: "non-empty roster", rows: []Model{{ID: "listed"}}, want: []string{"listed"}},
		{name: "empty roster", rows: nil, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := cutoverRegistry(t, nil, map[string]Provider{
				"work": {Base: "github-copilot", Models: map[string]Model{"unlisted": {}}},
			})
			if !r.LiveListingAuthoritative("work") {
				t.Fatal("fixture precondition: the Copilot account owns its roster")
			}
			r.ApplyLiveListing("work", LiveListing{Rows: tc.rows, Authoritative: true})

			got, err := r.ModelIDs("work")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ModelIDs(work) = %v, want only the authoritative roster ids %v", got, tc.want)
			}
		})
	}
}

func TestModelIDs_NonAuthoritativeListingKeepsBundledRows(t *testing.T) {
	t.Parallel()
	r := cutoverRegistry(t, nil, map[string]Provider{
		"work": {Base: "github-copilot", Models: map[string]Model{"bundled": {}}},
	})
	if !r.LiveListingAuthoritative("work") {
		t.Fatal("fixture precondition: the Copilot account owns its roster")
	}
	r.ApplyLive("work", nil)

	got, err := r.ModelIDs("work")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "bundled") {
		t.Fatalf("ModelIDs(work) = %v, want bundled row kept after a non-authoritative empty listing", got)
	}
}
