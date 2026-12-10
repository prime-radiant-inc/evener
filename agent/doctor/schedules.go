package doctor

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/schedule"
)

// Schedules runs internal/schedule.Doctor read-only, wiring agent/doctor's
// local session locator and metadata reader when StateRoot or StateGlob is provided.
func Schedules(ctx context.Context, in schedule.DoctorInput) ([]schedule.Finding, error) {
	if in.InspectSession == nil && (strings.TrimSpace(in.StateRoot) != "" || strings.TrimSpace(in.StateGlob) != "") {
		in.InspectSession = localSessionInspector(in.StateRoot, in.StateGlob)
	}
	return schedule.Doctor(ctx, in)
}

// localSessionInspector returns a read-only SessionInspector that resolves
// local session refs under stateBase or stateGlob using agent/doctor's locate
// and selector plumbing and loads persisted SessionMeta for setting comparisons.
func localSessionInspector(stateBase, stateGlob string) schedule.SessionInspector {
	return func(ctx context.Context, ref string) (schedule.SessionInfo, error) {
		if err := ctx.Err(); err != nil {
			return schedule.SessionInfo{}, err
		}
		if parsed, err := appwire.ParseRef(ref); err == nil && parsed.SourceID != appwire.LocalSourceID {
			return schedule.SessionInfo{RemoteHost: parsed.SourceID}, nil
		}
		sel, err := parseSelector(ref)
		if err != nil {
			// Local-scheme or bare ref that cannot parse as a local session id
			// cannot resolve to any session on disk.
			return schedule.SessionInfo{Exists: false}, nil //nolint:nilerr // unparseable local selector cannot exist on disk
		}

		bucketDir, sid, found, err := locateScheduleSession(stateBase, stateGlob, ref, sel)
		if err != nil {
			return schedule.SessionInfo{Exists: found}, err
		}
		if !found {
			return schedule.SessionInfo{Exists: false}, nil
		}

		meta, err := schema.LoadSessionMeta(bucketDir, sid)
		if err != nil {
			return schedule.SessionInfo{ //nolint:nilerr // error is surfaced via MetaError while preserving Exists=true
				Exists:    true,
				HasMeta:   false,
				MetaError: err.Error(),
			}, nil
		}
		return schedule.SessionInfo{
			Exists:    true,
			HasMeta:   true,
			CWD:       strings.TrimSpace(meta.EnvInfo.WorkingDir),
			ProfileID: strings.TrimSpace(meta.ProfileID),
			Model:     strings.TrimSpace(meta.Model),
			Sandbox:   strings.TrimSpace(meta.Config.Sandbox),
		}, nil
	}
}

func locateScheduleSession(stateBase, stateGlob, rawRef string, sel selector) (bucketDir, sid string, found bool, err error) {
	if strings.TrimSpace(stateGlob) == "" {
		if paths, locErr := Locate(stateBase, rawRef); locErr == nil {
			return paths.BucketDir, paths.SessionID, true, nil
		}
	}

	buckets, err := resolveScheduleBuckets(stateBase, stateGlob)
	if err != nil {
		return "", "", false, err
	}

	hasSession := func(b bucket, id string) bool {
		return sessionInBucket(b, id) || sessionResumableInBucket(b, id)
	}

	if sel.projectID != "" {
		b, ok := bucketByProjectID(buckets, sel.projectID)
		if !ok || !hasSession(b, sel.sid) {
			return "", "", false, nil
		}
		return b.dir, sel.sid, true, nil
	}

	matches := bucketsHolding(buckets, sel.sid, hasSession)
	switch len(matches) {
	case 0:
		return "", "", false, nil
	case 1:
		return matches[0].dir, sel.sid, true, nil
	default:
		return "", "", true, fmt.Errorf("session %s is ambiguous across %d buckets", sel.sid, len(matches))
	}
}

// resolveScheduleBuckets evaluates an explicit stateGlob directly when set,
// otherwise extending resolveBuckets with a flat <stateBase>/projects/* layout.
func resolveScheduleBuckets(stateBase, stateGlob string) ([]bucket, error) {
	if glob := strings.TrimSpace(stateGlob); glob != "" {
		matches, err := globProjectBuckets(glob)
		if err != nil {
			return nil, fmt.Errorf("glob state buckets %q: %w", glob, err)
		}
		var buckets []bucket
		for _, match := range matches {
			if isDir(match) {
				buckets = append(buckets, bucket{dir: match, projectID: filepath.Base(match)})
			}
		}
		return buckets, nil
	}
	if !isDir(filepath.Join(stateBase, "evener", "projects")) &&
		userdirs.StateHomeForBucketDir(stateBase) == "" &&
		isDir(filepath.Join(stateBase, "projects")) {
		return globBuckets(filepath.Join(stateBase, "projects"))
	}
	buckets, _, err := resolveBuckets(stateBase)
	return buckets, err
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
		switch f.Severity {
		case schedule.SeverityWarn:
			warns++
		case schedule.SeverityFail:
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
			if f.JobID != "" {
				fmt.Fprintf(&b, "  %-4s  %s  job=%s", level, f.Condition, f.JobID)
			} else {
				fmt.Fprintf(&b, "  %-4s  %s", level, f.Condition)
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
	if len(detail) == 0 {
		return ""
	}
	keys := make([]string, 0, len(detail))
	for k := range detail {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%s", k, detail[k]))
	}
	return strings.Join(parts, "  ")
}
