package appwire

import (
	"encoding/json"
	"testing"
)

func TestGitHeadResponseUsesHeadWireField(t *testing.T) {
	got, err := json.Marshal(GitHeadResponse{Head: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"head":"main"}` {
		t.Fatalf("GitHeadResponse JSON = %s, want head field", got)
	}
}
