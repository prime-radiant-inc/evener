package schedule

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// Machine-checkable condition codes emitted by Doctor.
const (
	ConditionJobSummary                = "job_summary"
	ConditionNextFirePastGrace         = "next_fire_past_grace"
	ConditionRunPastMaxRun             = "run_past_max_run"
	ConditionPendingPastGrace          = "pending_past_grace"
	ConditionStickySessionGone         = "sticky_session_gone"
	ConditionExplicitSessionMissing    = "explicit_session_missing"
	ConditionTargetDrift               = "target_drift"
	ConditionTargetNotCheckableOffline = "target_not_checkable_offline"
	ConditionSessionCheckUnavailable   = "session_check_unavailable"
	ConditionPausedByFailStreak        = "paused_by_fail_streak"
	ConditionStateVersionMismatch      = "state_version_mismatch"
	ConditionTOMLParseError            = "toml_parse_error"
	ConditionOrphanStateEntry          = "orphan_state_entry"
	ConditionStateCorrupt              = "state_corrupt"
	ConditionStateUnreadable           = "state_unreadable"
)

const (
	SeverityInfo = "info"
	SeverityWarn = "warn"
	SeverityFail = "fail"
)

// SessionInfo is the read-only local session inspection snapshot.
type SessionInfo struct {
	Exists     bool
	RemoteHost string
	CWD        string
	ProfileID  string
	Model      string
	Sandbox    string
	HasMeta    bool
	MetaError  string
}

// SessionInspector resolves a local target ref and reads its metadata without
// modifying files.
type SessionInspector func(ctx context.Context, ref string) (SessionInfo, error)

// DoctorInput configures a read-only scheduled-jobs inspection.
type DoctorInput struct {
	SchedulesDir   string
	StateRoot      string
	StateGlob      string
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

// Doctor inspects the schedules directory and state.json read-only.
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
	slices.SortFunc(defs, func(a, b Definition) int { return strings.Compare(a.ID, b.ID) })
	statePath := filepath.Join(schedulesDir, "state.json")
	st, roErr := LoadState(statePath)
	findings := []Finding{}
	if roErr != nil {
		cond := ConditionStateUnreadable
		detail := map[string]string{"path": statePath, "error": roErr.Error()}
		switch {
		case errors.Is(roErr, ErrUnsupportedVersion):
			cond = ConditionStateVersionMismatch
			detail["version"] = strconv.Itoa(st.Version)
			detail["expected_version"] = strconv.Itoa(StateVersion)
			detail["read_only"] = "true"
		case errors.Is(roErr, ErrCorruptState):
			cond = ConditionStateCorrupt
		}
		findings = append(findings, Finding{Condition: cond, Severity: SeverityFail, Detail: detail})
	}
	loadedIDs := make(map[string]bool, len(defs))
	for _, def := range defs {
		loadedIDs[def.ID] = true
	}
	fileErrIDs := make(map[string]bool, len(fileErrs))
	for _, fe := range fileErrs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		jobID := strings.TrimSuffix(filepath.Base(fe.Path), ".toml")
		fileErrIDs[jobID] = true
		findings = append(findings, Finding{JobID: jobID, Condition: ConditionTOMLParseError, Severity: SeverityFail,
			Detail: map[string]string{"path": fe.Path, "error": fe.Err.Error()}})
	}
	for _, def := range defs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		jobFindings, err := inspectJob(ctx, schedulesDir, def, st.Jobs[def.ID], roErr != nil, now, in.InspectSession)
		if err != nil {
			return nil, err
		}
		findings = append(findings, jobFindings...)
	}
	for _, jobID := range sortedKeys(fileErrIDs) {
		if !loadedIDs[jobID] {
			if js := st.Jobs[jobID]; js != nil && js.ActiveRun != nil {
				findings = append(findings, inspectActiveRun(jobID, js.ActiveRun, DefaultGrace, DefaultMaxRun, now)...)
			}
		}
	}
	for _, jobID := range sortedKeys(st.Jobs) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if loadedIDs[jobID] {
			continue
		}
		if isValidJobID(jobID) {
			if _, err := os.Stat(filepath.Join(schedulesDir, jobID+".toml")); err == nil {
				continue
			}
		}
		detail := map[string]string{"path": statePath}
		if js := st.Jobs[jobID]; js != nil {
			detail["runs_count"] = strconv.Itoa(len(js.Runs))
			detail["has_active_run"] = strconv.FormatBool(js.ActiveRun != nil)
		}
		findings = append(findings, Finding{JobID: jobID, Condition: ConditionOrphanStateEntry, Severity: SeverityWarn, Detail: detail})
	}
	return findings, nil
}

func inspectJob(ctx context.Context, schedulesDir string, def Definition, js *JobState, stateReadOnly bool, now time.Time, inspect SessionInspector) ([]Finding, error) {
	var findings []Finding
	effectivelyEnabled := def.Enabled && (js == nil || js.PausedBy == "")
	nextFire, overdueSlot := computeDoctorNextFire(schedulesDir, def, js, effectivelyEnabled, now)
	targetMode, targetSession := resolveJobTarget(def, js)
	summary := map[string]string{
		"name": def.Name, "enabled": strconv.FormatBool(def.Enabled), "cron": def.Cron,
		"timezone": def.Timezone, "target_mode": targetMode,
	}
	setNonEmpty(summary, "target_session", targetSession)
	if effectivelyEnabled {
		setNonEmpty(summary, "next_fire", FormatUTCTime(nextFire))
	}
	if js != nil {
		setNonEmpty(summary, "paused_by", js.PausedBy)
		if js.ActiveRun != nil {
			summary["active_run_id"] = js.ActiveRun.RunID
			summary["active_run_status"] = js.ActiveRun.Status
		}
		if len(js.Runs) > 0 {
			last := js.Runs[0]
			summary["last_run_id"] = last.RunID
			summary["last_run_status"] = last.Status
			setNonEmpty(summary, "last_run_reason", last.Reason)
			setNonEmpty(summary, "last_run_slot", FormatUTCTime(last.Slot))
			setNonEmpty(summary, "last_run_ended_at", FormatUTCTime(last.EndedAt))
		}
	}
	findings = append(findings, Finding{JobID: def.ID, Condition: ConditionJobSummary, Severity: SeverityInfo, Detail: summary})
	if effectivelyEnabled && (!stateReadOnly || js != nil) && !overdueSlot.IsZero() {
		findings = append(findings, Finding{JobID: def.ID, Condition: ConditionNextFirePastGrace, Severity: SeverityWarn, Detail: map[string]string{
			"next_fire": FormatUTCTime(overdueSlot), "grace": FormatDuration(def.Grace), "overdue_by": now.Sub(overdueSlot).Truncate(time.Second).String(),
		}})
	}
	if js != nil && js.ActiveRun != nil {
		findings = append(findings, inspectActiveRun(def.ID, js.ActiveRun, def.Grace, def.MaxRun, now)...)
	}
	if js != nil && js.PausedBy == PausedByFailStreak {
		findings = append(findings, Finding{JobID: def.ID, Condition: ConditionPausedByFailStreak, Severity: SeverityFail, Detail: map[string]string{
			"paused_by": js.PausedBy, "fail_streak": strconv.Itoa(js.FailStreak),
		}})
	}
	if targetSession != "" {
		targetFindings, err := inspectJobTarget(ctx, def, targetMode, targetSession, inspect)
		if err != nil {
			return nil, err
		}
		findings = append(findings, targetFindings...)
	}
	return findings, nil
}

func setNonEmpty(m map[string]string, k, v string) {
	if v != "" {
		m[k] = v
	}
}

func inspectActiveRun(jobID string, ar *Run, grace, maxRun time.Duration, now time.Time) []Finding {
	var findings []Finding
	effectiveMaxRun := cmp.Or(ar.MaxRun, maxRun)
	effectiveGrace := cmp.Or(ar.Grace, grace)
	if ar.Status == StatusRunning && !ar.StartedAt.IsZero() && now.Sub(ar.StartedAt) > effectiveMaxRun {
		findings = append(findings, Finding{JobID: jobID, Condition: ConditionRunPastMaxRun, Severity: SeverityWarn, Detail: map[string]string{
			"run_id": ar.RunID, "status": ar.Status, "started_at": FormatUTCTime(ar.StartedAt),
			"max_run": FormatDuration(effectiveMaxRun), "elapsed": now.Sub(ar.StartedAt).Truncate(time.Second).String(),
		}})
	}
	if ar.Status == StatusPending && !ar.Slot.IsZero() && now.Sub(ar.Slot) > effectiveGrace {
		findings = append(findings, Finding{JobID: jobID, Condition: ConditionPendingPastGrace, Severity: SeverityWarn, Detail: map[string]string{
			"run_id": ar.RunID, "status": ar.Status, "slot": FormatUTCTime(ar.Slot),
			"grace": FormatDuration(effectiveGrace), "overdue_by": now.Sub(ar.Slot).Truncate(time.Second).String(),
		}})
	}
	return findings
}

func singleFinding(jobID, cond, severity string, detail map[string]string) []Finding {
	return []Finding{{JobID: jobID, Condition: cond, Severity: severity, Detail: detail}}
}

func inspectJobTarget(ctx context.Context, def Definition, targetMode, targetSession string, inspect SessionInspector) ([]Finding, error) {
	if host, isRemote := remoteHostForRef(targetSession); isRemote {
		return singleFinding(def.ID, ConditionTargetNotCheckableOffline, SeverityInfo, map[string]string{"target_session": targetSession, "host": host}), nil
	}
	if inspect == nil {
		return singleFinding(def.ID, ConditionSessionCheckUnavailable, SeverityInfo, map[string]string{"target_session": targetSession, "reason": "no_state_dir"}), nil
	}
	info, err := inspect(ctx, targetSession)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return singleFinding(def.ID, ConditionSessionCheckUnavailable, SeverityWarn, map[string]string{
			"target_session": targetSession, "reason": "inspect_error", "error": err.Error(),
		}), nil
	}
	if info.RemoteHost != "" {
		return singleFinding(def.ID, ConditionTargetNotCheckableOffline, SeverityInfo, map[string]string{"target_session": targetSession, "host": info.RemoteHost}), nil
	}
	if !info.Exists {
		cond, sev := ConditionExplicitSessionMissing, SeverityFail
		if targetMode == SessionSticky {
			cond, sev = ConditionStickySessionGone, SeverityWarn
		}
		return singleFinding(def.ID, cond, sev, map[string]string{"target_session": targetSession}), nil
	}
	if !info.HasMeta {
		if info.MetaError != "" {
			return singleFinding(def.ID, ConditionSessionCheckUnavailable, SeverityWarn, map[string]string{
				"target_session": targetSession, "reason": "meta_unreadable", "error": info.MetaError,
			}), nil
		}
		return nil, nil
	}
	drift := map[string]string{"target_session": targetSession}
	if defCWD, sessCWD := strings.TrimSpace(def.CWD), strings.TrimSpace(info.CWD); defCWD != "" && sessCWD != "" &&
		identifier.ResolveClean(defCWD) != identifier.ResolveClean(sessCWD) {
		drift["cwd"] = "file=" + identifier.ResolveClean(defCWD) + " session=" + identifier.ResolveClean(sessCWD)
	}
	if defModel, sessModel := strings.TrimSpace(def.Model), strings.TrimSpace(info.Model); defModel != "" && sessModel != "" && !modelsMatch(defModel, info.ProfileID, sessModel) {
		drift["model"] = "file=" + defModel + " session=" + formatSessionModel(info.ProfileID, sessModel)
	}
	if defSandbox := strings.TrimSpace(def.Sandbox); defSandbox != "" {
		if sessSandbox := cmp.Or(strings.TrimSpace(info.Sandbox), SandboxOff); defSandbox != sessSandbox {
			drift["sandbox"] = "file=" + defSandbox + " session=" + sessSandbox
		}
	}
	if len(drift) == 1 {
		return nil, nil
	}
	return singleFinding(def.ID, ConditionTargetDrift, SeverityWarn, drift), nil
}

func formatSessionModel(profileID, model string) string {
	profileID, model = strings.TrimSpace(profileID), strings.TrimSpace(model)
	if profileID == "" || strings.Contains(model, "/") {
		return model
	}
	return profileID + "/" + model
}

func modelsMatch(defModel, profileID, sessModel string) bool {
	if defModel == sessModel {
		return true
	}
	if formatted := formatSessionModel(profileID, sessModel); formatted == defModel {
		return true
	}
	if _, bare, ok := strings.Cut(defModel, "/"); ok && strings.TrimSpace(profileID) == "" {
		return bare == sessModel
	}
	return false
}

func computeDoctorNextFire(schedulesDir string, def Definition, js *JobState, effectivelyEnabled bool, now time.Time) (nextFire, overdueSlot time.Time) {
	cron, err := ParseCron(def.Cron)
	if err != nil {
		return time.Time{}, time.Time{}
	}
	loc, err := time.LoadLocation(def.Timezone)
	if err != nil {
		return time.Time{}, time.Time{}
	}
	var fileMtime time.Time
	if info, statErr := os.Stat(filepath.Join(schedulesDir, def.ID+".toml")); statErr == nil {
		fileMtime = info.ModTime().UTC()
	}
	anchor := jobSlotAnchor(def.CreatedAt, fileMtime, js, now)
	if effectivelyEnabled {
		if slots, _ := cron.Occurrences(anchor, now, loc, 1); len(slots) > 0 {
			if now.Sub(slots[0]) > def.Grace {
				return cron.Next(maxTime(now, anchor), loc), slots[0]
			}
			return slots[0], time.Time{}
		}
	}
	return cron.Next(maxTime(now, anchor), loc), time.Time{}
}

func resolveJobTarget(def Definition, js *JobState) (mode, sessionRef string) {
	switch def.Session {
	case SessionSticky:
		if js != nil {
			sessionRef = strings.TrimSpace(js.TargetSession)
		}
		return SessionSticky, sessionRef
	case SessionFresh:
		return SessionFresh, ""
	default:
		return "explicit", strings.TrimSpace(def.Session)
	}
}

func remoteHostForRef(ref string) (string, bool) {
	parsed, err := appwire.ParseRef(ref)
	if err != nil || parsed.SourceID == appwire.LocalSourceID {
		return "", false
	}
	return parsed.SourceID, true
}
