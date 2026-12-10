package schedule

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validBody = `
cron = "0 9 * * *"
timezone = "UTC"
model = "model"
cwd = "/tmp"
prompt = "run"
`

func writeTOML(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestLoadDefinitionDefaults(t *testing.T) {
	dir := t.TempDir()
	path := writeTOML(t, dir, "job.toml", validBody)
	def, err := LoadDefinition(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if def.ID != "job" || def.Name != "job" {
		t.Fatalf("id/name = %q/%q", def.ID, def.Name)
	}
	if !def.Enabled || def.Session != DefaultSession {
		t.Fatalf("enabled/session = %v/%q", def.Enabled, def.Session)
	}
	if def.Grace != DefaultGrace || def.MaxRun != DefaultMaxRun || def.KeepRuns != DefaultKeepRuns {
		t.Fatalf("defaults = %v/%v/%d", def.Grace, def.MaxRun, def.KeepRuns)
	}
	if def.CreatedBy != DefaultCreatedBy {
		t.Fatalf("created_by = %q", def.CreatedBy)
	}
}

func TestLoadDefinitionOverrides(t *testing.T) {
	dir := t.TempDir()
	body := validBody + `
name = "Morning"
enabled = false
session = "fresh"
effort = "high"
sandbox = "read-only"
grace = "90m"
max_run = "2h"
keep_runs = 4
created_by = "user"
created_at = "2026-01-01T09:00:00Z"
`
	def, err := LoadDefinition(writeTOML(t, dir, "job.toml", body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if def.Name != "Morning" || def.Enabled || def.Session != SessionFresh || def.Effort != "high" {
		t.Fatalf("definition = %+v", def)
	}
	if def.Sandbox != SandboxReadOnly || def.Grace != 90*time.Minute || def.MaxRun != 2*time.Hour {
		t.Fatalf("definition = %+v", def)
	}
	if def.KeepRuns != 4 || def.CreatedBy != "user" || !def.CreatedAt.Equal(time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("definition = %+v", def)
	}
}

func TestLoadDefinitionExplicitSessionRef(t *testing.T) {
	dir := t.TempDir()
	body := `
cron = "0 9 * * *"
timezone = "UTC"
session = "local:target"
prompt = "run"
`
	def, err := LoadDefinition(writeTOML(t, dir, "job.toml", body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if def.Session != "local:target" || def.Model != "" || def.CWD != "" {
		t.Fatalf("definition = %+v", def)
	}
}

func TestLoadDefinitionRejections(t *testing.T) {
	cases := map[string]string{
		"unknown key":      validBody + "\nbogus = 1\n",
		"id mismatch":      validBody + "\nid = \"other\"\n",
		"bad cron":         strings.Replace(validBody, `"0 9 * * *"`, `"not a cron"`, 1),
		"missing timezone": strings.Replace(validBody, "timezone = \"UTC\"", "", 1),
		"local timezone":   strings.Replace(validBody, `"UTC"`, `"Local"`, 1),
		"missing model":    strings.Replace(validBody, "model = \"model\"", "", 1),
		"missing cwd":      strings.Replace(validBody, "cwd = \"/tmp\"", "", 1),
		"relative cwd":     strings.Replace(validBody, "\"/tmp\"", "\"tmp\"", 1),
		"empty prompt":     strings.Replace(validBody, `"run"`, `""`, 1),
		"bad sandbox":      validBody + "\nsandbox = \"everything\"\n",
		"short grace":      validBody + "\ngrace = \"1s\"\n",
		"short max_run":    validBody + "\nmax_run = \"1s\"\n",
		"zero keep_runs":   validBody + "\nkeep_runs = 0\n",
		"bad created_by":   validBody + "\ncreated_by = \"robot\"\n",
		"bad created_at":   validBody + "\ncreated_at = \"yesterday\"\n",
		"bad duration":     validBody + "\ngrace = \"soon\"\n",
		"ref with sandbox": "cron = \"0 9 * * *\"\ntimezone = \"UTC\"\nsession = \"local:target\"\nprompt = \"run\"\nsandbox = \"off\"\n",
	}
	dir := t.TempDir()
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadDefinition(writeTOML(t, dir, "job.toml", body))
			if !errors.Is(err, ErrValidation) {
				t.Fatalf("err = %v, want ErrValidation", err)
			}
		})
	}
}

func TestLoadDirReportsInvalidSiblings(t *testing.T) {
	dir := t.TempDir()
	writeTOML(t, dir, "b.toml", validBody)
	writeTOML(t, dir, "a.toml", validBody)
	bad := writeTOML(t, dir, "c.toml", "not = [")
	defs, fileErrs := LoadDir(dir)
	if len(defs) != 2 || defs[0].ID != "a" || defs[1].ID != "b" {
		t.Fatalf("defs = %+v", defs)
	}
	if len(fileErrs) != 1 || fileErrs[0].Path != bad || !errors.Is(fileErrs[0], ErrValidation) {
		t.Fatalf("fileErrs = %+v", fileErrs)
	}
	if defs, errs := LoadDir(filepath.Join(dir, "absent")); defs != nil || errs != nil {
		t.Fatalf("missing dir = %+v %+v", defs, errs)
	}
}

func TestValidateRejectsBadIDs(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"Upper", "has space", "..bad"} {
		if _, err := LoadDefinition(writeTOML(t, dir, id+".toml", validBody)); !errors.Is(err, ErrValidation) {
			t.Fatalf("id %q err = %v", id, err)
		}
	}
}
