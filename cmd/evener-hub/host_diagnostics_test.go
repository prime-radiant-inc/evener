package hub

// Tests for the canonical host error classifier and its hub wiring.
// The classifier's output is a closed Code plus concise Summary and verbatim
// Detail, so every assertion here is on the vocabulary, the byte bound, and
// UTF-8 validity — never on the human-readable Summary's wording.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
)

// TestClassifyHostError pins every error class the wire vocabulary maps onto.
func TestClassifyHostError(t *testing.T) {
	const runningPath = "/home/ops/.local/bin/evener"
	absoluteMismatch := &sshconn.ExecutableMismatchError{
		Host:                   "m4",
		RunningPath:            runningPath,
		ResolvedRunningPath:    "/home/ops/.local/share/evener/bin/evener",
		ConfiguredPath:         "/opt/evener/bin/evener",
		ResolvedConfiguredPath: "/opt/evener/bin/evener",
	}
	managedBackingMismatch := &sshconn.ExecutableMismatchError{
		Host:                   "m4",
		RunningPath:            "/home/ops/.local/share/evener/bin/evener",
		ResolvedRunningPath:    "/home/ops/.local/share/evener/bin/evener",
		ConfiguredPath:         "/opt/evener/bin/evener",
		ResolvedConfiguredPath: "/opt/evener/bin/evener",
	}
	nonUTF8Mismatch := &sshconn.ExecutableMismatchError{
		Host:                   "m4",
		RunningPath:            "/opt/\xff/evener",
		ResolvedRunningPath:    "/opt/\xff/evener",
		ConfiguredPath:         "/opt/evener/bin/evener",
		ResolvedConfiguredPath: "/opt/evener/bin/evener",
	}
	relativeMismatch := &sshconn.ExecutableMismatchError{
		Host:                   "m4",
		RunningPath:            "evener",
		ConfiguredPath:         "/opt/evener/bin/evener",
		ResolvedConfiguredPath: "/opt/evener/bin/evener",
	}
	customBasenameMismatch := &sshconn.ExecutableMismatchError{
		Host:                   "m4",
		RunningPath:            "/opt/custom/evener-hub",
		ResolvedRunningPath:    "/opt/custom/evener-hub",
		ConfiguredPath:         "/opt/evener/bin/evener",
		ResolvedConfiguredPath: "/opt/evener/bin/evener",
	}
	// The executable mismatch travels wrapped in ErrRestart at the restart
	// boundary (sshconn/version.go), so the classifier must prefer the typed
	// mismatch over the restart sentinel.
	restartWrappedMismatch := fmt.Errorf("%w: %w", sshconn.ErrRestart, absoluteMismatch)

	cases := []struct {
		name           string
		err            error
		code           string
		healKind       string
		healTargetPath string
	}{
		{
			name:           "executable mismatch with an absolute adoptable evener path",
			err:            restartWrappedMismatch,
			code:           appwire.HostDiagnosticCodeEvenerPathMismatch,
			healKind:       appwire.HostHealKindAdoptRunningPath,
			healTargetPath: runningPath,
		},
		{
			name:     "executable mismatch with a relative running path falls back to edit-host",
			err:      relativeMismatch,
			code:     appwire.HostDiagnosticCodeEvenerPathMismatch,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name:     "executable mismatch with custom non-evener basename never offers un-deployable adopt-running-path",
			err:      customBasenameMismatch,
			code:     appwire.HostDiagnosticCodeEvenerPathMismatch,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name:     "executable mismatch running directly from managed share/evener/bin/evener falls back to edit-host",
			err:      managedBackingMismatch,
			code:     appwire.HostDiagnosticCodeEvenerPathMismatch,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name:     "executable mismatch with invalid UTF-8 running path falls back to edit-host",
			err:      nonUTF8Mismatch,
			code:     appwire.HostDiagnosticCodeEvenerPathMismatch,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name: "pending launch drift wraps the version mismatch",
			err: fmt.Errorf("%w: %w: host %q executable reports %q, pending launch requires %q",
				sshconn.ErrPendingLaunchDrift, sshconn.ErrVersionMismatch, "m4", "v9.9.9", "v1.2.3"),
			code: appwire.HostDiagnosticCodeRestartFailed,
		},
		{
			name: "installer moved-channel version mismatch",
			err:  fmt.Errorf("%w: host %q installer installed version %q", sshconn.ErrVersionMismatch, "m4", "v9.9.9"),
			code: appwire.HostDiagnosticCodeSnapshotChannelMoved,
		},
		{
			name:     "controller binary changed on disk",
			err:      fmt.Errorf("%w: %w", sshconn.ErrRestart, sshconn.ErrControllerRestartRequired),
			code:     appwire.HostDiagnosticCodeControllerRestartRequired,
			healKind: appwire.HostHealKindRestartController,
		},
		{
			name:     "endpoint migration",
			err:      fmt.Errorf("%w: %w", sshconn.ErrRestart, sshconn.ErrEndpointMigration),
			code:     appwire.HostDiagnosticCodeOldRemoteBinary,
			healKind: appwire.HostHealKindUpgradeLegacyBinary,
		},
		{
			name:     "plan handler absent",
			err:      fmt.Errorf("probing the running state: %w", PlanHandlerAbsentError{}),
			code:     appwire.HostDiagnosticCodeOldRemoteBinary,
			healKind: appwire.HostHealKindUpgradeLegacyBinary,
		},
		{
			name:     "launch contract not satisfied",
			err:      fmt.Errorf("%w: api-log", sshconn.ErrLaunchContract),
			code:     appwire.HostDiagnosticCodeOldRemoteBinary,
			healKind: appwire.HostHealKindUpgradeLegacyBinary,
		},
		{
			name:     "host protocol newer",
			err:      sshconn.ErrHostProtocolNewer,
			code:     appwire.HostDiagnosticCodeProtocolNewer,
			healKind: appwire.HostHealKindUpdateController,
		},
		{
			name: "host protocol incompatible",
			err:  sshconn.ErrProtocolIncompatible,
			code: appwire.HostDiagnosticCodeProtocolIncompatible,
		},
		{
			name: "unsupported host",
			err:  sshconn.ErrUnsupportedHost,
			code: appwire.HostDiagnosticCodeUnsupportedHost,
		},
		{
			name: "executable missing",
			err:  sshconn.ErrExecutableMissing,
			code: appwire.HostDiagnosticCodeExecutableMissing,
		},
		{
			name:     "unusable host address",
			err:      sshconn.ErrHostAddr,
			code:     appwire.HostDiagnosticCodeInvalidHostConfig,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name:     "unservable run target",
			err:      fmt.Errorf("%w: %q", sshconn.ErrRunTargetUnservable, "/usr/local/bin/evener-dev"),
			code:     appwire.HostDiagnosticCodeInvalidHostConfig,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name: "unparseable preflight output",
			err:  sshconn.ErrPreflightDecode,
			code: appwire.HostDiagnosticCodePreflightFailed,
		},
		{
			name: "controller built from a dirty tree",
			err:  sshconn.ErrControllerDirty,
			code: appwire.HostDiagnosticCodeControllerDirty,
		},
		{
			name: "deploy disabled on the controller",
			err:  sshconn.ErrDeployDisabled,
			code: appwire.HostDiagnosticCodeDeployDisabled,
		},
		{
			name: "controller executable cannot serve the host",
			err:  sshconn.ErrOwnExecutableCannotServe,
			code: appwire.HostDiagnosticCodeCrossPlatformNoSource,
		},
		{
			name: "deploy artifact cannot serve the host",
			err:  sshconn.ErrDeployArtifactUnusable,
			code: appwire.HostDiagnosticCodeDeployFailed,
		},
		{
			name: "stale entry refusal",
			err: appwire.StaleEntry(appwire.StaleEntryBindingHubTOMLFingerprint,
				"stale-entry (hub.toml-fingerprint): the entry changed"),
			code: appwire.HostDiagnosticCodeStaleEntry,
		},
		{
			name: "stale entry wrapped by an operation",
			err: fmt.Errorf("restart refused: %w", appwire.StaleEntry(appwire.StaleEntryBindingGeneration,
				"stale-entry (generation): the entry moved")),
			code: appwire.HostDiagnosticCodeStaleEntry,
		},
		{
			name: "ssh host key verification refused",
			err:  fmt.Errorf("%w: %s", sshconn.ErrSSHStart, "Host key verification failed."),
			code: appwire.HostDiagnosticCodeSSHHostKey,
		},
		{
			name:     "ssh authentication refused",
			err:      fmt.Errorf("%w: %s", sshconn.ErrSSHStart, "Permission denied (publickey)."),
			code:     appwire.HostDiagnosticCodeSSHAuth,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name:     "ssh authentication sentinel refused",
			err:      fmt.Errorf("%w: Too many authentication failures", sshconn.ErrSSHAuth),
			code:     appwire.HostDiagnosticCodeSSHAuth,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name:     "ssh connection refused",
			err:      fmt.Errorf("%w: ssh: connect to host 10.0.0.5 port 22: Connection refused", sshconn.ErrSSHStart),
			code:     appwire.HostDiagnosticCodeSSHUnreachable,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name:     "ssh no route to host",
			err:      fmt.Errorf("%w: ssh: connect to host 10.0.0.5 port 22: No route to host", sshconn.ErrSSHStart),
			code:     appwire.HostDiagnosticCodeSSHUnreachable,
			healKind: appwire.HostHealKindEditHost,
		},
		{
			name: "hub restart failed",
			err:  fmt.Errorf("%w: the new process never reported healthy", sshconn.ErrRestart),
			code: appwire.HostDiagnosticCodeRestartFailed,
		},
		{
			name: "deploy failed",
			err:  fmt.Errorf("%w: the push failed", sshconn.ErrDeploy),
			code: appwire.HostDiagnosticCodeDeployFailed,
		},
		{
			name: "deploy unstamped build verification mismatch",
			err:  fmt.Errorf("%w: host %q still reports version %q, want %q", sshconn.ErrDeployUnstamped, "m5max", "oldsha", "newsha"),
			code: appwire.HostDiagnosticCodeDeployFailed,
		},
		{
			name: "unknown failure",
			err:  errors.New("something entirely unexpected"),
			code: appwire.HostDiagnosticCodeUnknown,
		},
		{
			name: "unknown multiline wrapped command output",
			err:  errors.New("sshconn: run failed: remote command exited\nline 2 stderr\nline 3 stack"),
			code: appwire.HostDiagnosticCodeUnknown,
		},
		{
			name: "unknown failure with a package prefix",
			err:  errors.New("sshconn: dial tcp: i/o timeout"),
			code: appwire.HostDiagnosticCodeUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diag := classifyHostError("m4", tc.err)
			if diag.Code != tc.code {
				t.Fatalf("code = %q, want %q (detail %q)", diag.Code, tc.code, diag.Detail)
			}
			if diag.Summary == "" {
				t.Fatal("diagnostic carries no summary")
			}
			if strings.HasPrefix(diag.Summary, "sshconn:") || strings.HasPrefix(diag.Summary, "run failed:") {
				t.Fatalf("summary %q leaks an internal package prefix", diag.Summary)
			}
			if !utf8.ValidString(diag.Summary) || !utf8.ValidString(diag.Detail) {
				t.Fatalf("diagnostic summary or detail is not valid UTF-8: %q / %q", diag.Summary, diag.Detail)
			}
			if diag.Detail != tc.err.Error() {
				t.Fatalf("detail = %q, want the verbatim error %q", diag.Detail, tc.err.Error())
			}
			gotHealKind := ""
			gotHealTarget := ""
			if diag.Heal != nil {
				gotHealKind = diag.Heal.Kind
				gotHealTarget = diag.Heal.TargetPath
			}
			if gotHealKind != tc.healKind || gotHealTarget != tc.healTargetPath {
				t.Fatalf("heal = (%q, %q), want (%q, %q)", gotHealKind, gotHealTarget, tc.healKind, tc.healTargetPath)
			}
		})
	}

	t.Run("protocol-newer keeps update-controller even when controller binary drifted on disk", func(t *testing.T) {
		tmpDir := t.TempDir()
		launchBin := filepath.Join(tmpDir, "evener")
		if err := os.WriteFile(launchBin, []byte("older-staged-build"), 0o755); err != nil {
			t.Fatal(err)
		}
		prevEntry := hubLaunchEntrypoint
		prevSHA := hubLaunchBinarySHA256
		prevErr := errHubLaunchEntrypoint
		hubLaunchEntrypoint = launchBin
		hubLaunchBinarySHA256 = strings.Repeat("a", 64)
		errHubLaunchEntrypoint = nil
		t.Cleanup(func() {
			hubLaunchEntrypoint = prevEntry
			hubLaunchBinarySHA256 = prevSHA
			errHubLaunchEntrypoint = prevErr
		})
		if !controllerLaunchDrift() {
			t.Fatal("precondition: controllerLaunchDrift() = false, want true for drifted binary")
		}
		diag := classifyHostError("m4", sshconn.ErrHostProtocolNewer)
		if diag.Code != appwire.HostDiagnosticCodeProtocolNewer {
			t.Fatalf("code = %q, want %q", diag.Code, appwire.HostDiagnosticCodeProtocolNewer)
		}
		if diag.Heal == nil || diag.Heal.Kind != appwire.HostHealKindUpdateController {
			t.Fatalf("heal = %+v, want update-controller", diag.Heal)
		}
	})

	// ErrDeployArtifactUnusable and ErrOwnExecutableCannotServe must not share
	// the same summary: an unusable operator-supplied artifact points at
	// -deploy-binary rather than claiming the controller's own build lacks a
	// cross-platform source.
	ownDiag := classifyHostError("m5max", fmt.Errorf("%w: linux/amd64 vs darwin/arm64", sshconn.ErrOwnExecutableCannotServe))
	artDiag := classifyHostError("m5max", fmt.Errorf("%w: -deploy-binary targets linux/arm64, host needs linux/amd64", sshconn.ErrDeployArtifactUnusable))
	if ownDiag.Code != appwire.HostDiagnosticCodeCrossPlatformNoSource {
		t.Fatalf("ErrOwnExecutableCannotServe code = %q, want %q", ownDiag.Code, appwire.HostDiagnosticCodeCrossPlatformNoSource)
	}
	if artDiag.Code != appwire.HostDiagnosticCodeDeployFailed {
		t.Fatalf("ErrDeployArtifactUnusable code = %q, want %q", artDiag.Code, appwire.HostDiagnosticCodeDeployFailed)
	}
	if artDiag.Summary == ownDiag.Summary {
		t.Fatalf("ErrDeployArtifactUnusable summary %q must differ from ErrOwnExecutableCannotServe summary", artDiag.Summary)
	}
	if !strings.Contains(artDiag.Detail, "-deploy-binary") {
		t.Fatalf("ErrDeployArtifactUnusable detail = %q, want verbatim rejection preserved", artDiag.Detail)
	}

	// ErrDeployUnstamped must produce a concise summary distinct from its full
	// wrapped build-verification error and remedy text, which stay in Detail.
	unstampedErr := fmt.Errorf("%w: host %q still reports version %q after this controller deployed its build, want %q; remedy text here",
		sshconn.ErrDeployUnstamped, "flower-garden", "oldsha", "newsha")
	unstampedDiag := classifyHostError("flower-garden", unstampedErr)
	if unstampedDiag.Code != appwire.HostDiagnosticCodeDeployFailed {
		t.Fatalf("ErrDeployUnstamped code = %q, want %q", unstampedDiag.Code, appwire.HostDiagnosticCodeDeployFailed)
	}
	if unstampedDiag.Summary == unstampedDiag.Detail || len(unstampedDiag.Summary) >= len(unstampedDiag.Detail) {
		t.Fatalf("ErrDeployUnstamped summary %q should be more concise than detail %q", unstampedDiag.Summary, unstampedDiag.Detail)
	}

	// Unknown multi-line errors keep only the first line in Summary while
	// preserving all lines verbatim in Detail.
	multiRaw := "sshconn: run failed: remote helper exited\nstderr line two\nstderr line three"
	multiDiag := classifyHostError("m5max", errors.New(multiRaw))
	if strings.Contains(multiDiag.Summary, "\n") || strings.Contains(multiDiag.Summary, "stderr line two") {
		t.Fatalf("multiline unknown summary %q leaked wrapped command output", multiDiag.Summary)
	}
	if multiDiag.Detail != multiRaw {
		t.Fatalf("multiline unknown detail = %q, want verbatim %q", multiDiag.Detail, multiRaw)
	}

	// Unmatched ErrSSHStart command failures (such as pre-endpoint
	// endpoint-inspection failures recorded before Task 5's terminal mapping)
	// get a concise summary naming the failed step while preserving the full
	// transport chain and stderr in Detail.
	sshCmdErr := fmt.Errorf("%w: host %q endpoint inspection: exit status 2: [hub] unexpected arguments: endpoint --json",
		sshconn.ErrSSHStart, "paradise-park")
	sshCmdDiag := classifyHostError("paradise-park", sshCmdErr)
	if strings.Contains(sshCmdDiag.Summary, "ssh channel start failed") ||
		strings.Contains(sshCmdDiag.Summary, "exit status") ||
		strings.Contains(sshCmdDiag.Summary, "[hub]") {
		t.Fatalf("unmatched ErrSSHStart summary %q leaked raw transport/command text", sshCmdDiag.Summary)
	}
	if sshCmdDiag.Detail != sshCmdErr.Error() {
		t.Fatalf("unmatched ErrSSHStart detail = %q, want verbatim %q", sshCmdDiag.Detail, sshCmdErr.Error())
	}
}

// TestClassifyHostErrorTruncatesOversizedDetailUTF8Safely is the review-focus
// case: a raw error larger than the store's message bound must be cut on a
// rune boundary, stay within the bound, and still persist into the store.
func TestClassifyHostErrorTruncatesOversizedDetailUTF8Safely(t *testing.T) {
	oversized := strings.Repeat("é", hostops.MaxOperationMessageBytes)
	err := errors.New(oversized)
	diag := classifyHostError("m4", err)

	if len(diag.Detail) > hostops.MaxOperationMessageBytes {
		t.Fatalf("detail is %d bytes, over the %d-byte bound", len(diag.Detail), hostops.MaxOperationMessageBytes)
	}
	if len(diag.Summary) > hostops.MaxOperationMessageBytes {
		t.Fatalf("summary is %d bytes, over the %d-byte bound", len(diag.Summary), hostops.MaxOperationMessageBytes)
	}
	if !utf8.ValidString(diag.Detail) {
		t.Fatal("truncated detail is not valid UTF-8")
	}
	if !utf8.ValidString(diag.Summary) {
		t.Fatal("truncated summary is not valid UTF-8")
	}
	if diag.Detail == oversized {
		t.Fatal("oversized detail was not truncated")
	}
	if diag.Code != appwire.HostDiagnosticCodeUnknown {
		t.Fatalf("code = %q, want %q", diag.Code, appwire.HostDiagnosticCodeUnknown)
	}

	entry := deployTestHost()
	entry.Generation = 1
	entry.IncarnationID = "inc-truncation"
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
	record := seedDiagnosticOperation(t, store, entry, "op-truncation")

	m.recordTerminalDiagnostic(record.ID, hostops.StateFailed, false, diag.Summary, &diag)
	stored, ok := store.Record(record.ID)
	if !ok {
		t.Fatalf("store lost record %q", record.ID)
	}
	if stored.Result == nil || stored.Result.Diagnostic == nil {
		t.Fatalf("stored result = %+v, want the persisted diagnostic", stored.Result)
	}
	if len(stored.Result.Diagnostic.Detail) > hostops.MaxOperationMessageBytes {
		t.Fatalf("persisted detail is %d bytes, over the %d-byte bound",
			len(stored.Result.Diagnostic.Detail), hostops.MaxOperationMessageBytes)
	}
	if !utf8.ValidString(stored.Result.Diagnostic.Detail) {
		t.Fatal("persisted detail is not valid UTF-8")
	}
}

// TestHostDiagnosticWiring proves the terminal-operation and attach-state
// wiring: a failed operation stores the structured diagnostic with its summary
// as the human message, and the attach state projects the same classification
// onto the row until a fresh attach clears it.
func TestHostDiagnosticWiring(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-wiring"
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
	record := seedDiagnosticOperation(t, store, entry, "op-wiring")

	cause := fmt.Errorf("%w: fixture protocol detail", sshconn.ErrProtocolIncompatible)
	m.failOperation(context.Background(), record.ID, entry.Name, cause)

	stored, ok := store.Record(record.ID)
	if !ok {
		t.Fatalf("store lost record %q", record.ID)
	}
	if stored.State != hostops.StateFailed {
		t.Fatalf("state = %q, want %q", stored.State, hostops.StateFailed)
	}
	if stored.Result == nil || stored.Result.OK {
		t.Fatalf("result = %+v, want a failure result", stored.Result)
	}
	if stored.Result.Diagnostic == nil {
		t.Fatal("failed operation stored no diagnostic")
	}
	if stored.Result.Diagnostic.Code != appwire.HostDiagnosticCodeProtocolIncompatible {
		t.Fatalf("code = %q, want %q", stored.Result.Diagnostic.Code, appwire.HostDiagnosticCodeProtocolIncompatible)
	}
	if stored.Result.Message != stored.Result.Diagnostic.Detail {
		t.Fatalf("message %q differs from the bounded verbatim diagnostic detail %q",
			stored.Result.Message, stored.Result.Diagnostic.Detail)
	}
	if strings.HasPrefix(stored.Result.Diagnostic.Summary, "sshconn:") {
		t.Fatalf("summary %q leaks an internal package prefix", stored.Result.Diagnostic.Summary)
	}
	if !strings.Contains(stored.Result.Diagnostic.Detail, "fixture protocol detail") {
		t.Fatalf("detail %q lost the raw error text", stored.Result.Diagnostic.Detail)
	}

	state := newHostAttachState()
	state.observe(sshconn.Event{Host: entry.Name, Kind: sshconn.EventFailed, Err: cause})
	row := appwire.HostRow{Name: entry.Name}
	state.apply(&row, 1)
	if row.LastAttachDiagnostic == nil {
		t.Fatal("attach failure projected no diagnostic onto the row")
	}
	if row.LastAttachDiagnostic.Code != appwire.HostDiagnosticCodeProtocolIncompatible {
		t.Fatalf("row diagnostic code = %q, want %q", row.LastAttachDiagnostic.Code, appwire.HostDiagnosticCodeProtocolIncompatible)
	}
	if row.LastAttachErr != row.LastAttachDiagnostic.Detail {
		t.Fatalf("last attach error %q differs from the bounded diagnostic detail %q",
			row.LastAttachErr, row.LastAttachDiagnostic.Detail)
	}

	state.observe(sshconn.Event{Host: entry.Name, Kind: sshconn.EventAttached})
	row = appwire.HostRow{Name: entry.Name}
	state.apply(&row, 1)
	if row.LastAttachDiagnostic != nil || row.LastAttachErr != "" {
		t.Fatalf("attached row = %+v, want the previous attach failure cleared", row)
	}

	// A retirement clears the retained classification with the rest of the
	// record's content; the next identity's row folds nothing.
	state.observe(sshconn.Event{Host: entry.Name, Kind: sshconn.EventFailed, Err: cause})
	state.retire(entry.Name, 1)
	row = appwire.HostRow{Name: entry.Name}
	state.apply(&row, 2)
	if row.LastAttachDiagnostic != nil || row.LastAttachErr != "" {
		t.Fatalf("retired row = %+v, want no retained attach diagnostic", row)
	}
}

// TestOperationsLatestWire proves the operations read threads Latest into the
// store query and projects the persisted diagnostic onto the wire result.
func TestOperationsLatestWire(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 3
	entry.IncarnationID = "inc-latest"
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})

	older := seedDiagnosticOperation(t, store, entry, "op-older")
	newer := seedDiagnosticOperation(t, store, entry, "op-newer")
	m.failOperation(context.Background(), older.ID, entry.Name, fmt.Errorf("%w: older", sshconn.ErrDeploy))
	m.failOperation(context.Background(), newer.ID, entry.Name, fmt.Errorf("%w: newer", sshconn.ErrRestart))

	response, err := m.Operations(context.Background(), appwire.HostOperationsParams{Name: entry.Name, Latest: true})
	if err != nil {
		t.Fatalf("Operations(latest): %v", err)
	}
	if len(response.Operations) != 1 {
		t.Fatalf("latest listing returned %d records, want 1", len(response.Operations))
	}
	if response.Operations[0].ID != newer.ID {
		t.Fatalf("latest record = %q, want the newest %q", response.Operations[0].ID, newer.ID)
	}
	if response.Operations[0].Result == nil || response.Operations[0].Result.Diagnostic == nil {
		t.Fatalf("latest result = %+v, want the persisted diagnostic", response.Operations[0].Result)
	}
	if response.Operations[0].Result.Diagnostic.Code != appwire.HostDiagnosticCodeRestartFailed {
		t.Fatalf("latest diagnostic code = %q, want %q",
			response.Operations[0].Result.Diagnostic.Code, appwire.HostDiagnosticCodeRestartFailed)
	}
	if response.Operations[0].Result.Message != response.Operations[0].Result.Diagnostic.Detail {
		t.Fatalf("latest message %q differs from its bounded diagnostic detail %q",
			response.Operations[0].Result.Message, response.Operations[0].Result.Diagnostic.Detail)
	}
}

// seedDiagnosticOperation persists one pending operation record for the
// diagnostic tests.
func seedDiagnosticOperation(t *testing.T, store *hostops.Store, entry hostreg.Host, clientOperationID string) hostops.Record {
	t.Helper()
	outcome, err := store.Create(hostops.OperationCreateRequest{
		ClientOperationID: clientOperationID,
		Host:              entry.Name,
		Kind:              hostops.KindRestart,
		Pair:              hostops.OperationPair{Generation: entry.Generation, IncarnationID: entry.IncarnationID},
		BootID:            "test-boot",
		SequenceBefore:    store.Sequence(),
	})
	if err != nil {
		t.Fatalf("Create(%s): %v", clientOperationID, err)
	}
	return outcome.Record
}

type hostKeyRefusingRunner struct{}

func (hostKeyRefusingRunner) Start(context.Context, []string, io.Writer) (sshconn.Stdio, error) {
	return nil, errors.New("unexpected Start")
}

func (hostKeyRefusingRunner) Run(context.Context, []string, io.Reader) ([]byte, error) {
	return []byte("Host key verification failed.\n"), errors.New("exit status 255")
}

// TestRetryableHostKeyEnsurePopulatesAttachDiagnostic proves that a retryable
// SSH preflight failure (such as an untrusted host key, which emits no
// EventFailed so reconnects can continue) still projects a structured
// ssh-host-key diagnostic onto HostRow and clears it on EventAttached.
func TestRetryableHostKeyEnsurePopulatesAttachDiagnostic(t *testing.T) {
	reg, err := hostreg.New([]hostreg.Host{{Name: "flower-garden", SSH: "fg.example", Generation: 1, IncarnationID: "inc-1"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	state := newHostAttachState()
	var sawFailed bool
	manager := sshconn.New(reg, sshconn.Options{
		Runner: hostKeyRefusingRunner{},
		OnEvent: func(ev sshconn.Event) {
			if ev.Kind == sshconn.EventFailed {
				sawFailed = true
			}
			state.observe(ev)
		},
	})
	t.Cleanup(func() { _ = manager.Close() })

	_, ensureErr := manager.Ensure(context.Background(), "flower-garden")
	if !errors.Is(ensureErr, sshconn.ErrSSHAuth) && !errors.Is(ensureErr, sshconn.ErrSSHStart) {
		t.Fatalf("Ensure = %v, want retryable SSH failure", ensureErr)
	}
	if sawFailed {
		t.Fatal("retryable SSH host-key failure must not emit terminal EventFailed")
	}

	row := appwire.HostRow{Name: "flower-garden"}
	state.apply(&row, 1)
	if row.MidAttach {
		t.Fatalf("row.MidAttach = true after disconnected Ensure refusal, want false")
	}
	if row.LastAttachDiagnostic == nil || row.LastAttachDiagnostic.Code != appwire.HostDiagnosticCodeSSHHostKey {
		t.Fatalf("row.LastAttachDiagnostic = %+v, want code %q", row.LastAttachDiagnostic, appwire.HostDiagnosticCodeSSHHostKey)
	}
	if row.LastAttachErr != row.LastAttachDiagnostic.Detail || row.LastAttachErr == "" {
		t.Fatalf("row.LastAttachErr = %q, want bounded verbatim detail %q", row.LastAttachErr, row.LastAttachDiagnostic.Detail)
	}
	if !strings.Contains(row.LastAttachDiagnostic.Detail, "Host key verification failed.") {
		t.Fatalf("row.LastAttachDiagnostic.Detail = %q, want verbatim SSH refusal", row.LastAttachDiagnostic.Detail)
	}

	state.observe(sshconn.Event{Host: "flower-garden", Kind: sshconn.EventAttached})
	cleared := appwire.HostRow{Name: "flower-garden", Attached: true}
	state.apply(&cleared, 1)
	if cleared.LastAttachDiagnostic != nil || cleared.LastAttachErr != "" {
		t.Fatalf("attached row = %+v, want retryable diagnostic cleared", cleared)
	}
}

// TestOperationFailureMessagePreservesActionableCauseBesideDiagnostic proves
// that both explicit operations and Ensure-triggered operations preserve the
// actionable target/cause in Result.Message for clients that do not consume
// Result.Diagnostic, while persisting the concise Summary and bounded Detail
// in Result.Diagnostic.
func TestOperationFailureMessagePreservesActionableCauseBesideDiagnostic(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-msg"
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})

	pushErr := fmt.Errorf("%w: host %q push /opt/evener/evener: exit status 1: permission denied", sshconn.ErrDeploy, entry.Name)

	t.Run("explicit failOperation", func(t *testing.T) {
		record := seedDiagnosticOperation(t, store, entry, "op-explicit-push")
		m.failOperation(context.Background(), record.ID, entry.Name, pushErr)
		stored, ok := store.Record(record.ID)
		if !ok || stored.Result == nil || stored.Result.Diagnostic == nil {
			t.Fatalf("stored record = %+v, want result and diagnostic", stored)
		}
		if !strings.Contains(stored.Result.Message, "/opt/evener/evener") || !strings.Contains(stored.Result.Message, "permission denied") {
			t.Fatalf("Result.Message = %q, want actionable target and cause preserved for existing clients", stored.Result.Message)
		}
		if stored.Result.Diagnostic.Code != appwire.HostDiagnosticCodeDeployFailed {
			t.Fatalf("diagnostic code = %q, want %q", stored.Result.Diagnostic.Code, appwire.HostDiagnosticCodeDeployFailed)
		}
		if strings.Contains(stored.Result.Diagnostic.Summary, "sshconn:") || strings.Contains(stored.Result.Diagnostic.Summary, "exit status 1") {
			t.Fatalf("diagnostic summary %q leaked transport jargon", stored.Result.Diagnostic.Summary)
		}
		if stored.Result.Diagnostic.Detail != pushErr.Error() {
			t.Fatalf("diagnostic detail = %q, want verbatim %q", stored.Result.Diagnostic.Detail, pushErr.Error())
		}
	})

	t.Run("Ensure-triggered finishEnsureOperation", func(t *testing.T) {
		record := seedDiagnosticOperation(t, store, entry, "op-ensure-push")
		m.finishEnsureOperation(record.ID, entry.Name, hostops.KindDeploy, pushErr)
		stored, ok := store.Record(record.ID)
		if !ok || stored.Result == nil || stored.Result.Diagnostic == nil {
			t.Fatalf("stored record = %+v, want result and diagnostic", stored)
		}
		if !strings.Contains(stored.Result.Message, "/opt/evener/evener") || !strings.Contains(stored.Result.Message, "permission denied") {
			t.Fatalf("Result.Message = %q, want actionable target and cause preserved for existing clients", stored.Result.Message)
		}
		if stored.Result.Diagnostic.Code != appwire.HostDiagnosticCodeDeployFailed {
			t.Fatalf("diagnostic code = %q, want %q", stored.Result.Diagnostic.Code, appwire.HostDiagnosticCodeDeployFailed)
		}
		if stored.Result.Diagnostic.Detail != pushErr.Error() {
			t.Fatalf("diagnostic detail = %q, want verbatim %q", stored.Result.Diagnostic.Detail, pushErr.Error())
		}
	})
}

type missingEvenerRunner struct{}

func (missingEvenerRunner) Start(context.Context, []string, io.Writer) (sshconn.Stdio, error) {
	return nil, errors.New("unexpected Start")
}

func (missingEvenerRunner) Run(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
	cmd := argv[len(argv)-1]
	switch {
	case cmd == "uname -s":
		return []byte("Linux\n"), nil
	case cmd == "uname -m":
		return []byte("x86_64\n"), nil
	case cmd == "id -u":
		return []byte("1000\n"), nil
	case strings.Contains(cmd, "XDG_CONFIG_HOME"):
		return []byte("HOME=/home/ops\nXDG_CONFIG_HOME=\nXDG_STATE_HOME=\n"), nil
	case strings.Contains(cmd, ".local/bin/evener"):
		return nil, nil
	case strings.Contains(cmd, "launch-check"):
		return []byte("evener: command not found\n"), exec.Command("sh", "-c", "exit 127").Run()
	default:
		return nil, exec.Command("sh", "-c", "exit 1").Run()
	}
}

// TestExecutableMissingWithDeployDisabledPreservesActionableAttachErrorAndSummary
// proves that an unprovisioned host attached under --no-deploy keeps the
// actionable policy/recovery text in LastAttachErr for existing clients while
// publishing a distinct --no-deploy summary in LastAttachDiagnostic.
func TestExecutableMissingWithDeployDisabledPreservesActionableAttachErrorAndSummary(t *testing.T) {
	reg, err := hostreg.New([]hostreg.Host{{Name: "fresh", SSH: "fresh.example", EvenerPath: "/opt/evener/evener", Generation: 1, IncarnationID: "inc-1"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	state := newHostAttachState()
	manager := sshconn.New(reg, sshconn.Options{
		Runner:         missingEvenerRunner{},
		DeployDisabled: true,
		DeployHelp:     hubDeployHelp,
		OnEvent:        state.observe,
	})
	t.Cleanup(func() { _ = manager.Close() })

	_, ensureErr := manager.Ensure(context.Background(), "fresh")
	if !errors.Is(ensureErr, sshconn.ErrExecutableMissing) {
		t.Fatalf("Ensure = %v, want ErrExecutableMissing", ensureErr)
	}

	row := appwire.HostRow{Name: "fresh"}
	state.apply(&row, 1)
	if row.LastAttachDiagnostic == nil || row.LastAttachDiagnostic.Code != appwire.HostDiagnosticCodeExecutableMissing {
		t.Fatalf("row.LastAttachDiagnostic = %+v, want code %q", row.LastAttachDiagnostic, appwire.HostDiagnosticCodeExecutableMissing)
	}
	if !strings.Contains(row.LastAttachErr, "-no-deploy") {
		t.Fatalf("row.LastAttachErr = %q, want actionable --no-deploy recovery text preserved for existing clients", row.LastAttachErr)
	}
	noSourceDiag := classifyHostError("fresh", sshconn.ErrExecutableMissing)
	if row.LastAttachDiagnostic.Summary == noSourceDiag.Summary {
		t.Fatalf("disabled summary %q must differ from no-deploy-source summary %q", row.LastAttachDiagnostic.Summary, noSourceDiag.Summary)
	}
}

type launchCheckExitRunner struct {
	exitCode int
	output   string
}

func (launchCheckExitRunner) Start(context.Context, []string, io.Writer) (sshconn.Stdio, error) {
	return nil, errors.New("unexpected Start")
}

func (r launchCheckExitRunner) Run(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
	full := strings.Join(argv, " ")
	cmd := argv[len(argv)-1]
	switch {
	case cmd == "uname -s":
		return []byte("Linux\n"), nil
	case cmd == "uname -m":
		return []byte("x86_64\n"), nil
	case cmd == "id -u":
		return []byte("1000\n"), nil
	case strings.Contains(cmd, "XDG_CONFIG_HOME"):
		return []byte("HOME=/home/ops\nXDG_CONFIG_HOME=\nXDG_STATE_HOME=\n"), nil
	case strings.Contains(full, "launch-check"):
		return []byte(r.output), exec.Command("sh", "-c", fmt.Sprintf("exit %d", r.exitCode)).Run()
	default:
		// Presence probe succeeds: the file exists on disk.
		return nil, nil
	}
}

// TestNonExecutableBinaryEnsureClassifiesAsPreflightFailed proves that a
// present binary whose launch-check could not execute (POSIX exit 126 /
// Permission denied) preserves the existing ErrEndpointMigration attach refusal
// while classifying as preflight-failed rather than old-remote-binary, whereas
// an executable old binary rejecting launch-check (exit 2) stays old-remote-binary.
func TestNonExecutableBinaryEnsureClassifiesAsPreflightFailed(t *testing.T) {
	t.Run("non-executable binary classifies as preflight-failed", func(t *testing.T) {
		reg, err := hostreg.New([]hostreg.Host{{Name: "nonexec", SSH: "ne.example", EvenerPath: "/opt/evener/evener", Generation: 1, IncarnationID: "inc-1"}})
		if err != nil {
			t.Fatalf("hostreg.New: %v", err)
		}
		state := newHostAttachState()
		manager := sshconn.New(reg, sshconn.Options{
			Runner:  launchCheckExitRunner{exitCode: 126, output: "sh: 1: /opt/evener/evener: Permission denied\n"},
			OnEvent: state.observe,
		})
		t.Cleanup(func() { _ = manager.Close() })

		_, ensureErr := manager.Ensure(context.Background(), "nonexec")
		if !errors.Is(ensureErr, sshconn.ErrEndpointMigration) {
			t.Fatalf("Ensure = %v, want ErrEndpointMigration preserved", ensureErr)
		}
		row := appwire.HostRow{Name: "nonexec"}
		state.apply(&row, 1)
		if row.LastAttachDiagnostic == nil || row.LastAttachDiagnostic.Code != appwire.HostDiagnosticCodePreflightFailed {
			t.Fatalf("row.LastAttachDiagnostic = %+v, want code %q", row.LastAttachDiagnostic, appwire.HostDiagnosticCodePreflightFailed)
		}
		if !strings.Contains(row.LastAttachDiagnostic.Detail, "Permission denied") {
			t.Fatalf("row.LastAttachDiagnostic.Detail = %q, want execution error preserved", row.LastAttachDiagnostic.Detail)
		}
	})

	t.Run("old executable rejecting launch-check stays old-remote-binary", func(t *testing.T) {
		reg, err := hostreg.New([]hostreg.Host{{Name: "legacy", SSH: "old.example", EvenerPath: "/opt/evener/evener", Generation: 1, IncarnationID: "inc-1"}})
		if err != nil {
			t.Fatalf("hostreg.New: %v", err)
		}
		state := newHostAttachState()
		manager := sshconn.New(reg, sshconn.Options{
			Runner:  launchCheckExitRunner{exitCode: 2, output: "unknown command: launch-check\n"},
			OnEvent: state.observe,
		})
		t.Cleanup(func() { _ = manager.Close() })

		_, ensureErr := manager.Ensure(context.Background(), "legacy")
		if !errors.Is(ensureErr, sshconn.ErrEndpointMigration) {
			t.Fatalf("Ensure = %v, want ErrEndpointMigration", ensureErr)
		}
		row := appwire.HostRow{Name: "legacy"}
		state.apply(&row, 1)
		if row.LastAttachDiagnostic == nil || row.LastAttachDiagnostic.Code != appwire.HostDiagnosticCodeOldRemoteBinary {
			t.Fatalf("row.LastAttachDiagnostic = %+v, want code %q", row.LastAttachDiagnostic, appwire.HostDiagnosticCodeOldRemoteBinary)
		}
	})
}
