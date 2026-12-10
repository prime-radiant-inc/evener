package doctor

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/schedule"
)

// SchedulesInput configures a read-only scheduled-jobs inspection.
type SchedulesInput struct {
	SchedulesDir string
	StateRoot    string
	Now          func() time.Time
}

// Schedules runs internal/schedule.Doctor read-only with a local session inspector.
func Schedules(ctx context.Context, in SchedulesInput) ([]schedule.Finding, error) {
	din := schedule.DoctorInput{SchedulesDir: in.SchedulesDir, Now: in.Now}
	if strings.TrimSpace(in.StateRoot) != "" {
		din.InspectSession = localSessionInspector(in.StateRoot)
	}
	return schedule.Doctor(ctx, din)
}

// localSessionInspector resolves session refs under stateBase read-only.
func localSessionInspector(stateBase string) schedule.SessionInspector {
	return func(ctx context.Context, ref string) (schedule.SessionInfo, error) {
		if err := ctx.Err(); err != nil {
			return schedule.SessionInfo{}, err
		}
		if parsed, err := appwire.ParseRef(ref); err == nil && parsed.SourceID != appwire.LocalSourceID {
			return schedule.SessionInfo{RemoteHost: parsed.SourceID}, nil
		}
		sel, err := parseSelector(ref)
		if err != nil {
			return schedule.SessionInfo{Exists: false}, nil //nolint:nilerr // unparseable local selector cannot exist on disk
		}
		if _, err := Locate(stateBase, ref); err == nil {
			return schedule.SessionInfo{Exists: true}, nil
		}
		// Locate matches transcripts only; restore rebuilds a missing transcript
		// from metadata, so a sticky target that lost its transcript is alive.
		buckets, _, err := resolveBuckets(stateBase)
		if err != nil {
			return schedule.SessionInfo{}, err
		}
		holds := func(b bucket, sid string) bool {
			return sessionInBucket(b, sid) || sessionResumableInBucket(b, sid)
		}
		if sel.projectID != "" {
			b, ok := bucketByProjectID(buckets, sel.projectID)
			return schedule.SessionInfo{Exists: ok && holds(b, sel.sid)}, nil
		}
		return schedule.SessionInfo{Exists: len(bucketsHolding(buckets, sel.sid, holds)) > 0}, nil
	}
}

// RenderSchedules renders schedule doctor findings as a human-readable report.
func RenderSchedules(findings []schedule.Finding) string {
	if len(findings) == 0 {
		return "no scheduled jobs or findings\n"
	}

	var jobs, warns, fails int
	var summaries, diagnostics []schedule.Finding
	for _, f := range findings {
		if f.Condition == schedule.ConditionJobSummary {
			jobs++
			summaries = append(summaries, f)
			continue
		}
		if f.Severity == schedule.SeverityWarn {
			warns++
		}
		if f.Severity == schedule.SeverityFail {
			fails++
		}
		diagnostics = append(diagnostics, f)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%d jobs, %d WARN, %d FAIL\n", jobs, warns, fails)

	if len(summaries) > 0 {
		b.WriteString("\n[jobs]\n")
		for _, s := range summaries {
			target := s.Detail["target_mode"]
			if ts := s.Detail["target_session"]; ts != "" {
				target += " (" + ts + ")"
			}
			lastRun := s.Detail["last_run_status"]
			if lastRun == "" {
				lastRun = "none"
			} else if reason := s.Detail["last_run_reason"]; reason != "" {
				lastRun += " (" + reason + ")"
			}
			fmt.Fprintf(&b, "  job %-20s  enabled=%-5s  target=%s  next_fire=%s  last_run=%s\n",
				s.JobID,
				dash(s.Detail["enabled"]),
				dash(target),
				dash(s.Detail["next_fire"]),
				lastRun,
			)
		}
	}

	if len(diagnostics) > 0 {
		b.WriteString("\n[findings]\n")
		for _, f := range diagnostics {
			level := strings.ToUpper(f.Severity)
			if level == "" {
				level = "INFO"
			}
			fmt.Fprintf(&b, "  %-4s  %s", level, f.Condition)
			if f.JobID != "" {
				fmt.Fprintf(&b, "  job=%s", f.JobID)
			}
			if detail := formatScheduleFindingDetail(f.Detail); detail != "" {
				fmt.Fprintf(&b, "  %s", detail)
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func formatScheduleFindingDetail(detail map[string]string) string {
	parts := make([]string, 0, len(detail))
	for _, k := range slices.Sorted(maps.Keys(detail)) {
		parts = append(parts, fmt.Sprintf("%s=%s", k, detail[k]))
	}
	return strings.Join(parts, "  ")
}
