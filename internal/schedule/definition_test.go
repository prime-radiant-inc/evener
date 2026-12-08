package schedule

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTOML(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

const minimalValidTOML = `
cron = "30 8 * * MON-FRI"
timezone = "America/Los_Angeles"
model = "anthropic/claude-sonnet-4.5"
cwd = "/home/jesse/git/repo"
prompt = "Review pull requests opened since the last run."
`

func TestLoadDefinition_UnknownKeyRejected(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	goodPath := writeTOML(t, dir, "good.toml", minimalValidTOML)
	if _, err := LoadDefinition(goodPath); err != nil {
		t.Fatalf("baseline LoadDefinition failed: %v", err)
	}

	unknownTop := writeTOML(t, dir, "unknown-top.toml", minimalValidTOML+"\nrogue_key = \"boom\"\n")
	if _, err := LoadDefinition(unknownTop); err == nil {
		t.Fatal("LoadDefinition accepted unknown top-level key, want error")
	}

	unknownTable := writeTOML(t, dir, "unknown-table.toml", minimalValidTOML+"\n[extra]\nfoo = 1\n")
	if _, err := LoadDefinition(unknownTable); err == nil {
		t.Fatal("LoadDefinition accepted unknown table, want error")
	}
}

func TestLoadDefinition_DefaultsApplied(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := writeTOML(t, dir, "morning.toml", minimalValidTOML)

	got, err := LoadDefinition(path)
	if err != nil {
		t.Fatalf("LoadDefinition unexpected error: %v", err)
	}

	if got.ID != "morning" {
		t.Errorf("ID = %q, want %q", got.ID, "morning")
	}
	if got.Name != "morning" {
		t.Errorf("Name = %q, want %q", got.Name, "morning")
	}
	if !got.Enabled {
		t.Error("Enabled = false, want true")
	}
	if got.Session != "sticky" {
		t.Errorf("Session = %q, want %q", got.Session, "sticky")
	}
	if got.Grace != 6*time.Hour {
		t.Errorf("Grace = %v, want %v", got.Grace, 6*time.Hour)
	}
	if got.MaxRun != 45*time.Minute {
		t.Errorf("MaxRun = %v, want %v", got.MaxRun, 45*time.Minute)
	}
	if got.KeepRuns != 20 {
		t.Errorf("KeepRuns = %d, want 20", got.KeepRuns)
	}
	if got.CreatedBy != "file" {
		t.Errorf("CreatedBy = %q, want %q", got.CreatedBy, "file")
	}
	if !got.CreatedAt.IsZero() {
		t.Errorf("CreatedAt = %v, want zero time", got.CreatedAt)
	}

	fullTOML := `
id = "full-job"
name = "Full Job"
enabled = false
cron = "@daily"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
effort = "high"
cwd = "/srv/work"
prompt = "Run daily checks."
sandbox = "read-only"
grace = "2h"
max_run = "15m"
keep_runs = 5
declaration_key = "daily-checks"
created_by = "model:local:01J8Z4K7Q2"
created_at = "2026-12-07T16:04:00Z"
`
	fullPath := writeTOML(t, dir, "full-job.toml", fullTOML)
	full, err := LoadDefinition(fullPath)
	if err != nil {
		t.Fatalf("LoadDefinition full unexpected error: %v", err)
	}
	wantCreatedAt := time.Date(2026, time.December, 7, 16, 4, 0, 0, time.UTC)
	if full.ID != "full-job" || full.Name != "Full Job" || full.Enabled ||
		full.Cron != "@daily" || full.Timezone != "UTC" || full.Session != "fresh" ||
		full.Model != "anthropic/claude-sonnet-4.5" || full.Effort != "high" ||
		full.CWD != "/srv/work" || full.Prompt != "Run daily checks." ||
		full.Sandbox != "read-only" || full.Grace != 2*time.Hour ||
		full.MaxRun != 15*time.Minute || full.KeepRuns != 5 ||
		full.DeclarationKey != "daily-checks" || full.CreatedBy != "model:local:01J8Z4K7Q2" ||
		!full.CreatedAt.Equal(wantCreatedAt) {
		t.Fatalf("LoadDefinition full = %+v, unexpected field value", full)
	}
}

func TestLoadDefinition_SessionModes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		session string
		wantErr bool
	}{
		{name: "sticky", session: "sticky"},
		{name: "fresh", session: "fresh"},
		{name: "explicit_local_ref", session: "local:01J8Z4K7Q2"},
		{name: "explicit_remote_ref", session: "mac-studio:01J8Z4K7Q2"},
		{name: "nonsense", session: "nonsense", wantErr: true},
		{name: "empty_explicit", session: "", wantErr: true},
		{name: "missing_thread", session: "local:", wantErr: true},
		{name: "missing_source", session: ":01J8Z4K7Q2", wantErr: true},
		{name: "path_traversal", session: "local:../escape", wantErr: true},
		{name: "extra_colon", session: "local:a:b", wantErr: true},
	}

	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := minimalValidTOML + "\nsession = \"" + tc.session + "\"\n"
			path := writeTOML(t, dir, tc.name+".toml", body)
			got, err := LoadDefinition(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("session %q accepted, want error", tc.session)
				}
				return
			}
			if err != nil {
				t.Fatalf("session %q unexpected error: %v", tc.session, err)
			}
			if got.Session != tc.session {
				t.Errorf("Session = %q, want %q", got.Session, tc.session)
			}
		})
	}
}

func TestPatchEnabledTOML_UnterminatedMultilineRootEnabledReplacesInPlace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "basic_multiline",
			in:   "enabled = \"\"\"true\ncron = \"@daily\"\n",
			want: "enabled = false\ncron = \"@daily\"\n",
		},
		{
			name: "literal_multiline",
			in:   "enabled = '''true\ncron = \"@daily\"\n",
			want: "enabled = false\ncron = \"@daily\"\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTOML(t, dir, tc.name+".toml", tc.in)
			if got := ReadRootEnabled(path); got != nil {
				t.Fatalf("ReadRootEnabled(%q) = %v, want nil", tc.in, *got)
			}
			out, changed, err := patchEnabledTOML([]byte(tc.in), false)
			if err != nil || !changed || string(out) != tc.want {
				t.Fatalf("patchEnabledTOML(%q, false) = (%q, %v, %v), want (%q, true, nil)", tc.in, out, changed, err, tc.want)
			}
		})
	}

	// Control: unterminated multiline on a NON-enabled key still stops scanning
	// before the body and inserts enabled = false before the broken line.
	nonEnabled := "prompt = \"\"\"hello\nenabled = true\n"
	nonPath := writeTOML(t, dir, "other.toml", nonEnabled)
	if got := ReadRootEnabled(nonPath); got != nil {
		t.Fatalf("ReadRootEnabled(non-enabled unterminated multiline) = %v, want nil", *got)
	}
	out, changed, err := patchEnabledTOML([]byte(nonEnabled), false)
	wantNon := "enabled = false\nprompt = \"\"\"hello\nenabled = true\n"
	if err != nil || !changed || string(out) != wantNon {
		t.Fatalf("patchEnabledTOML(non-enabled multiline, false) = (%q, %v, %v), want (%q, true, nil)", out, changed, err, wantNon)
	}
}

func TestLoadDefinition_ModelCwdRequiredUnlessExplicitRef(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name: "sticky_missing_model",
			body: `
cron = "@daily"
timezone = "UTC"
session = "sticky"
cwd = "/home/jesse/git/repo"
prompt = "Hello"
`,
			wantErr: true,
		},
		{
			name: "sticky_missing_cwd",
			body: `
cron = "@daily"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
prompt = "Hello"
`,
			wantErr: true,
		},
		{
			name: "sticky_relative_cwd",
			body: `
cron = "@daily"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "relative/repo"
prompt = "Hello"
`,
			wantErr: true,
		},
		{
			name: "fresh_missing_model",
			body: `
cron = "@daily"
timezone = "UTC"
session = "fresh"
cwd = "/home/jesse/git/repo"
prompt = "Hello"
`,
			wantErr: true,
		},
		{
			name: "fresh_missing_cwd",
			body: `
cron = "@daily"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
prompt = "Hello"
`,
			wantErr: true,
		},
		{
			name: "explicit_ref_omits_model_and_cwd",
			body: `
cron = "@daily"
timezone = "UTC"
session = "local:01J8Z4K7Q2"
prompt = "Hello"
`,
			wantErr: false,
		},
		{
			name: "explicit_ref_with_relative_cwd_rejected",
			body: `
cron = "@daily"
timezone = "UTC"
session = "local:01J8Z4K7Q2"
cwd = "relative/repo"
prompt = "Hello"
`,
			wantErr: true,
		},
	}

	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := writeTOML(t, dir, tc.name+".toml", tc.body)
			_, err := LoadDefinition(path)
			if tc.wantErr && err == nil {
				t.Fatal("LoadDefinition succeeded, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("LoadDefinition unexpected error: %v", err)
			}
		})
	}
}

func TestLoadDefinition_SandboxValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name: "sticky_sandbox_off",
			body: minimalValidTOML + "\nsandbox = \"off\"\n",
		},
		{
			name: "sticky_sandbox_read_only",
			body: minimalValidTOML + "\nsandbox = \"read-only\"\n",
		},
		{
			name:    "sticky_sandbox_invalid",
			body:    minimalValidTOML + "\nsandbox = \"workspace-write\"\n",
			wantErr: true,
		},
		{
			name: "explicit_ref_without_sandbox",
			body: `
cron = "@daily"
timezone = "UTC"
session = "local:01J8Z4K7Q2"
prompt = "Hello"
`,
		},
		{
			name: "explicit_ref_refuses_sandbox_read_only",
			body: `
cron = "@daily"
timezone = "UTC"
session = "local:01J8Z4K7Q2"
prompt = "Hello"
sandbox = "read-only"
`,
			wantErr: true,
		},
		{
			name: "explicit_ref_refuses_sandbox_off",
			body: `
cron = "@daily"
timezone = "UTC"
session = "local:01J8Z4K7Q2"
prompt = "Hello"
sandbox = "off"
`,
			wantErr: true,
		},
	}

	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := writeTOML(t, dir, tc.name+".toml", tc.body)
			_, err := LoadDefinition(path)
			if tc.wantErr && err == nil {
				t.Fatal("LoadDefinition succeeded, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("LoadDefinition unexpected error: %v", err)
			}
		})
	}
}

func TestLoadDefinition_CronAndTimezoneValidated(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		cron     string
		timezone string
		wantErr  bool
	}{
		{name: "valid_iana", cron: "30 8 * * MON-FRI", timezone: "America/New_York"},
		{name: "valid_utc", cron: "@hourly", timezone: "UTC"},
		{name: "valid_lord_howe", cron: "0 2 * * *", timezone: "Australia/Lord_Howe"},
		{name: "tz_local_rejected", cron: "@daily", timezone: "Local", wantErr: true},
		{name: "tz_local_lower_rejected", cron: "@daily", timezone: "local", wantErr: true},
		{name: "tz_empty_rejected", cron: "@daily", timezone: "", wantErr: true},
		{name: "tz_unknown_rejected", cron: "@daily", timezone: "Mars/Olympus_Mons", wantErr: true},
		{name: "cron_empty_rejected", cron: "", timezone: "UTC", wantErr: true},
		{name: "cron_seconds_rejected", cron: "0 0 8 * * *", timezone: "UTC", wantErr: true},
		{name: "cron_L_rejected", cron: "0 0 L * *", timezone: "UTC", wantErr: true},
		{name: "cron_question_rejected", cron: "0 0 ? * MON", timezone: "UTC", wantErr: true},
	}

	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := `
cron = "` + tc.cron + `"
timezone = "` + tc.timezone + `"
model = "anthropic/claude-sonnet-4.5"
cwd = "/home/jesse/git/repo"
prompt = "Hello"
`
			path := writeTOML(t, dir, tc.name+".toml", body)
			_, err := LoadDefinition(path)
			if tc.wantErr && err == nil {
				t.Fatalf("cron=%q tz=%q accepted, want error", tc.cron, tc.timezone)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("cron=%q tz=%q unexpected error: %v", tc.cron, tc.timezone, err)
			}
		})
	}
}

func TestLoadDefinition_FieldValidation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// ID must match filename stem when present.
	mismatch := writeTOML(t, dir, "stem.toml", minimalValidTOML+"\nid = \"other\"\n")
	if _, err := LoadDefinition(mismatch); err == nil {
		t.Fatal("mismatched id accepted, want error")
	}
	emptyID := writeTOML(t, dir, "emptyid.toml", minimalValidTOML+"\nid = \"\"\n")
	if _, err := LoadDefinition(emptyID); err == nil {
		t.Fatal("explicit empty id accepted, want error")
	}

	// Job ID grammar: [a-z0-9][a-z0-9._-]{0,63} with no "..".
	idCases := []struct {
		stem    string
		wantErr bool
	}{
		{stem: "a"},
		{stem: "sch_01j8z4k7q2.v1-a"},
		{stem: strings.Repeat("a", 64)},
		{stem: strings.Repeat("a", 65), wantErr: true},
		{stem: "UpperCase", wantErr: true},
		{stem: "-leading-dash", wantErr: true},
		{stem: ".leading-dot", wantErr: true},
		{stem: "has..dots", wantErr: true},
		{stem: "has space", wantErr: true},
	}
	for _, tc := range idCases {
		t.Run("id/"+tc.stem, func(t *testing.T) {
			t.Parallel()
			p := writeTOML(t, dir, tc.stem+".toml", minimalValidTOML)
			_, err := LoadDefinition(p)
			if tc.wantErr && err == nil {
				t.Fatalf("id %q accepted, want error", tc.stem)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("id %q unexpected error: %v", tc.stem, err)
			}
		})
	}

	// Prompt, durations, keep_runs, created_by, created_at.
	fieldCases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name: "prompt_empty",
			body: `
cron = "@daily"
timezone = "UTC"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/work"
prompt = "   "
`,
			wantErr: true,
		},
		{name: "grace_at_floor", body: minimalValidTOML + "\ngrace = \"1m\"\n"},
		{name: "grace_below_floor", body: minimalValidTOML + "\ngrace = \"59s\"\n", wantErr: true},
		{name: "grace_negative", body: minimalValidTOML + "\ngrace = \"-5m\"\n", wantErr: true},
		{name: "grace_bare_integer", body: minimalValidTOML + "\ngrace = 60\n", wantErr: true},
		{name: "grace_invalid_syntax", body: minimalValidTOML + "\ngrace = \"forever\"\n", wantErr: true},
		{name: "max_run_at_floor", body: minimalValidTOML + "\nmax_run = \"1m\"\n"},
		{name: "max_run_below_floor", body: minimalValidTOML + "\nmax_run = \"30s\"\n", wantErr: true},
		{name: "max_run_bare_integer", body: minimalValidTOML + "\nmax_run = 60\n", wantErr: true},
		{name: "keep_runs_min", body: minimalValidTOML + "\nkeep_runs = 1\n"},
		{name: "keep_runs_zero", body: minimalValidTOML + "\nkeep_runs = 0\n", wantErr: true},
		{name: "keep_runs_negative", body: minimalValidTOML + "\nkeep_runs = -1\n", wantErr: true},
		{name: "created_by_user", body: minimalValidTOML + "\ncreated_by = \"user\"\n"},
		{name: "created_by_file", body: minimalValidTOML + "\ncreated_by = \"file\"\n"},
		{name: "created_by_model_ref", body: minimalValidTOML + "\ncreated_by = \"model:local:01J8Z4K7Q2\"\n"},
		{name: "created_by_model_bad_ref", body: minimalValidTOML + "\ncreated_by = \"model:notaref\"\n", wantErr: true},
		{name: "created_by_unknown", body: minimalValidTOML + "\ncreated_by = \"robot\"\n", wantErr: true},
		{name: "created_at_rfc3339", body: minimalValidTOML + "\ncreated_at = \"2026-12-07T16:04:00-08:00\"\n"},
		{name: "created_at_not_rfc3339", body: minimalValidTOML + "\ncreated_at = \"2026-12-07\"\n", wantErr: true},
	}
	for _, tc := range fieldCases {
		t.Run("field/"+tc.name, func(t *testing.T) {
			t.Parallel()
			p := writeTOML(t, dir, "f-"+tc.name+".toml", tc.body)
			_, err := LoadDefinition(p)
			if tc.wantErr && err == nil {
				t.Fatalf("%s accepted, want error", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("%s unexpected error: %v", tc.name, err)
			}
		})
	}

	// Pure validate(d) works directly without file I/O (shared with service layer).
	validDef := Definition{
		ID:        "direct-job",
		Name:      "Direct",
		Enabled:   true,
		Cron:      "@daily",
		Timezone:  "UTC",
		Session:   "sticky",
		Model:     "anthropic/claude-sonnet-4.5",
		CWD:       "/srv/work",
		Prompt:    "Check status.",
		Grace:     6 * time.Hour,
		MaxRun:    45 * time.Minute,
		KeepRuns:  20,
		CreatedBy: "user",
	}
	if err := validate(validDef); err != nil {
		t.Fatalf("validate(validDef) unexpected error: %v", err)
	}
	badDef := validDef
	badDef.Timezone = "Local"
	if err := validate(badDef); err == nil {
		t.Fatal("validate(badDef) accepted Local timezone, want error")
	}
}

func TestLoadDir_IsolatesBadFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTOML(t, dir, "alpha.toml", minimalValidTOML)
	corruptPath := writeTOML(t, dir, "broken.toml", "cron = [unterminated\n")
	invalidPath := writeTOML(t, dir, "invalid.toml", minimalValidTOML+"\nkeep_runs = 0\n")
	writeTOML(t, dir, "state.json", `{"version":1,"jobs":{}}`)
	if err := os.Mkdir(filepath.Join(dir, "nested.toml"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	defs, errs := LoadDir(dir)
	if len(defs) != 1 || defs[0].ID != "alpha" {
		t.Fatalf("defs = %+v, want only alpha", defs)
	}
	if len(errs) != 2 {
		t.Fatalf("len(errs) = %d (%+v), want 2", len(errs), errs)
	}
	if errs[0].Path != corruptPath || errs[0].Err == nil {
		t.Errorf("errs[0] = %+v, want Path=%q with non-nil Err", errs[0], corruptPath)
	}
	if errs[1].Path != invalidPath || errs[1].Err == nil {
		t.Errorf("errs[1] = %+v, want Path=%q with non-nil Err", errs[1], invalidPath)
	}

	// Non-existent directory returns empty slices cleanly.
	missingDefs, missingErrs := LoadDir(filepath.Join(dir, "does-not-exist"))
	if len(missingDefs) != 0 || len(missingErrs) != 0 {
		t.Fatalf("LoadDir(missing) = (%+v, %+v), want empty", missingDefs, missingErrs)
	}
}

func TestLoadDir_DeclarationKeyUnique(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTOML(t, dir, "01-first.toml", minimalValidTOML+"\ndeclaration_key = \"pr-review\"\n")
	laterPath := writeTOML(t, dir, "02-second.toml", minimalValidTOML+"\ndeclaration_key = \"pr-review\"\n")
	// Files without declaration_key never collide with each other.
	writeTOML(t, dir, "03-nokey-a.toml", minimalValidTOML)
	writeTOML(t, dir, "04-nokey-b.toml", minimalValidTOML)

	defs, errs := LoadDir(dir)
	if len(defs) != 3 {
		t.Fatalf("len(defs) = %d (%+v), want 3", len(defs), defs)
	}
	wantIDs := []string{"01-first", "03-nokey-a", "04-nokey-b"}
	for i, want := range wantIDs {
		if defs[i].ID != want {
			t.Errorf("defs[%d].ID = %q, want %q", i, defs[i].ID, want)
		}
	}
	if len(errs) != 1 || errs[0].Path != laterPath || errs[0].Err == nil {
		t.Fatalf("errs = %+v, want 1 error on %q", errs, laterPath)
	}
	if !errors.Is(errs[0].Err, ErrDuplicateDeclarationKey) {
		t.Fatalf("errs[0].Err = %v, want errors.Is(_, ErrDuplicateDeclarationKey)", errs[0].Err)
	}
}

func TestLoadDir_FileErrorReportsRootEnabled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	badCronDisabled := writeTOML(t, dir, "01-bad-cron-disabled.toml", `
enabled = false
cron = "99 * * * *"
timezone = "UTC"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "broken"
`)
	badSyntaxDisabled := writeTOML(t, dir, "02-bad-syntax-disabled.toml", `
cron = [unterminated
enabled = false # inline comment
timezone = "UTC"
`)
	badCronEnabled := writeTOML(t, dir, "03-bad-cron-enabled.toml", `
enabled = true
cron = "99 * * * *"
timezone = "UTC"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "broken"
`)
	badOmittedWithDecoys := writeTOML(t, dir, "04-omitted-with-decoys.toml", `
cron = "99 * * * *"
prompt = """
enabled = false
"""
[extra]
enabled = false
`)
	unterminatedBasic := writeTOML(t, dir, "05-unterminated-basic.toml", "cron = \"0 8 * * *\"\nprompt = \"\"\"\nenabled = false\n")
	unterminatedLiteral := writeTOML(t, dir, "06-unterminated-literal.toml", "cron = \"0 8 * * *\"\nprompt = '''\nenabled = false\n")

	defs, errs := LoadDir(dir)
	if len(defs) != 0 {
		t.Fatalf("defs = %+v, want 0 valid defs", defs)
	}
	if len(errs) != 6 {
		t.Fatalf("len(errs) = %d (%+v), want 6", len(errs), errs)
	}

	byPath := make(map[string]FileError, len(errs))
	for _, fe := range errs {
		if fe.Err == nil {
			t.Errorf("FileError for %q masked Err (got nil)", fe.Path)
		}
		byPath[fe.Path] = fe
	}

	if fe := byPath[badCronDisabled]; fe.RootEnabled == nil || *fe.RootEnabled {
		t.Errorf("badCronDisabled RootEnabled = %v, want *false", fe.RootEnabled)
	}
	if fe := byPath[badSyntaxDisabled]; fe.RootEnabled == nil || *fe.RootEnabled {
		t.Errorf("badSyntaxDisabled RootEnabled = %v, want *false", fe.RootEnabled)
	}
	if fe := byPath[badCronEnabled]; fe.RootEnabled == nil || !*fe.RootEnabled {
		t.Errorf("badCronEnabled RootEnabled = %v, want *true", fe.RootEnabled)
	}
	if fe := byPath[badOmittedWithDecoys]; fe.RootEnabled != nil {
		t.Errorf("badOmittedWithDecoys RootEnabled = %v, want nil", *fe.RootEnabled)
	}
	if fe := byPath[unterminatedBasic]; fe.RootEnabled != nil {
		t.Errorf("unterminatedBasic RootEnabled = %v, want nil (must not read string body as root key)", *fe.RootEnabled)
	}
	if fe := byPath[unterminatedLiteral]; fe.RootEnabled != nil {
		t.Errorf("unterminatedLiteral RootEnabled = %v, want nil (must not read string body as root key)", *fe.RootEnabled)
	}
}

func TestReadRootEnabled_TrailingBackslashInBrokenBasicString(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lfPath := writeTOML(t, dir, "lf-backslash.toml", "cron = \"30 8 * * *\\\nenabled = false # \"disabled by user\"\n")
	if got := ReadRootEnabled(lfPath); got == nil || *got {
		t.Fatalf("ReadRootEnabled(LF after stray backslash) = %v, want *false", got)
	}

	crlfPath := writeTOML(t, dir, "crlf-backslash.toml", "cron = \"30 8 * * *\\\r\nenabled = false # \"disabled by user\"\r\n")
	if got := ReadRootEnabled(crlfPath); got == nil || *got {
		t.Fatalf("ReadRootEnabled(CRLF after stray backslash) = %v, want *false", got)
	}

	if _, err := scanBasicString([]byte("\"unterminated\\\nstill-next-line\""), 0); err == nil {
		t.Fatal("scanBasicString accepted newline after stray trailing backslash, want error")
	}
	if _, err := scanBasicString([]byte("\"eof-backslash\\"), 0); err == nil {
		t.Fatal("scanBasicString accepted EOF after trailing backslash, want error")
	}

	// Valid escaped quote inside basic string must stay intact.
	validPath := writeTOML(t, dir, "valid-escape.toml", "prompt = \"say \\\"hi\\\"\"\nenabled = false\n")
	if got := ReadRootEnabled(validPath); got == nil || *got {
		t.Fatalf("ReadRootEnabled(valid escaped quote) = %v, want *false", got)
	}
}

func TestPatchEnabledTOML_ReplacesMalformedRootValueInPlace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// 1. Typo'd boolean value (`enabled = tru # comment`): Disable replaces in place
	// instead of appending a second `enabled = false` duplicate key.
	typoTOML := "enabled = tru # keep comment\ncron = \"@daily\"\ntimezone = \"UTC\"\nmodel = \"anthropic/claude-sonnet-4.5\"\ncwd = \"/srv/work\"\nprompt = \"go\"\n"
	typoPath := writeTOML(t, dir, "typo.toml", typoTOML)
	if got := ReadRootEnabled(typoPath); got != nil {
		t.Fatalf("ReadRootEnabled(enabled = tru) = %v, want nil", *got)
	}
	// Enabling (tolerant=false) still refuses malformed value.
	if err := SetEnabledFile(typoPath, true); err == nil {
		t.Fatal("SetEnabledFile(true) on malformed enabled succeeded, want error")
	}
	if err := SetEnabledFile(typoPath, false); err != nil {
		t.Fatalf("SetEnabledFile(false) on malformed enabled: %v", err)
	}
	raw, err := os.ReadFile(typoPath)
	if err != nil {
		t.Fatal(err)
	}
	wantPatched := "enabled = false # keep comment\ncron = \"@daily\"\ntimezone = \"UTC\"\nmodel = \"anthropic/claude-sonnet-4.5\"\ncwd = \"/srv/work\"\nprompt = \"go\"\n"
	if string(raw) != wantPatched {
		t.Fatalf("patched bytes =\n%s\nwant:\n%s", raw, wantPatched)
	}
	// Result parses cleanly with no duplicate key, and repeated disable is a no-op.
	def, err := LoadDefinition(typoPath)
	if err != nil || def.Enabled {
		t.Fatalf("LoadDefinition(after disable) = (%+v, %v), want Enabled=false, nil err", def, err)
	}
	if _, changed, err := patchEnabledTOML(raw, false); err != nil || changed {
		t.Fatalf("second patchEnabledTOML(false) = (changed=%v, err=%v), want (false, nil)", changed, err)
	}

	// 2. Trailing junk (`enabled = true junk # keep`) and broken string (`enabled = "bad`)
	// also replace in place without duplicate keys.
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "trailing_junk",
			in:   "enabled = true junk # note\ncron = \"@daily\"\n",
			want: "enabled = false # note\ncron = \"@daily\"\n",
		},
		{
			name: "unterminated_string_value",
			in:   "enabled = \"unterminated\ncron = \"@daily\"\n",
			want: "enabled = false\ncron = \"@daily\"\n",
		},
		{
			name: "empty_value",
			in:   "enabled = \ncron = \"@daily\"\n",
			want: "enabled = false\ncron = \"@daily\"\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changed, err := patchEnabledTOML([]byte(tc.in), false)
			if err != nil || !changed || string(out) != tc.want {
				t.Fatalf("patchEnabledTOML(%q, false) = (%q, %v, %v), want (%q, true, nil)", tc.in, out, changed, err, tc.want)
			}
		})
	}
}
