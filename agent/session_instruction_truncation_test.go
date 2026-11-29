package agent

import (
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

// An instruction doc over its budget loses its tail from the prompt. Before
// #1048 the session set projectDocsTruncated and never told anyone, so the
// user could not learn why the model stopped following the end of the file.
func TestOversizedInstructionsEmitAWarningAfterSessionStart(t *testing.T) {
	t.Parallel()
	// 32,781 B (1,561 * 21 B) exceeds the 32,768 B budget.
	body := strings.Repeat("standing instruction\n", 1561)
	personalDoc := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personalDoc, body)
	projectDir := t.TempDir()
	writeTestFile(t, filepath.Join(projectDir, "AGENTS.md"), body)
	cases := []struct {
		name          string
		workDir       string
		agentsDocPath string
		wantPath      string
	}{
		{
			name:          "personal",
			agentsDocPath: personalDoc,
			wantPath:      tildeCollapse(personalDoc),
		},
		{
			name:          "project",
			workDir:       projectDir,
			agentsDocPath: filepath.Join(t.TempDir(), "absent-AGENTS.md"),
			wantPath:      "AGENTS.md",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workDir := tc.workDir
			if workDir == "" {
				workDir = t.TempDir()
			}
			sess := newInstructionTruncationTestSession(t, workDir, tc.agentsDocPath)
			warning := requireInstructionTruncationWarning(t, sess)
			assertInstructionWarningMetadata(t, warning)
			assertContainsAll(t, warning.Message,
				tc.wantPath,
				"32,781 B",
				"32,768 B",
			)
		})
	}
}

func TestInstructionTruncationWarning_MultiFileOverflowAndOmission(t *testing.T) {
	t.Parallel()
	t.Run("combined_project_docs_truncate_second_file", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		nested := filepath.Join(root, "sub")
		writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("a", 20_000))
		writeTestFile(t, filepath.Join(nested, "AGENTS.md"), strings.Repeat("b", 18_000))
		sess := newInstructionTruncationTestSession(t, nested, filepath.Join(t.TempDir(), "absent-AGENTS.md"))
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		assertContainsAll(t, warning.Message,
			"AGENTS.md",
			filepath.Join("sub", "AGENTS.md"),
			"38,000 B",
			"32,768 B",
			"20,000 B",
			"18,000 B",
			"12,768 B",
		)
	})

	t.Run("later_file_omitted_when_zero_bytes_remain", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		nested := filepath.Join(root, "nested")
		writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("a", projectDocByteBudget))
		writeTestFile(t, filepath.Join(nested, "AGENTS.md"), strings.Repeat("b", 1_024))
		sess := newInstructionTruncationTestSession(t, nested, filepath.Join(t.TempDir(), "absent-AGENTS.md"))
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		assertContainsAll(t, warning.Message,
			"AGENTS.md",
			filepath.Join("nested", "AGENTS.md"),
			"33,792 B",
			"32,768 B",
			"1,024 B",
		)
		if strings.Contains(warning.Message, "0 B") {
			t.Fatalf("omitted file reported as 0-byte partial truncation instead of omission: %q", warning.Message)
		}
	})

	t.Run("third_file_omitted_after_second_file_truncates", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		mid := filepath.Join(root, "mid")
		deep := filepath.Join(mid, "deep")
		writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("a", 20_000))
		writeTestFile(t, filepath.Join(mid, "AGENTS.md"), strings.Repeat("b", 18_000))
		writeTestFile(t, filepath.Join(deep, "AGENTS.md"), strings.Repeat("c", 4_000))
		sess := newInstructionTruncationTestSession(t, deep, filepath.Join(t.TempDir(), "absent-AGENTS.md"))
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		assertContainsAll(t, warning.Message,
			"AGENTS.md",
			filepath.Join("mid", "AGENTS.md"),
			filepath.Join("mid", "deep", "AGENTS.md"),
			"42,000 B",
			"32,768 B",
			"12,768 B",
			"4,000 B",
		)
	})

	t.Run("both_personal_and_project_budgets_exceeded", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		personalDoc := filepath.Join(t.TempDir(), "personal-AGENTS.md")
		writeTestFile(t, personalDoc, strings.Repeat("p", projectDocByteBudget+2_000))
		writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("r", projectDocByteBudget+3_000))
		sess := newInstructionTruncationTestSession(t, root, personalDoc)
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		assertContainsAll(t, warning.Message,
			tildeCollapse(personalDoc),
			"AGENTS.md",
			"34,768 B",
			"35,768 B",
			"32,768 B",
		)
	})

	t.Run("control_characters_in_doc_path_are_sanitized", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		weirdDir := "dir\x1b[31m\rname"
		weird := filepath.Join(root, weirdDir)
		writeTestFile(t, filepath.Join(weird, "AGENTS.md"), strings.Repeat("x", projectDocByteBudget+512))
		sess := newInstructionTruncationTestSession(t, weird, filepath.Join(t.TempDir(), "absent-AGENTS.md"))
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		if strings.ContainsAny(warning.Message, "\r\n\x1b") {
			t.Fatalf("warning.Message contains unsanitized control characters: %q", warning.Message)
		}
		assertContainsAll(t, warning.Message, "AGENTS.md", "33,280 B", "32,768 B")
	})
}

// Not parallel: sets HOME to verify the tilde-collapsed personal doc display path.
func TestInstructionTruncationWarning_TildeCollapsesPersonalDocPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	personalDoc := filepath.Join(home, ".config", "evener", "AGENTS.md")
	writeTestFile(t, personalDoc, strings.Repeat("p", projectDocByteBudget+1_000))
	sess := newInstructionTruncationTestSession(t, t.TempDir(), personalDoc)
	warning := requireInstructionTruncationWarning(t, sess)
	assertInstructionWarningMetadata(t, warning)
	assertContainsAll(t, warning.Message, "~/.config/evener/AGENTS.md", "33,768 B", "32,768 B")
}

func TestUnderBudgetInstructionDocsEmitNoTruncationWarning(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	// Personal and project docs each have their own 32 KiB budget, so 16 KiB
	// personal + 17 KiB project must emit zero truncation warnings.
	personalDoc := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personalDoc, strings.Repeat("p", projectDocByteBudget/2))
	writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("r", projectDocByteBudget/2+1024))
	sess := newInstructionTruncationTestSession(t, root, personalDoc)
	for _, ev := range transcriptWarningOrderingDrainAll(t, sess) {
		warning, ok := ev.Data.(events.WarningData)
		if ok && warning.Code == "instruction_docs_truncated" {
			t.Fatalf("under-budget docs unexpectedly emitted truncation warning: %+v", warning)
		}
	}
}

func newInstructionTruncationTestSession(t *testing.T, workDir, personalDoc string) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
			AgentsDocPath: personalDoc,
			testOnly:      testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func requireInstructionTruncationWarning(t *testing.T, sess *Session) events.WarningData {
	t.Helper()
	sawStart := false
	for _, ev := range transcriptWarningOrderingDrainAll(t, sess) {
		if ev.Kind == events.EventSessionStart {
			sawStart = true
			continue
		}
		warning, ok := ev.Data.(events.WarningData)
		if !ok || warning.Code != "instruction_docs_truncated" {
			continue
		}
		if !sawStart {
			t.Fatal("the instruction truncation warning arrived before SESSION_START")
		}
		if warning.Source != string(diagnostic.SourceEvener) {
			t.Fatalf("instruction truncation warning source = %q, want %q", warning.Source, diagnostic.SourceEvener)
		}
		return warning
	}
	t.Fatal("oversized instruction docs produced no warning")
	return events.WarningData{}
}

func assertInstructionWarningMetadata(t *testing.T, warning events.WarningData) {
	t.Helper()
	generic := diagnostic.FromFields(string(diagnostic.SourceEvener), "", "", "")
	if strings.TrimSpace(warning.Title) == "" || warning.Title == generic.Title {
		t.Fatalf("warning.Title = %q, want a specific non-empty title distinct from generic fallback %q", warning.Title, generic.Title)
	}
	if strings.TrimSpace(warning.Hint) == "" || warning.Hint == generic.Hint {
		t.Fatalf("warning.Hint = %q, want a specific non-empty hint distinct from generic fallback %q", warning.Hint, generic.Hint)
	}
}

func assertContainsAll(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Fatalf("warning.Message = %q, want substring %q", got, want)
		}
	}
}
