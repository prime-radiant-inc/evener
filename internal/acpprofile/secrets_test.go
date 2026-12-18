package acpprofile

import (
	"context"
	"maps"
	"slices"
	"testing"
)

func TestSecretsCoverDeclaredEnvAndArgs(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("OFFICE_TOKEN", "tokenvalue123")
	t.Setenv("UNDECLARED_TOKEN", "undeclaredvalue")
	command := installAdapter(t, bin, "office")
	writeRegistry(t, root, "[[harness]]\nid='office'\ncommand='"+command+"'\nargs=['--key','longsecretvalue']\nenv=['OFFICE_TOKEN']\n")
	profile, err := Lookup(root, "office")
	if err != nil {
		t.Fatal(err)
	}

	got := profile.Secrets(profile.NewCommand(context.Background(), root))
	want := map[string]string{"tokenvalue123": "$OFFICE_TOKEN", "--key": "<arg 1>", "longsecretvalue": "<arg 2>"}
	if !maps.Equal(got, want) {
		t.Fatalf("Secrets = %v, want %v", got, want)
	}
	if env := profile.DeclaredEnv(); !slices.Equal(env, []string{"OFFICE_TOKEN"}) {
		t.Fatalf("DeclaredEnv = %v", env)
	}
}
