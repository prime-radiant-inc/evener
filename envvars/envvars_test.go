package envvars

import (
	"os/exec"
	"slices"
	"testing"
)

func TestApplyOverlayReplacesDuplicateParentKeys(t *testing.T) {
	parent := []string{"K=first", "K=last"}
	cmd := exec.Cmd{Env: ApplyOverlay(parent, map[string]string{"K": "new"})}
	if !slices.Contains(cmd.Environ(), "K=new") {
		t.Errorf("child did not receive overlay in %q", cmd.Env)
	}
	if !slices.Equal(parent, []string{"K=first", "K=last"}) {
		t.Errorf("parent environment changed to %q", parent)
	}
}

func TestEVENERScratchDirIsRegisteredInternalVariable(t *testing.T) {
	if EVENERScratchDir.Name != "EVENER_SCRATCH_DIR" {
		t.Fatalf("EVENERScratchDir.Name = %q", EVENERScratchDir.Name)
	}
	if EVENERScratchDir.Visibility != Internal {
		t.Fatalf("EVENERScratchDir.Visibility = %q, want %q", EVENERScratchDir.Visibility, Internal)
	}
	if got, ok := Find(EVENERScratchDir.Name); !ok || got != EVENERScratchDir {
		t.Fatalf("Find(%q) = %+v, %v", EVENERScratchDir.Name, got, ok)
	}
}

func TestGoogleVertexExpressVariablesAreRetired(t *testing.T) {
	if v, ok := Find("GOOGLE_VERTEX_API_KEY"); ok {
		t.Fatalf("GOOGLE_VERTEX_API_KEY must be retired, still found %+v", v)
	}
	if v, ok := Find("GOOGLE_VERTEX_EXPRESS_BASE_URL"); ok {
		t.Fatalf("GOOGLE_VERTEX_EXPRESS_BASE_URL must be retired, still found %+v", v)
	}
}

func TestEnvRegistryMCPOAuthVar(t *testing.T) {
	want := Var{
		Name:       "EVENER_MCP_OAUTH_STORE_ROOT",
		Summary:    EVENERMCPOAuthStoreRoot.Summary,
		Visibility: Internal,
	}
	if got := EVENERMCPOAuthStoreRoot; got.Name != want.Name || got.Visibility != want.Visibility {
		t.Fatalf("EVENERMCPOAuthStoreRoot = %+v, want name %q and internal visibility", got, want.Name)
	}
	got, ok := Find(want.Name)
	if !ok {
		t.Fatalf("Find(%q) not found", want.Name)
	}
	if got != EVENERMCPOAuthStoreRoot {
		t.Fatalf("Find(%q) = %+v, want registered row %+v", want.Name, got, EVENERMCPOAuthStoreRoot)
	}
}

func TestFirstNonEmpty(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   string
	}{
		{nil, ""},
		{[]string{"", ""}, ""},
		{[]string{"", " \t", "x", "y"}, "x"},
	} {
		if got := FirstNonEmpty(tc.values...); got != tc.want {
			t.Errorf("FirstNonEmpty(%q) = %q, want %q", tc.values, got, tc.want)
		}
	}
}
