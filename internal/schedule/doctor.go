package schedule

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
)

// Machine-checkable condition codes emitted by Doctor.
const (
	ConditionJobSummary                = "job_summary"
	ConditionStickySessionGone         = "sticky_session_gone"
	ConditionExplicitSessionMissing    = "explicit_session_missing"
	ConditionTargetNotCheckableOffline = "target_not_checkable_offline"
	ConditionSessionCheckUnavailable   = "session_check_unavailable"
	ConditionPausedByFailStreak        = "paused_by_fail_streak"
	ConditionStateVersionMismatch      = "state_version_mismatch"
	ConditionTOMLParseError            = "toml_parse_error"
	ConditionStateCorrupt              = "state_corrupt"
	ConditionStateUnreadable           = "state_unreadable"
	SeverityInfo                       = "info"
	SeverityWarn                       = "warn"
	SeverityFail                       = "fail"
)

// SessionInfo is the read-only local session inspection snapshot.
type SessionInfo struct {
	Exists     bool
	RemoteHost string
}

// SessionInspector resolves a local target ref without modifying files.
type SessionInspector func(ctx context.Context, ref string) (SessionInfo, error)

// DoctorInput configures a read-only scheduled-jobs inspection.
type DoctorInput struct {
	SchedulesDir   string
	Now            func() time.Time
	InspectSession SessionInspector
}

// Finding is one machine-checkable schedule doctor result.
type Finding struct {
	JobID     string            `json:"job_id,omitempty"`
	Condition string            `json:"condition"`
	Severity  string            `json:"severity"`
	Detail    map[string]string `json:"detail,omitempty"`
}

func Doctor(ctx context.Context, in DoctorInput) ([]Finding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	schedulesDir := strings.TrimSpace(in.SchedulesDir)
	if schedulesDir == "" {
		return nil, errors.New("schedules directory is required")
	}
	now := time.Now().UTC()
	if in.Now != nil {
		now = in.Now().UTC()
	}
	defs, fileErrs := LoadDir(schedulesDir)
	if len(fileErrs) == 1 && fileErrs[0].Path == schedulesDir {
		return nil, fmt.Errorf("read schedules dir %s: %w", schedulesDir, fileErrs[0].Err)
	}
	statePath := filepath.Join(schedulesDir, "state.json")
	st, roErr := LoadState(statePath)
	findings := []Finding{}
	if roErr != nil {
		cond, detail := ConditionStateUnreadable, map[string]string{"path": statePath, "error": roErr.Error()}
		switch {
		case errors.Is(roErr, ErrUnsupportedVersion):
			cond = ConditionStateVersionMismatch
			detail["version"], detail["expected_version"], detail["read_only"] = strconv.Itoa(st.Version), strconv.Itoa(StateVersion), "true"
		case errors.Is(roErr, ErrCorruptState):
			cond = ConditionStateCorrupt
		}
		findings = append(findings, Finding{Condition: cond, Severity: SeverityFail, Detail: detail})
	}
	for _, fe := range fileErrs {
		jobID := strings.TrimSuffix(filepath.Base(fe.Path), ".toml")
		findings = append(findings, Finding{JobID: jobID, Condition: ConditionTOMLParseError, Severity: SeverityFail,
			Detail: map[string]string{"path": fe.Path, "error": fe.Err.Error()}})
	}
	for _, def := range defs {
		found, err := inspectJob(ctx, def, st.Jobs[def.ID], now, in.InspectSession)
		if err != nil {
			return nil, err
		}
		findings = append(findings, found...)
	}
	return findings, nil
}

func inspectJob(ctx context.Context, def Definition, js *JobState, now time.Time, inspect SessionInspector) ([]Finding, error) {
	targetMode, targetSession := resolveJobTarget(def, js)
	summary := map[string]string{"name": def.Name, "enabled": strconv.FormatBool(def.Enabled), "cron": def.Cron, "timezone": def.Timezone, "target_mode": targetMode}
	setNonEmpty(summary, "target_session", targetSession)
	if def.Enabled && (js == nil || js.PausedBy == "") {
		setNonEmpty(summary, "next_fire", FormatUTCTime(nextFireTime(def, js, now)))
	}
	if js != nil {
		setNonEmpty(summary, "paused_by", js.PausedBy)
		if js.ActiveRun != nil {
			summary["active_run_id"], summary["active_run_status"] = js.ActiveRun.RunID, js.ActiveRun.Status
		}
		if len(js.Runs) > 0 {
			last := js.Runs[0]
			summary["last_run_id"], summary["last_run_status"] = last.RunID, last.Status
			setNonEmpty(summary, "last_run_reason", last.Reason)
			setNonEmpty(summary, "last_run_slot", FormatUTCTime(last.Slot))
			setNonEmpty(summary, "last_run_ended_at", FormatUTCTime(last.EndedAt))
		}
	}
	findings := []Finding{{JobID: def.ID, Condition: ConditionJobSummary, Severity: SeverityInfo, Detail: summary}}
	if js != nil && js.PausedBy == PausedByFailStreak {
		findings = append(findings, Finding{JobID: def.ID, Condition: ConditionPausedByFailStreak, Severity: SeverityFail, Detail: map[string]string{"paused_by": js.PausedBy, "fail_streak": strconv.Itoa(js.FailStreak)}})
	}
	if targetSession != "" {
		found, err := inspectJobTarget(ctx, def.ID, targetMode, targetSession, inspect)
		if err != nil {
			return nil, err
		}
		findings = append(findings, found...)
	}
	return findings, nil
}

func setNonEmpty(m map[string]string, k, v string) {
	if v != "" {
		m[k] = v
	}
}

func inspectJobTarget(ctx context.Context, jobID, targetMode, targetSession string, inspect SessionInspector) ([]Finding, error) {
	if host, isRemote := remoteHostForRef(targetSession); isRemote {
		return []Finding{{JobID: jobID, Condition: ConditionTargetNotCheckableOffline, Severity: SeverityInfo, Detail: map[string]string{"target_session": targetSession, "host": host}}}, nil
	}
	if inspect == nil {
		return []Finding{{JobID: jobID, Condition: ConditionSessionCheckUnavailable, Severity: SeverityInfo, Detail: map[string]string{"target_session": targetSession, "reason": "no_state_dir"}}}, nil
	}
	info, err := inspect(ctx, targetSession)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return []Finding{{JobID: jobID, Condition: ConditionSessionCheckUnavailable, Severity: SeverityWarn, Detail: map[string]string{"target_session": targetSession, "reason": "inspect_error", "error": err.Error()}}}, nil
	}
	if info.RemoteHost != "" {
		return []Finding{{JobID: jobID, Condition: ConditionTargetNotCheckableOffline, Severity: SeverityInfo, Detail: map[string]string{"target_session": targetSession, "host": info.RemoteHost}}}, nil
	}
	if !info.Exists {
		cond, sev := ConditionExplicitSessionMissing, SeverityFail
		if targetMode == SessionSticky {
			cond, sev = ConditionStickySessionGone, SeverityWarn
		}
		return []Finding{{JobID: jobID, Condition: cond, Severity: sev, Detail: map[string]string{"target_session": targetSession}}}, nil
	}
	return nil, nil
}

func resolveJobTarget(def Definition, js *JobState) (mode, sessionRef string) {
	if def.Session == SessionSticky {
		if js != nil {
			sessionRef = strings.TrimSpace(js.TargetSession)
		}
		return SessionSticky, sessionRef
	}
	if def.Session == SessionFresh {
		return SessionFresh, ""
	}
	return "explicit", strings.TrimSpace(def.Session)
}

func remoteHostForRef(ref string) (string, bool) {
	parsed, err := appwire.ParseRef(ref)
	if err != nil || parsed.SourceID == appwire.LocalSourceID {
		return "", false
	}
	return parsed.SourceID, true
}
