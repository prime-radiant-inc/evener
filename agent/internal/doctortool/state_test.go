package doctortool

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testswap"
)

// TestDoctorEvener_StateDirOverride proves an explicit state_dir beats the
// session default.
func TestDoctorEvener_StateDirOverride(t *testing.T) {
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	other := transcripttest.NewStateHome(t)
	t.Setenv("EVENER_STATE_DIR", stateHome)
	t.Setenv("XDG_STATE_HOME", other)
	rt := Tool(other, 0)

	// A session with its own (empty) launch root must not consult the
	// environment. Without a launch root, the same lookup falls back to it.
	for _, args := range []map[string]any{
		{"command": "locate", "selector": sid},
		{"command": "locate", "selector": sid, "state_dir": nil},
		{"command": "locate", "selector": sid, "state_dir": " \t "},
	} {
		if out, err := rt.Exec(t.Context(), nil, args); err == nil || out != nil {
			t.Errorf("launch root: %v returned (%v, %v), want a miss", args, out, err)
		}
		out, err := Tool("", 0).Exec(t.Context(), nil, args)
		if paths, ok := out.(doctor.Paths); err != nil || !ok || paths.SessionID != sid {
			t.Errorf("environment: %v returned (%v, %v), want %s", args, out, err, sid)
		}
	}

	// An explicit override also wins when neither default can find the ID.
	t.Setenv("EVENER_STATE_DIR", other)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": sid, "state_dir": " " + stateHome + " ",
	})
	if err != nil {
		t.Fatalf("locate with state_dir: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if paths.SessionID != sid {
		t.Errorf("session_id = %q, want fixture sid %q", paths.SessionID, sid)
	}
}

// An explicit state_dir reads only where the session's file tools may, judged at
// the location its symlinks lead to. The session's own root stays available.
func TestDoctorEvener_StateDirHonoursTheReadPolicy(t *testing.T) {
	t.Parallel()
	work := testfs.CanonicalTempDir(t)
	outside := transcripttest.NewStateHome(t)
	sid := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, outside))
	inside := filepath.Join(work, "state")
	insideSID := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, inside))
	link := filepath.Join(work, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	masking, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly, DenylistAdd: []string{outside}}, facts, work)
	if err != nil {
		t.Fatal(err)
	}
	restricted, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, facts, work)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		policy sandbox.ResolvedPolicy
		kind   sandbox.DenialReason
	}{
		{"masked", masking, sandbox.DenialMasked},
		{"outside the readable roots", restricted, sandbox.DenialOutsideReadRoots},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := execenv.NewLocalExecutionEnvironment(work)
			env.Sandbox = &tc.policy
			locate := func(tool tool.RegisteredTool, sid, dir string) error {
				_, err := tool.Exec(context.Background(), env, map[string]any{"command": "locate", "selector": sid, "state_dir": dir})
				return err
			}
			elsewhere := Tool(transcripttest.NewStateHome(t), 0)
			for _, dir := range []string{outside, link} {
				denied, ok := sandbox.AsDenied(locate(elsewhere, sid, dir))
				if !ok || denied.ReasonKind != tc.kind {
					t.Errorf("state_dir %q: denial = %+v, want kind %v", dir, denied, tc.kind)
				}
			}
			if err := locate(elsewhere, insideSID, inside); err != nil {
				t.Errorf("a readable state_dir must resolve: %v", err)
			}
			if err := locate(Tool(outside, 0), sid, outside); err != nil {
				t.Errorf("naming the session's own state root must resolve: %v", err)
			}
		})
	}
}

// The read policy covers everything a command would open beneath an explicit
// state_dir, at whatever level a symlink leads out of it.
func TestDoctorEvener_StateDirLinksBeneathHonourTheReadPolicy(t *testing.T) {
	work := testfs.CanonicalTempDir(t)
	outside := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, outside)
	sid := writeDoctorFixtureSession(t, bucket)
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	masking, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{outside}}, facts, work)
	if err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(work)
	env.Sandbox = &masking
	elsewhere := Tool(transcripttest.NewStateHome(t), 0)
	transcriptOf := func(stateDir, sid string) error {
		_, err := elsewhere.Exec(context.Background(), env, map[string]any{"command": "transcript", "selector": sid, "state_dir": stateDir})
		return err
	}

	linkedBucket := filepath.Join("evener", "projects", "p")
	sessionFile := func(suffix string) string { return filepath.Join("sessions", sid+suffix) }
	for _, tc := range []struct {
		name string
		// link is the symlink's place under the state_dir, target what it names.
		link, target string
	}{
		{"projects directory", "evener/projects", filepath.Join(outside, "evener", "projects")},
		{"bucket", "evener/projects/p", bucket},
		{"sessions directory", "evener/projects/p/sessions", filepath.Join(bucket, "sessions")},
		{"transcript", filepath.Join(linkedBucket, sessionFile(".transcript.jsonl")), filepath.Join(bucket, sessionFile(".transcript.jsonl"))},
		{"session directory", filepath.Join(linkedBucket, sessionFile("")), filepath.Join(bucket, sessionFile(""))},
		{"job journal", filepath.Join(linkedBucket, sessionFile(""), "jobs.jsonl"), filepath.Join(bucket, sessionFile(""), "jobs.jsonl")},
		{"mutation store", filepath.Join(linkedBucket, "mutations", sid+".json"), filepath.Join(bucket, sessionFile(".meta.json"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, err := os.MkdirTemp(work, "state")
			if err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(stateDir, tc.link)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			if denied, ok := sandbox.AsDenied(transcriptOf(stateDir, sid)); !ok || denied.ReasonKind != sandbox.DenialMasked {
				t.Errorf("denial = %+v, want a masked denial", denied)
			}
		})
	}

	t.Run("a bucket whose siblings lead out", func(t *testing.T) {
		stateDir := filepath.Join(work, "siblings")
		own := transcripttest.NewBucketUnder(t, stateDir)
		if err := os.Symlink(bucket, filepath.Join(filepath.Dir(own), "p")); err != nil {
			t.Fatal(err)
		}
		if denied, ok := sandbox.AsDenied(transcriptOf(own, sid)); !ok || denied.ReasonKind != sandbox.DenialMasked {
			t.Errorf("denial = %+v, want a masked denial", denied)
		}
	})
	t.Run("links that stay readable", func(t *testing.T) {
		stateDir, target := filepath.Join(work, "linked"), filepath.Join(work, "real")
		insideSID := writeDoctorFixtureSession(t, transcripttest.NewBucketUnder(t, target))
		if err := os.MkdirAll(filepath.Join(stateDir, "evener"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(target, "evener", "projects"), filepath.Join(stateDir, "evener", "projects")); err != nil {
			t.Fatal(err)
		}
		if err := transcriptOf(stateDir, insideSID); err != nil {
			t.Errorf("a readable linked layout must resolve: %v", err)
		}
	})

	t.Run("unreadable directory hiding a masked link", func(t *testing.T) {
		probe := filepath.Join(t.TempDir(), "unreadable")
		if err := os.Mkdir(probe, 0o100); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(probe, 0o700) })
		if _, err := os.ReadDir(probe); err == nil {
			t.Skipf("host allows reading mode-0100 dir (euid=%d)", os.Geteuid())
		}
		for _, sub := range []struct {
			name    string
			command string
			dir     func(localSID string) string
			file    func(localSID string) string
			target  string
		}{
			{
				"sessions directory", "apilog",
				func(string) string { return "sessions" },
				func(localSID string) string { return localSID + ".api.jsonl" },
				filepath.Join(bucket, sessionFile(".meta.json")),
			},
			{
				"session work directory", "jobs",
				func(localSID string) string { return filepath.Join("sessions", localSID) },
				func(string) string { return "jobs.jsonl" },
				filepath.Join(bucket, "sessions", sid, "jobs.jsonl"),
			},
			{
				"mutations directory", "mutations",
				func(string) string { return "mutations" },
				func(localSID string) string { return localSID + ".json" },
				filepath.Join(bucket, sessionFile(".meta.json")),
			},
		} {
			t.Run(sub.name, func(t *testing.T) {
				stateDir, err := os.MkdirTemp(work, "unreadable-state")
				if err != nil {
					t.Fatal(err)
				}
				// Seed a readable transcript so Locate resolves localSID through +x traversal.
				localSID := writeDoctorFixtureSession(t, stateDir)
				hiddenDir := filepath.Join(stateDir, sub.dir(localSID))
				link := filepath.Join(hiddenDir, sub.file(localSID))
				if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
					t.Fatal(err)
				}
				_ = os.Remove(link)
				if err := os.Symlink(sub.target, link); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(hiddenDir, 0o100); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(hiddenDir, 0o700) })

				_, execErr := elsewhere.Exec(context.Background(), env, map[string]any{
					"command":   sub.command,
					"selector":  localSID,
					"state_dir": stateDir,
				})
				if !errors.Is(execErr, fs.ErrPermission) {
					if _, denied := sandbox.AsDenied(execErr); !denied {
						t.Fatalf("doctor_evener %s through unreadable %s = %v, want permission or sandbox denial", sub.command, sub.dir(localSID), execErr)
					}
				}
			})
		}
	})

	t.Run("transcript swapped to masked link after preflight", func(t *testing.T) {
		stateDir, err := os.MkdirTemp(work, "swap-state")
		if err != nil {
			t.Fatal(err)
		}
		localSID := writeDoctorFixtureSession(t, stateDir)
		link := filepath.Join(stateDir, "sessions", localSID+".transcript.jsonl")
		target := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")

		origSkills := doctorBundledSkills
		testswap.Swap(t, &doctorBundledSkills, func() fs.FS {
			if err := os.Remove(link); err != nil {
				t.Errorf("remove transcript before symlink swap: %v", err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Errorf("symlink transcript to masked target: %v", err)
			}
			return origSkills()
		})

		_, execErr := elsewhere.Exec(context.Background(), env, map[string]any{
			"command":   "audit",
			"runbook":   "error-loop",
			"since":     "24h",
			"state_dir": stateDir,
		})
		if denied, ok := sandbox.AsDenied(execErr); !ok || denied.ReasonKind != sandbox.DenialMasked {
			t.Fatalf("audit after open-time symlink swap = %v (denied=%+v), want masked denial", execErr, denied)
		}
	})
}

// With no state home and no home directory the state-scoped doctor commands
// report that, while the plugin check (which reads the config root) still runs.
func TestDoctorEvener_NoStateHomeOnlyBlocksStateScopedCommands(t *testing.T) {
	t.Setenv("EVENER_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	rt := Tool("", 0)
	if _, err := rt.Exec(t.Context(), nil, map[string]any{"command": "sessions"}); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("sessions error = %v, want ErrNoStateHome", err)
	}
	if _, err := rt.Exec(t.Context(), nil, map[string]any{"command": "plugins"}); err != nil {
		t.Fatalf("plugins must not need a state home: %v", err)
	}
}
