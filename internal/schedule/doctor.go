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
	ConditionTargetCWDDiffers          = "target_cwd_differs"
	ConditionTargetModelDiffers        = "target_model_differs"
	ConditionTargetSandboxDiffers      = "target_sandbox_differs"
	ConditionTargetNotCheckableOffline = "target_not_checkable_offline"
	ConditionSessionCheckUnavailable   = "session_check_unavailable"
	ConditionPausedByFailStreak        = "paused_by_fail_streak"
	ConditionStateVersionMismatch      = "state_version_mismatch"
	ConditionTOMLParseError            = "toml_parse_error"
	ConditionDuplicateDeclarationKey   = "duplicate_declaration_key"
	ConditionOrphanStateEntry          = "orphan_state_entry"
	ConditionStateCorrupt              = "state_corrupt"
	ConditionStateUnreadable           = "state_unreadable"
)

// Finding severity levels.
const (
	SeverityInfo = "info"
	SeverityWarn = "warn"
	SeverityFail = "fail"
)

// SessionInfo is the read-only local session inspection snapshot consumed by
// Doctor to check session existence and file-vs-session setting drift.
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
// modifying any files on disk.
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

// Doctor inspects the schedules directory and state.json read-only and emits
// one machine-checkable Finding per job summary and per detected health or
// integrity condition. It never writes to disk.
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
	slices.SortFunc(defs, func(a, b Definition) int {
		return strings.Compare(a.ID, b.ID)
	})

	statePath := filepath.Join(schedulesDir, "state.json")
	st, roErr := LoadState(statePath)

	findings := []Finding{}

	if roErr != nil {
		cond := ConditionStateUnreadable
		detail := map[string]string{
			"path":  statePath,
			"error": roErr.Error(),
		}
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

	claimedDeclKey := make(map[string]string, len(defs))
	loadedIDs := make(map[string]bool, len(defs))
	for _, def := range defs {
		loadedIDs[def.ID] = true
		if def.DeclarationKey != "" {
			claimedDeclKey[def.DeclarationKey] = def.ID
		}
	}

	fileErrIDs := make(map[string]bool, len(fileErrs))
	for _, fe := range fileErrs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		jobID := strings.TrimSuffix(filepath.Base(fe.Path), ".toml")
		fileErrIDs[jobID] = true
		detail := map[string]string{"path": fe.Path, "error": fe.Err.Error()}
		cond := ConditionTOMLParseError
		if errors.Is(fe.Err, ErrDuplicateDeclarationKey) {
			cond = ConditionDuplicateDeclarationKey
			if dupErr, ok := errors.AsType[duplicateDeclarationKeyError](fe.Err); ok {
				setNonEmpty(detail, "declaration_key", dupErr.key)
				owner := claimedDeclKey[dupErr.key]
				if owner == "" && dupErr.claimedBy != "" {
					owner = strings.TrimSuffix(dupErr.claimedBy, ".toml")
				}
				setNonEmpty(detail, "claimed_by", owner)
			}
		} else if fe.RootEnabled != nil {
			detail["root_enabled"] = strconv.FormatBool(*fe.RootEnabled)
		}
		findings = append(findings, Finding{JobID: jobID, Condition: cond, Severity: SeverityFail, Detail: detail})
	}

	for _, def := range defs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		js := st.Jobs[def.ID]
		jobFindings, err := inspectJob(ctx, schedulesDir, def, js, roErr != nil, now, in.InspectSession)
		if err != nil {
			return nil, err
		}
		findings = append(findings, jobFindings...)
	}

	for _, jobID := range sortedKeys(fileErrIDs) {
		if loadedIDs[jobID] {
			continue
		}
		if js := st.Jobs[jobID]; js != nil && js.ActiveRun != nil {
			findings = append(findings, inspectActiveRun(jobID, js.ActiveRun, DefaultGrace, DefaultMaxRun, now)...)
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
		js := st.Jobs[jobID]
		detail := map[string]string{
			"path": statePath,
		}
		if js != nil {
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

	summaryDetail := map[string]string{
		"name":        def.Name,
		"enabled":     strconv.FormatBool(def.Enabled),
		"cron":        def.Cron,
		"timezone":    def.Timezone,
		"target_mode": targetMode,
	}
	setNonEmpty(summaryDetail, "target_session", targetSession)
	if effectivelyEnabled {
		setNonEmpty(summaryDetail, "next_fire", FormatUTCTime(nextFire))
	}
	if js != nil {
		setNonEmpty(summaryDetail, "paused_by", js.PausedBy)
		if js.ActiveRun != nil {
			summaryDetail["active_run_id"] = js.ActiveRun.RunID
			summaryDetail["active_run_status"] = js.ActiveRun.Status
		}
		if len(js.Runs) > 0 {
			last := js.Runs[0]
			summaryDetail["last_run_id"] = last.RunID
			summaryDetail["last_run_status"] = last.Status
			setNonEmpty(summaryDetail, "last_run_reason", last.Reason)
			setNonEmpty(summaryDetail, "last_run_slot", FormatUTCTime(last.Slot))
			setNonEmpty(summaryDetail, "last_run_ended_at", FormatUTCTime(last.EndedAt))
		}
	}
	findings = append(findings, Finding{JobID: def.ID, Condition: ConditionJobSummary, Severity: SeverityInfo, Detail: summaryDetail})

	// When state.json could not be decoded and yielded no entry for this job,
	// last_slot and pause state are unknown; skip overdue checks rather than
	// fabricating them from unreadable state.
	if effectivelyEnabled && (!stateReadOnly || js != nil) && !overdueSlot.IsZero() {
		findings = append(findings, Finding{JobID: def.ID, Condition: ConditionNextFirePastGrace, Severity: SeverityWarn, Detail: map[string]string{
			"next_fire": FormatUTCTime(overdueSlot), "grace": FormatDuration(def.Grace), "overdue_by": now.Sub(overdueSlot).Truncate(time.Second).String(),
		}})
	}

	if js != nil && js.ActiveRun != nil {
		findings = append(findings, inspectActiveRun(def.ID, js.ActiveRun, def.Grace, def.MaxRun, now)...)
	}

	if js != nil && js.PausedBy == PausedByFailStreak {
		detail := map[string]string{"paused_by": js.PausedBy, "fail_streak": strconv.Itoa(js.FailStreak)}
		setNonEmpty(detail, "repair_error", js.RepairError)
		if js.RepairsTotal > 0 {
			detail["repairs_total"] = strconv.Itoa(js.RepairsTotal)
		}
		setNonEmpty(detail, "repair_sent_at", FormatUTCTime(js.RepairSentAt))
		findings = append(findings, Finding{JobID: def.ID, Condition: ConditionPausedByFailStreak, Severity: SeverityFail, Detail: detail})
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
			"run_id":     ar.RunID,
			"status":     ar.Status,
			"started_at": FormatUTCTime(ar.StartedAt),
			"max_run":    FormatDuration(effectiveMaxRun),
			"elapsed":    now.Sub(ar.StartedAt).Truncate(time.Second).String(),
		}})
	}
	if (ar.Status == StatusPending || ar.Status == StatusClaimed) && !ar.Slot.IsZero() && now.Sub(ar.Slot) > effectiveGrace {
		findings = append(findings, Finding{JobID: jobID, Condition: ConditionPendingPastGrace, Severity: SeverityWarn, Detail: map[string]string{
			"run_id":     ar.RunID,
			"status":     ar.Status,
			"slot":       FormatUTCTime(ar.Slot),
			"grace":      FormatDuration(effectiveGrace),
			"overdue_by": now.Sub(ar.Slot).Truncate(time.Second).String(),
		}})
	}
	return findings
}

func singleFinding(jobID, cond, severity string, detail map[string]string) []Finding {
	return []Finding{{JobID: jobID, Condition: cond, Severity: severity, Detail: detail}}
}

func inspectJobTarget(ctx context.Context, def Definition, targetMode, targetSession string, inspect SessionInspector) ([]Finding, error) {
	if host, isRemote := remoteHostForRef(targetSession); isRemote {
		return singleFinding(def.ID, ConditionTargetNotCheckableOffline, SeverityInfo, map[string]string{
			"target_session": targetSession,
			"host":           host,
		}), nil
	}

	if inspect == nil {
		return singleFinding(def.ID, ConditionSessionCheckUnavailable, SeverityInfo, map[string]string{
			"target_session": targetSession,
			"reason":         "no_state_dir",
		}), nil
	}

	info, err := inspect(ctx, targetSession)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return singleFinding(def.ID, ConditionSessionCheckUnavailable, SeverityWarn, map[string]string{
			"target_session": targetSession,
			"reason":         "inspect_error",
			"error":          err.Error(),
		}), nil
	}

	if info.RemoteHost != "" {
		return singleFinding(def.ID, ConditionTargetNotCheckableOffline, SeverityInfo, map[string]string{
			"target_session": targetSession,
			"host":           info.RemoteHost,
		}), nil
	}

	if !info.Exists {
		cond := ConditionExplicitSessionMissing
		sev := SeverityFail
		if targetMode == SessionSticky {
			cond = ConditionStickySessionGone
			sev = SeverityWarn
		}
		return singleFinding(def.ID, cond, sev, map[string]string{"target_session": targetSession}), nil
	}

	if !info.HasMeta {
		if info.MetaError != "" {
			return singleFinding(def.ID, ConditionSessionCheckUnavailable, SeverityWarn, map[string]string{
				"target_session": targetSession,
				"reason":         "meta_unreadable",
				"error":          info.MetaError,
			}), nil
		}
		return nil, nil
	}

	var findings []Finding
	addDrift := func(cond, field, fileVal, sessVal string) {
		findings = append(findings, Finding{
			JobID:     def.ID,
			Condition: cond,
			Severity:  SeverityWarn,
			Detail: map[string]string{
				"target_session": targetSession,
				"field":          field,
				"file":           fileVal,
				"session":        sessVal,
			},
		})
	}
	if defCWD := strings.TrimSpace(def.CWD); defCWD != "" {
		if sessCWD := strings.TrimSpace(info.CWD); sessCWD != "" {
			if cleanFile, cleanSess := identifier.ResolveClean(defCWD), identifier.ResolveClean(sessCWD); cleanFile != cleanSess {
				addDrift(ConditionTargetCWDDiffers, "cwd", cleanFile, cleanSess)
			}
		}
	}
	if defModel := strings.TrimSpace(def.Model); defModel != "" && (strings.TrimSpace(info.Model) != "" || strings.TrimSpace(info.ProfileID) != "") {
		if !modelsMatch(defModel, info.ProfileID, info.Model) {
			addDrift(ConditionTargetModelDiffers, "model", defModel, formatSessionModel(info.ProfileID, info.Model))
		}
	}
	if defSandbox := strings.TrimSpace(def.Sandbox); defSandbox != "" {
		if sessSandbox := cmp.Or(strings.TrimSpace(info.Sandbox), SandboxOff); defSandbox != sessSandbox {
			addDrift(ConditionTargetSandboxDiffers, "sandbox", defSandbox, sessSandbox)
		}
	}

	return findings, nil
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
			latest := slots[0]
			if now.Sub(latest) > def.Grace {
				return cron.Next(maxTime(now, anchor), loc), latest
			}
			return latest, time.Time{}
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
	if err != nil {
		return "", false
	}
	if parsed.SourceID == appwire.LocalSourceID {
		return "", false
	}
	return parsed.SourceID, true
}

func modelsMatch(defModel, profileID, sessionModel string) bool {
	defModel = strings.TrimSpace(defModel)
	profileID = strings.TrimSpace(profileID)
	sessionModel = strings.TrimSpace(sessionModel)
	if defModel == sessionModel {
		return true
	}
	provider, model, hasSlash := strings.Cut(defModel, "/")
	if !hasSlash || profileID == "" {
		return false
	}
	return strings.EqualFold(provider, profileID) && model == sessionModel
}

func formatSessionModel(profileID, sessionModel string) string {
	profileID = strings.TrimSpace(profileID)
	sessionModel = strings.TrimSpace(sessionModel)
	if profileID == "" {
		return sessionModel
	}
	if sessionModel == "" {
		return profileID
	}
	if len(sessionModel) > len(profileID) && strings.EqualFold(sessionModel[:len(profileID)], profileID) && sessionModel[len(profileID)] == '/' {
		return sessionModel
	}
	return strings.ToLower(profileID) + "/" + sessionModel
}
