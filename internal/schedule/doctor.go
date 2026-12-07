package schedule

import (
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
		switch {
		case errors.Is(roErr, ErrUnsupportedVersion):
			findings = append(findings, Finding{
				Condition: ConditionStateVersionMismatch,
				Severity:  SeverityFail,
				Detail: map[string]string{
					"path":             statePath,
					"version":          strconv.Itoa(st.Version),
					"expected_version": strconv.Itoa(StateVersion),
					"read_only":        "true",
					"error":            roErr.Error(),
				},
			})
		case errors.Is(roErr, ErrCorruptState):
			findings = append(findings, Finding{
				Condition: ConditionStateCorrupt,
				Severity:  SeverityFail,
				Detail: map[string]string{
					"path":  statePath,
					"error": roErr.Error(),
				},
			})
		default:
			findings = append(findings, Finding{
				Condition: ConditionStateUnreadable,
				Severity:  SeverityFail,
				Detail: map[string]string{
					"path":  statePath,
					"error": roErr.Error(),
				},
			})
		}
	}

	claimedDeclKey := make(map[string]string, len(defs))
	loadedIDs := make(map[string]bool, len(defs))
	for _, def := range defs {
		loadedIDs[def.ID] = true
		if def.DeclarationKey != "" {
			claimedDeclKey[def.DeclarationKey] = def.ID
		}
	}

	for _, fe := range fileErrs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		jobID := strings.TrimSuffix(filepath.Base(fe.Path), ".toml")
		// LoadDir reports duplicate declaration_key errors without a sentinel;
		// re-loading the single file distinguishes a valid file rejected only
		// for duplicating another job's declaration_key from a TOML error.
		if singleDef, singleErr := LoadDefinition(fe.Path); singleErr == nil && singleDef.DeclarationKey != "" {
			detail := map[string]string{
				"path":            fe.Path,
				"declaration_key": singleDef.DeclarationKey,
				"error":           fe.Err.Error(),
			}
			if owner := claimedDeclKey[singleDef.DeclarationKey]; owner != "" {
				detail["claimed_by"] = owner
			}
			findings = append(findings, Finding{
				JobID:     singleDef.ID,
				Condition: ConditionDuplicateDeclarationKey,
				Severity:  SeverityFail,
				Detail:    detail,
			})
			continue
		}
		detail := map[string]string{
			"path":  fe.Path,
			"error": fe.Err.Error(),
		}
		if fe.RootEnabled != nil {
			detail["root_enabled"] = strconv.FormatBool(*fe.RootEnabled)
		}
		findings = append(findings, Finding{
			JobID:     jobID,
			Condition: ConditionTOMLParseError,
			Severity:  SeverityFail,
			Detail:    detail,
		})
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
		findings = append(findings, Finding{
			JobID:     jobID,
			Condition: ConditionOrphanStateEntry,
			Severity:  SeverityWarn,
			Detail:    detail,
		})
	}

	return findings, nil
}

func inspectJob(ctx context.Context, schedulesDir string, def Definition, js *JobState, stateReadOnly bool, now time.Time, inspect SessionInspector) ([]Finding, error) {
	var findings []Finding

	nextFire := computeNextFire(schedulesDir, def, js, now)
	targetMode, targetSession := resolveJobTarget(def, js)

	summaryDetail := map[string]string{
		"name":        def.Name,
		"enabled":     strconv.FormatBool(def.Enabled),
		"cron":        def.Cron,
		"timezone":    def.Timezone,
		"target_mode": targetMode,
	}
	if targetSession != "" {
		summaryDetail["target_session"] = targetSession
	}
	if !nextFire.IsZero() {
		summaryDetail["next_fire"] = formatUTCTime(nextFire)
	}
	if js != nil && js.PausedBy != "" {
		summaryDetail["paused_by"] = js.PausedBy
	}
	if js != nil && js.ActiveRun != nil {
		summaryDetail["active_run_id"] = js.ActiveRun.RunID
		summaryDetail["active_run_status"] = js.ActiveRun.Status
	}
	if js != nil && len(js.Runs) > 0 {
		last := js.Runs[0]
		summaryDetail["last_run_id"] = last.RunID
		summaryDetail["last_run_status"] = last.Status
		if last.Reason != "" {
			summaryDetail["last_run_reason"] = last.Reason
		}
		if !last.Slot.IsZero() {
			summaryDetail["last_run_slot"] = formatUTCTime(last.Slot)
		}
		if !last.EndedAt.IsZero() {
			summaryDetail["last_run_ended_at"] = formatUTCTime(last.EndedAt)
		}
	}
	findings = append(findings, Finding{
		JobID:     def.ID,
		Condition: ConditionJobSummary,
		Severity:  SeverityInfo,
		Detail:    summaryDetail,
	})

	effectivelyEnabled := def.Enabled && (js == nil || js.PausedBy == "")
	// When state.json could not be decoded and yielded no entry for this job,
	// last_slot and pause state are unknown; skip overdue checks rather than
	// fabricating them from unreadable state.
	if effectivelyEnabled && (!stateReadOnly || js != nil) && !nextFire.IsZero() && now.Sub(nextFire) > def.Grace {
		findings = append(findings, Finding{
			JobID:     def.ID,
			Condition: ConditionNextFirePastGrace,
			Severity:  SeverityWarn,
			Detail: map[string]string{
				"next_fire":  formatUTCTime(nextFire),
				"grace":      formatDuration(def.Grace),
				"overdue_by": now.Sub(nextFire).Truncate(time.Second).String(),
			},
		})
	}

	if js != nil && js.ActiveRun != nil {
		ar := js.ActiveRun
		if ar.Status == StatusRunning && !ar.StartedAt.IsZero() && now.Sub(ar.StartedAt) > def.MaxRun {
			findings = append(findings, Finding{
				JobID:     def.ID,
				Condition: ConditionRunPastMaxRun,
				Severity:  SeverityWarn,
				Detail: map[string]string{
					"run_id":     ar.RunID,
					"status":     ar.Status,
					"started_at": formatUTCTime(ar.StartedAt),
					"max_run":    formatDuration(def.MaxRun),
					"elapsed":    now.Sub(ar.StartedAt).Truncate(time.Second).String(),
				},
			})
		}
		if ar.Status == StatusPending && !ar.Slot.IsZero() && now.Sub(ar.Slot) > def.Grace {
			findings = append(findings, Finding{
				JobID:     def.ID,
				Condition: ConditionPendingPastGrace,
				Severity:  SeverityWarn,
				Detail: map[string]string{
					"run_id":     ar.RunID,
					"status":     ar.Status,
					"slot":       formatUTCTime(ar.Slot),
					"grace":      formatDuration(def.Grace),
					"overdue_by": now.Sub(ar.Slot).Truncate(time.Second).String(),
				},
			})
		}
	}

	if js != nil && js.PausedBy == PausedByFailStreak {
		detail := map[string]string{
			"paused_by":   js.PausedBy,
			"fail_streak": strconv.Itoa(js.FailStreak),
		}
		if js.RepairError != "" {
			detail["repair_error"] = js.RepairError
		}
		if js.RepairsTotal > 0 {
			detail["repairs_total"] = strconv.Itoa(js.RepairsTotal)
		}
		if !js.RepairSentAt.IsZero() {
			detail["repair_sent_at"] = formatUTCTime(js.RepairSentAt)
		}
		findings = append(findings, Finding{
			JobID:     def.ID,
			Condition: ConditionPausedByFailStreak,
			Severity:  SeverityFail,
			Detail:    detail,
		})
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

func inspectJobTarget(ctx context.Context, def Definition, targetMode, targetSession string, inspect SessionInspector) ([]Finding, error) {
	if host, isRemote := remoteHostForRef(targetSession); isRemote {
		return []Finding{{
			JobID:     def.ID,
			Condition: ConditionTargetNotCheckableOffline,
			Severity:  SeverityInfo,
			Detail: map[string]string{
				"target_session": targetSession,
				"host":           host,
			},
		}}, nil
	}

	if inspect == nil {
		return []Finding{{
			JobID:     def.ID,
			Condition: ConditionSessionCheckUnavailable,
			Severity:  SeverityInfo,
			Detail: map[string]string{
				"target_session": targetSession,
				"reason":         "no_state_dir",
			},
		}}, nil
	}

	info, err := inspect(ctx, targetSession)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return []Finding{{
			JobID:     def.ID,
			Condition: ConditionSessionCheckUnavailable,
			Severity:  SeverityWarn,
			Detail: map[string]string{
				"target_session": targetSession,
				"reason":         "inspect_error",
				"error":          err.Error(),
			},
		}}, nil
	}

	if info.RemoteHost != "" {
		return []Finding{{
			JobID:     def.ID,
			Condition: ConditionTargetNotCheckableOffline,
			Severity:  SeverityInfo,
			Detail: map[string]string{
				"target_session": targetSession,
				"host":           info.RemoteHost,
			},
		}}, nil
	}

	if !info.Exists {
		cond := ConditionExplicitSessionMissing
		sev := SeverityFail
		if targetMode == SessionSticky {
			cond = ConditionStickySessionGone
			sev = SeverityWarn
		}
		return []Finding{{
			JobID:     def.ID,
			Condition: cond,
			Severity:  sev,
			Detail: map[string]string{
				"target_session": targetSession,
			},
		}}, nil
	}

	if !info.HasMeta {
		if info.MetaError != "" {
			return []Finding{{
				JobID:     def.ID,
				Condition: ConditionSessionCheckUnavailable,
				Severity:  SeverityWarn,
				Detail: map[string]string{
					"target_session": targetSession,
					"reason":         "meta_unreadable",
					"error":          info.MetaError,
				},
			}}, nil
		}
		return nil, nil
	}

	var findings []Finding
	if defCWD := strings.TrimSpace(def.CWD); defCWD != "" {
		if sessCWD := strings.TrimSpace(info.CWD); sessCWD != "" {
			cleanFile := filepath.Clean(defCWD)
			cleanSess := filepath.Clean(sessCWD)
			if cleanFile != cleanSess {
				findings = append(findings, Finding{
					JobID:     def.ID,
					Condition: ConditionTargetCWDDiffers,
					Severity:  SeverityWarn,
					Detail: map[string]string{
						"target_session": targetSession,
						"field":          "cwd",
						"file":           cleanFile,
						"session":        cleanSess,
					},
				})
			}
		}
	}

	if defModel := strings.TrimSpace(def.Model); defModel != "" && (strings.TrimSpace(info.Model) != "" || strings.TrimSpace(info.ProfileID) != "") {
		if !modelsMatch(defModel, info.ProfileID, info.Model) {
			findings = append(findings, Finding{
				JobID:     def.ID,
				Condition: ConditionTargetModelDiffers,
				Severity:  SeverityWarn,
				Detail: map[string]string{
					"target_session": targetSession,
					"field":          "model",
					"file":           defModel,
					"session":        formatSessionModel(info.ProfileID, info.Model),
				},
			})
		}
	}

	if defSandbox := strings.TrimSpace(def.Sandbox); defSandbox != "" {
		sessSandbox := strings.TrimSpace(info.Sandbox)
		if sessSandbox == "" {
			sessSandbox = SandboxOff
		}
		if defSandbox != sessSandbox {
			findings = append(findings, Finding{
				JobID:     def.ID,
				Condition: ConditionTargetSandboxDiffers,
				Severity:  SeverityWarn,
				Detail: map[string]string{
					"target_session": targetSession,
					"field":          "sandbox",
					"file":           defSandbox,
					"session":        sessSandbox,
				},
			})
		}
	}

	return findings, nil
}

func computeNextFire(schedulesDir string, def Definition, js *JobState, now time.Time) time.Time {
	cron, err := ParseCron(def.Cron)
	if err != nil {
		return time.Time{}
	}
	loc, err := time.LoadLocation(def.Timezone)
	if err != nil {
		return time.Time{}
	}

	var fileMtime time.Time
	if info, statErr := os.Stat(filepath.Join(schedulesDir, def.ID+".toml")); statErr == nil {
		fileMtime = info.ModTime().UTC()
	}
	after := maxTime(def.CreatedAt, fileMtime)
	if js != nil && !js.LastSlot.IsZero() {
		after = js.LastSlot
	}
	if after.IsZero() {
		after = now
	}
	return cron.Next(after, loc)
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
