package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
)

// TestListSessionsQualifiesModelWithProvider pins that the listing's model
// column keeps the saved provider prefix when the session recorded one, and
// prints the bare model when it did not.
func TestListSessionsQualifiesModelWithProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	metas := []schema.SessionMeta{
		{ID: "02wMz5Txv1C3Hut0M8GCeB", ProfileID: "lunaroute", Model: "glm-5.3", UpdatedAt: time.Unix(10, 0)},
		{ID: "02wMz5Txv2enqVTitaig6F", Model: "bare-model", UpdatedAt: time.Unix(20, 0)},
	}
	for _, m := range metas {
		if err := schema.SaveSessionMeta(dir, m); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
	}

	var out bytes.Buffer
	if err := listSessions(runConfig{stdout: &out}, dir); err != nil {
		t.Fatalf("listSessions: %v", err)
	}

	modelColumn := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		modelColumn[fields[0]] = fields[1]
	}
	if got, want := modelColumn[metas[0].ID], "lunaroute/glm-5.3"; got != want {
		t.Fatalf("model column for a provider-qualified session = %q, want %q", got, want)
	}
	if got, want := modelColumn[metas[1].ID], "bare-model"; got != want {
		t.Fatalf("model column for a legacy session = %q, want %q", got, want)
	}
}
