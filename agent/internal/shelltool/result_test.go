package shelltool

import (
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
)

func TestOutputWindowStatusReportsEvictionOverTruncation(t *testing.T) {
	for _, tc := range []struct {
		dropped   int64
		truncated bool
		want      string
	}{
		{dropped: 1, truncated: true, want: "evicted"},
		{dropped: 1, truncated: false, want: "evicted"},
		{dropped: 0, truncated: true, want: "windowed"},
		{dropped: 0, truncated: false, want: "all_retained"},
	} {
		if got := outputWindowStatus(10, tc.dropped, tc.truncated); got != tc.want {
			t.Errorf("outputWindowStatus(dropped=%d, truncated=%v) = %q, want %q", tc.dropped, tc.truncated, got, tc.want)
		}
	}
}

func TestShellStringPtrOrNilDropsEmptyStrings(t *testing.T) {
	if shellStringPtrOrNil("") != nil {
		t.Fatal("empty string was retained")
	}
	if got := shellStringPtrOrNil("x"); got == nil || *got != "x" {
		t.Fatalf("non-empty string = %v", got)
	}
}

func TestS3Cov_ShellToolResultMaxChars(t *testing.T) {
	t.Parallel()
	if got := MaxChars(nil); got != DefaultMaxChars {
		t.Fatalf("nil reg => %d", got)
	}
	reg := tool.NewRegistry()
	if got := MaxChars(reg); got != DefaultMaxChars {
		t.Fatalf("unregistered => %d", got)
	}

	t.Run("over 256 KiB output caps StructuredValue UTF-8 safely with truncated=true and job_id", func(t *testing.T) {
		t.Parallel()
		exitZero := 0
		// Build > 256 KiB output containing multi-byte UTF-8 runes ('é' = 2 bytes, '🚀' = 4 bytes).
		bigOut := "HEAD_MARKER\n" + strings.Repeat("é🚀abcd", 40_000) + "\nTAIL_MARKER\n"
		st := Render(Result{
			Type:       string(jobstore.JobShell),
			Status:     string(jobstore.StatusCompleted),
			ExitCode:   &exitZero,
			Output:     bigOut,
			TotalBytes: int64(len(bigOut)),
			Settle: func(keep bool) string {
				if !keep {
					t.Fatal("large output discarded")
				}
				return "job_big_256k"
			},
		}, MaxChars(reg), 0, Notice{})
		sv, ok := st.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("StateResult.StructuredValue = %T, want map[string]any", st.StructuredValue)
		}
		outputVal, _ := sv["output"].(string)
		if len(outputVal) > 256<<10 {
			t.Fatalf("StructuredValue[output] len = %d, want <= %d", len(outputVal), 256<<10)
		}
		if !utf8.ValidString(outputVal) {
			t.Fatal("StructuredValue[output] split a UTF-8 rune")
		}
		if !strings.HasPrefix(outputVal, "HEAD_MARKER\n") || !strings.HasSuffix(outputVal, "\nTAIL_MARKER\n") {
			t.Fatal("StructuredValue[output] did not preserve head and tail markers")
		}
		if _, hasStdout := sv["stdout"]; hasStdout {
			t.Fatalf("streaming StructuredValue should not fabricate stdout: %#v", sv)
		}
		if sv["truncated"] != true || sv["job_id"] != "job_big_256k" || sv["exit_code"] != 0 {
			t.Fatalf("StructuredValue = truncated:%#v job_id:%#v exit_code:%#v", sv["truncated"], sv["job_id"], sv["exit_code"])
		}
	})
}
