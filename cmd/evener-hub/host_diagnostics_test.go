package hub

// Tests for the canonical host error classifier and its hub wiring (spec §5.1).
// The classifier's output is a closed Code plus a structural Heal action, so
// every assertion here is on the vocabulary, the heal kind/target, the byte
// bound and UTF-8 validity — never on the human-readable Summary's wording.

import (
	"context"
	"errors"
	"fmt"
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
	const runningPath = "/home/ops/.local/share/evener/bin/evener"
	absoluteMismatch := &sshconn.ExecutableMismatchError{
		Host:                   "m4",
		RunningPath:            runningPath,
		ResolvedRunningPath:    runningPath,
		ConfiguredPath:         "/opt/evener/bin/evener",
		ResolvedConfiguredPath: "/opt/evener/bin/evener",
	}
	relativeMismatch := &sshconn.ExecutableMismatchError{
		Host:                   "m4",
		RunningPath:            "evener",
		ConfiguredPath:         "/opt/evener/bin/evener",
		ResolvedConfiguredPath: "/opt/evener/bin/evener",
	}
	// The executable mismatch travels wrapped in ErrRestart at the restart
	// boundary (sshconn/version.go), so the classifier must prefer the typed
	// mismatch over the restart sentinel.
	restartWrappedMismatch := fmt.Errorf("%w: %w", sshconn.ErrRestart, absoluteMismatch)

	cases := []struct {
		name       string
		err        error
		code       string
		healKind   string
		targetPath string
	}{
		{
			name:       "executable mismatch with an absolute running path",
			err:        restartWrappedMismatch,
			code:       appwire.HostDiagnosticCodeEvenerPathMismatch,
			healKind:   appwire.HostHealKindAdoptRunningPath,
			targetPath: runningPath,
		},
		{
			name: "executable mismatch with a relative running path",
			err:  relativeMismatch,
			code: appwire.HostDiagnosticCodeEvenerPathMismatch,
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
			err:      fmt.Errorf("%w: %q", sshconn.ErrRunTargetUnservable, "/usr/local/bin/evener"),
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
			code: appwire.HostDiagnosticCodeCrossPlatformNoSource,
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
			switch {
			case tc.healKind == "" && diag.Heal != nil:
				t.Fatalf("heal = %+v, want none for %q", *diag.Heal, diag.Code)
			case tc.healKind == "":
			case diag.Heal == nil:
				t.Fatalf("heal = nil, want kind %q", tc.healKind)
			case diag.Heal.Kind != tc.healKind:
				t.Fatalf("heal kind = %q, want %q", diag.Heal.Kind, tc.healKind)
			}
			if tc.targetPath != "" && (diag.Heal == nil || diag.Heal.TargetPath != tc.targetPath) {
				t.Fatalf("heal target = %+v, want %q", diag.Heal, tc.targetPath)
			}
		})
	}

	// ErrDeployArtifactUnusable and ErrOwnExecutableCannotServe must not share
	// the same summary: an unusable operator-supplied artifact points at
	// -deploy-binary rather than claiming the controller's own build lacks a
	// cross-platform source.
	ownDiag := classifyHostError("m5max", fmt.Errorf("%w: linux/amd64 vs darwin/arm64", sshconn.ErrOwnExecutableCannotServe))
	artDiag := classifyHostError("m5max", fmt.Errorf("%w: -deploy-binary targets linux/amd64, host needs darwin/arm64", sshconn.ErrDeployArtifactUnusable))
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
	if stored.Result.Message != stored.Result.Diagnostic.Summary {
		t.Fatalf("message %q differs from the diagnostic summary %q",
			stored.Result.Message, stored.Result.Diagnostic.Summary)
	}
	if strings.HasPrefix(stored.Result.Message, "sshconn:") {
		t.Fatalf("message %q leaks an internal package prefix", stored.Result.Message)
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
	if row.LastAttachErr != row.LastAttachDiagnostic.Summary {
		t.Fatalf("last attach error %q differs from the diagnostic summary %q",
			row.LastAttachErr, row.LastAttachDiagnostic.Summary)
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
	if response.Operations[0].Result.Message != response.Operations[0].Result.Diagnostic.Summary {
		t.Fatalf("latest message %q differs from its diagnostic summary %q",
			response.Operations[0].Result.Message, response.Operations[0].Result.Diagnostic.Summary)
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
