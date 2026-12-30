package agent

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestDelegateControllerProductionIntegrationMatchesInventory(t *testing.T) {
	t.Parallel()
	loaded, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax, Dir: "."}, ".")
	if err != nil {
		t.Fatalf("load agent package: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("loaded agent packages = %d, want 1", len(loaded))
	}
	pkg := loaded[0]
	if len(pkg.Errors) != 0 {
		t.Fatalf("load agent package: %s", pkg.Errors[0])
	}
	production, err := delegateControllerProductionFiles(".")
	if err != nil {
		t.Fatalf("enumerate production files: %v", err)
	}
	production = slices.DeleteFunc(production, func(name string) bool {
		return delegateControllerPlatformExcludedProductionFiles()[name]
	})
	loadedFiles := make([]string, 0, len(pkg.Syntax))
	for _, file := range pkg.Syntax {
		loadedFiles = append(loadedFiles, filepath.Base(pkg.Fset.Position(file.Package).Filename))
	}
	if omitted := delegateControllerOmittedProductionFiles(production, loadedFiles); len(omitted) != 0 {
		t.Fatalf("packages.Load omitted top-level production files: %v", omitted)
	}

	var violations []delegateControllerDormancyViolation
	for _, file := range pkg.Syntax {
		violations = append(violations, delegateControllerDormancyViolations(pkg.Fset, file, pkg.TypesInfo, pkg.Types)...)
	}
	for _, inventoryError := range delegateControllerDormancyInventoryErrors(violations, delegateControllerDormancyExpectedInventory) {
		t.Error(inventoryError)
	}
}

// delegateControllerPlatformExcludedProductionFiles names the top-level
// production files whose build constraints exclude the CURRENT platform, so
// packages.Load — which loads for the host GOOS — cannot load them. The set
// is platform-conditional (the per-GOOS files beside this one, following the
// for other GOOS families — the process-liveness and start-time arms behind
// the owner-liveness reporting, issue #5471. Register any new
// build-tag-excluded top-level production file in the arm for every GOOS that
// cannot load it, or this inventory fails on the omission.

func TestDelegateControllerDormancyGuardRejectsConstructionAndAliases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		source string
		symbol string
	}{
		{name: "constructor call", source: `package agent; func probe() { _, _ = openDelegateTreeController(delegateTreeControllerConfig{}) }`, symbol: "openDelegateTreeController"},
		{name: "constructor alias", source: `package agent; func probe() { constructor := openDelegateTreeController; _ = constructor }`, symbol: "openDelegateTreeController"},
		{name: "delivery call", source: `package agent; func probe() { deliverDelegatePacket() }`, symbol: "deliverDelegatePacket"},
		{name: "controller composite", source: `package agent; func probe() { _ = delegateTreeController{} }`, symbol: "delegateTreeController"},
		{name: "controller pointer composite", source: `package agent; func probe() { _ = &delegateTreeController{} }`, symbol: "delegateTreeController"},
		{name: "controller new", source: `package agent; func probe() { _ = new(delegateTreeController) }`, symbol: "delegateTreeController"},
		{name: "controller alias composite", source: `package agent; type active = delegateTreeController; func probe() { _ = active{} }`, symbol: "delegateTreeController"},
		{name: "controller alias new", source: `package agent; type active = delegateTreeController; func probe() { _ = new(active) }`, symbol: "delegateTreeController"},
		{name: "lifecycle call", source: `package agent; func probe(controller *delegateTreeController, reservation *delegateStartReservation) { _, _ = controller.CommitStart(reservation) }`, symbol: "CommitStart"},
		{name: "reconcile requirements call", source: `package agent; func probe(controller *delegateTreeController) { _ = controller.ReconcileRequirements() }`, symbol: "ReconcileRequirements"},
		{name: "stop reconcile requirements call", source: `package agent; func probe(controller *delegateTreeController, stop *delegateStopState) { _, _ = controller.stopReconcileRequirements(stop) }`, symbol: "stopReconcileRequirements"},
		{name: "bound lifecycle alias", source: `package agent; func probe(controller *delegateTreeController) { commit := controller.CommitStart; _ = commit }`, symbol: "CommitStart"},
		{name: "lifecycle method expression", source: `package agent; func probe() { commit := (*delegateTreeController).CommitStart; _ = commit }`, symbol: "CommitStart"},
		{name: "bound lifecycle reference through type alias", source: `package agent; type active = delegateTreeController; func probe(controller *active) { commit := controller.CommitStart; _ = commit }`, symbol: "CommitStart"},
		{name: "lifecycle method expression through type alias", source: `package agent; type active = delegateTreeController; func probe() { commit := (*active).CommitStart; _ = commit }`, symbol: "CommitStart"},
		{name: "snapshot helper call", source: `package agent; func probe(controller *delegateTreeController) { controller.captureDelegateSnapshotLocked("id") }`, symbol: "captureDelegateSnapshotLocked"},
		{name: "bound snapshot helper alias", source: `package agent; func probe(controller *delegateTreeController) { capture := controller.captureDelegateSnapshotLocked; _ = capture }`, symbol: "captureDelegateSnapshotLocked"},
		{name: "snapshot helper method expression through type alias", source: `package agent; type active = delegateTreeController; func probe() { capture := (*active).captureDelegateSnapshotLocked; _ = capture }`, symbol: "captureDelegateSnapshotLocked"},
		{name: "session steering call", source: `package agent; func probe(session *Session) { session.appendDelegateSteeringDurably("steer", "turn_id") }`, symbol: "appendDelegateSteeringDurably"},
		{name: "bound session steering alias", source: `package agent; func probe(session *Session) { appendSteer := session.appendDelegateSteeringDurably; _ = appendSteer }`, symbol: "appendDelegateSteeringDurably"},
		{name: "session steering method expression", source: `package agent; func probe() { appendSteer := (*Session).appendDelegateSteeringDurably; _ = appendSteer }`, symbol: "appendDelegateSteeringDurably"},
		{name: "session steering method expression through type alias", source: `package agent; type child = Session; func probe() { appendSteer := (*child).appendDelegateSteeringDurably; _ = appendSteer }`, symbol: "appendDelegateSteeringDurably"},
		{name: "session attention call", source: `package agent; func probe(session *Session) { session.resolveAttentionDurably(nil, "") }`, symbol: "resolveAttentionDurably"},
		{name: "bound session attention alias", source: `package agent; func probe(session *Session) { resolve := session.resolveAttentionDurably; _ = resolve }`, symbol: "resolveAttentionDurably"},
		{name: "session attention method expression", source: `package agent; func probe() { resolve := (*Session).resolveAttentionDurably; _ = resolve }`, symbol: "resolveAttentionDurably"},
		{name: "session attention method expression through type alias", source: `package agent; type child = Session; func probe() { resolve := (*child).resolveAttentionDurably; _ = resolve }`, symbol: "resolveAttentionDurably"},
		{name: "delivery commit call", source: `package agent; func probe(commit *delegateToolResultCommit) { commit.Complete(true) }`, symbol: "Complete"},
		{name: "bound delivery commit alias", source: `package agent; func probe(commit *delegateToolResultCommit) { complete := commit.Complete; _ = complete }`, symbol: "Complete"},
		{name: "delivery commit method expression", source: `package agent; func probe() { complete := (*delegateToolResultCommit).Complete; _ = complete }`, symbol: "Complete"},
		{name: "delivery commit method expression through type alias", source: `package agent; type deliveryCommit = delegateToolResultCommit; func probe() { complete := (*deliveryCommit).Complete; _ = complete }`, symbol: "Complete"},
		{name: "unrelated lifecycle call", source: `package agent; type unrelated struct{}; func (*unrelated) CommitStart() {}; func probe(other *unrelated) { other.CommitStart() }`},
		{name: "unrelated bound lifecycle reference", source: `package agent; type unrelated struct{}; func (*unrelated) CommitStart() {}; func probe(other *unrelated) { commit := other.CommitStart; _ = commit }`},
		{name: "unrelated lifecycle method expression", source: `package agent; type unrelated struct{}; func (*unrelated) CommitStart() {}; func probe() { commit := (*unrelated).CommitStart; _ = commit }`},
		{name: "unrelated session steering call", source: `package agent; type unrelated struct{}; func (*unrelated) appendDelegateSteeringDurably(string) {}; func probe(other *unrelated) { other.appendDelegateSteeringDurably("steer") }`},
		{name: "unrelated session steering method expression", source: `package agent; type unrelated struct{}; func (*unrelated) appendDelegateSteeringDurably(string) {}; func probe() { appendSteer := (*unrelated).appendDelegateSteeringDurably; _ = appendSteer }`},
		{name: "unrelated delivery commit call", source: `package agent; type unrelated struct{}; func (*unrelated) Complete(bool) {}; func probe(other *unrelated) { other.Complete(true) }`},
		{name: "unrelated delivery commit method expression", source: `package agent; type unrelated struct{}; func (*unrelated) Complete(bool) {}; func probe() { complete := (*unrelated).Complete; _ = complete }`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			files, file, info, pkg := typeCheckDelegateControllerDormancyFixture(t, test.name+".go", test.source)
			violations := delegateControllerDormancyViolations(files, file, info, pkg)
			if test.symbol == "" {
				if len(violations) != 0 {
					t.Fatalf("violations = %#v, want unrelated lifecycle method ignored", violations)
				}
				return
			}
			if len(violations) != 1 || violations[0].symbol != test.symbol {
				t.Fatalf("violations = %#v, want one semantic reference to %s", violations, test.symbol)
			}
		})
	}
}

func TestDelegateControllerDormancyGuardRejectsOmittedProductionFile(t *testing.T) {
	t.Parallel()
	production := []string{"active.go", "inactive_windows.go"}
	loaded := []string{"active.go"}
	if got, want := delegateControllerOmittedProductionFiles(production, loaded), []string{"inactive_windows.go"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("omitted production files = %#v, want %#v", got, want)
	}
}

func TestDelegateControllerDormancyGuardRejectsExtraSameFunctionReference(t *testing.T) {
	t.Parallel()
	files, file, info, pkg := typeCheckDelegateControllerDormancyFixture(t, "delegate_tree_steer.go", `package agent
func probe(session *Session) {
	session.appendDelegateSteeringDurably("first", "turn_first")
	session.appendDelegateSteeringDurably("second", "turn_second")
}`)
	violations := delegateControllerDormancyViolations(files, file, info, pkg)
	expected := map[delegateControllerDormancyInventoryKey]int{
		{filename: "delegate_tree_steer.go", function: "probe", kind: "session steering method", symbol: "appendDelegateSteeringDurably"}: 1,
	}
	if errors := delegateControllerDormancyInventoryErrors(violations, expected); len(errors) == 0 {
		t.Fatalf("extra same-function reference was accepted: violations=%#v", violations)
	}
}

var delegateControllerLifecycleMethods = map[string]bool{
	"ReserveCreate":                       true,
	"ReserveStart":                        true,
	"ReserveAttention":                    true,
	"RegisterInlineWaiter":                true,
	"waitForDelegateInline":               true,
	"AbortStart":                          true,
	"CommitStart":                         true,
	"AttachRuntime":                       true,
	"beginIdleRuntimeInstallation":        true,
	"BeginStartInput":                     true,
	"CompleteStartInput":                  true,
	"FailCommittedStart":                  true,
	"FailCommittedRestart":                true,
	"Steer":                               true,
	"PostUpdate":                          true,
	"BeginSteerPersistence":               true,
	"CompleteSteerPersistence":            true,
	"AbortSteerPersistence":               true,
	"BeginModelRequest":                   true,
	"CompleteModelRequest":                true,
	"AbortModelRequest":                   true,
	"BeginTool":                           true,
	"BeginRunFinalization":                true,
	"CompleteSettlement":                  true,
	"AttentionResolutionsForFinalization": true,
	"RequireFinalizationRecovery":         true,
	"ReportFinalizationQuiesced":          true,
	"FinishGeneration":                    true,
	"BeginDelivery":                       true,
	"CompleteDelivery":                    true,
	"ReplayDeliveries":                    true,
	"BeginShellWork":                      true,
	"CommitShellWork":                     true,
	"AbortShellWork":                      true,
	"ReportShellFinished":                 true,
	"StopSubtree":                         true,
	"CloseResumability":                   true,
	"Close":                               true,
	"ReconcileRequirements":               true,
	"stopReconcileRequirements":           true,
	"Reconcile":                           true,
	"ReportAttentionResolved":             true,
	"ReportAttentionConsumed":             true,
	"ReportAttentionStabilized":           true,
	"captureDelegateSnapshotLocked":       true,
	"Snapshot":                            true,
}

var delegateControllerDormancyExpectedInventory = map[delegateControllerDormancyInventoryKey]int{
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "ReserveCreate"}:                                                          1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "RegisterInlineWaiter"}:                                                   1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "AbortStart"}:                                                             2,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "CommitStart"}:                                                            1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "AttachRuntime"}:                                                          1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "BeginStartInput"}:                                                        1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "CompleteStartInput"}:                                                     2,
	{filename: "delegate_create.go", function: "(delegateRuntime).failCommittedStart", kind: "lifecycle method", symbol: "FailCommittedStart"}:                                         1,
	{filename: "delegate_create.go", function: "(delegateRuntime).failAdoptedStart", kind: "lifecycle method", symbol: "FailCommittedStart"}:                                           1,
	{filename: "delegate_send.go", function: "(delegateRuntime).failStableSendStartAfterDispatch", kind: "lifecycle method", symbol: "FailCommittedRestart"}:                           1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "Steer"}:                                                                      1,
	{filename: "delegate_send.go", function: "(*Session).reserveStartAfterFinalization", kind: "lifecycle method", symbol: "ReserveStart"}:                                             2,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "RegisterInlineWaiter"}:                                                       1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "AbortStart"}:                                                                 1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "CommitStart"}:                                                                1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "AttachRuntime"}:                                                              2,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "BeginStartInput"}:                                                            1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "CompleteStartInput"}:                                                         2,
	{filename: "delegate_send.go", function: "(delegateRuntime).waitInline", kind: "lifecycle method", symbol: "waitForDelegateInline"}:                                                1,
	{filename: "delegate_inline.go", function: "(*sessionCodeAgentHost).Wait", kind: "lifecycle method", symbol: "waitForDelegateInline"}:                                              1,
	{filename: "delegate_inline.go", function: "(*sessionCodeAgentHost).Wait", kind: "delivery commit method", symbol: "Complete"}:                                                     1,
	{filename: "delegate_inline.go", function: "abortResolutionCommits", kind: "delivery commit method", symbol: "Complete"}:                                                           2,
	{filename: "delegate_attention_drive.go", function: "(*Session).driveDelegateAttention", kind: "lifecycle method", symbol: "ReserveAttention"}:                                     1,
	{filename: "delegate_attention_drive.go", function: "(*Session).driveDelegateAttention", kind: "lifecycle method", symbol: "CommitStart"}:                                          1,
	{filename: "delegate_attention_drive.go", function: "(*Session).driveDelegateAttention", kind: "lifecycle method", symbol: "AbortStart"}:                                           1,
	{filename: "delegate_attention_drive.go", function: "(*Session).reconstructDelegateAttentionRuntime", kind: "lifecycle method", symbol: "beginIdleRuntimeInstallation"}:            1,
	{filename: "delegate_attention_drive.go", function: "(*Session).reconstructDelegateAttentionRuntime", kind: "lifecycle method", symbol: "AttachRuntime"}:                           1,
	{filename: "delegate_owed_bootstrap.go", function: "(*Session).admitOwedDelegateAttentionStart", kind: "lifecycle method", symbol: "CommitStart"}:                                  1,
	{filename: "delegate_owed_bootstrap.go", function: "(*Session).failOwedDelegateAttentionStart", kind: "lifecycle method", symbol: "FailCommittedRestart"}:                          1,
	{filename: "delegate_bootstrap.go", function: "(*Session).bootstrapDelegateResources", kind: "dormant function", symbol: "openDelegateTreeController"}:                             1,
	{filename: "delegate_bootstrap.go", function: "reconcileDelegateResourcesForBootstrap", kind: "lifecycle method", symbol: "ReconcileRequirements"}:                                 1,
	{filename: "delegate_bootstrap.go", function: "reconcileDelegateResourcesForBootstrap", kind: "lifecycle method", symbol: "Reconcile"}:                                             1,
	{filename: "session_tools_communicate.go", function: "(*Session).postDelegateUpdate", kind: "lifecycle method", symbol: "PostUpdate"}:                                              1,
	{filename: "delegate_bootstrap.go", function: "(*Session).bootstrapDelegateResources", kind: "lifecycle method", symbol: "ReplayDeliveries"}:                                       1,
	{filename: "delegate_tree_controller.go", function: "openDelegateTreeController", kind: "composite literal", symbol: "delegateTreeController"}:                                     1,
	{filename: "delegate_tree_steer.go", function: "(*delegateTreeController).Steer", kind: "session steering method", symbol: "appendDelegateSteeringDurably"}:                        1,
	{filename: "delegate_tree_steer.go", function: "(*delegateTreeController).Steer", kind: "lifecycle method", symbol: "BeginSteerPersistence"}:                                       1,
	{filename: "delegate_tree_steer.go", function: "(*delegateTreeController).Steer", kind: "lifecycle method", symbol: "CompleteSteerPersistence"}:                                    1,
	{filename: "delegate_tree_steer.go", function: "(*delegateTreeController).Steer", kind: "lifecycle method", symbol: "AbortSteerPersistence"}:                                       1,
	{filename: "session_model_call.go", function: "(*Session).prepareModelRequestWithError", kind: "lifecycle method", symbol: "BeginModelRequest"}:                                    1,
	{filename: "session_model_call.go", function: "(*Session).prepareModelRequestWithError", kind: "lifecycle method", symbol: "CompleteModelRequest"}:                                 1,
	{filename: "session_model_call.go", function: "(*Session).prepareModelRequestWithError", kind: "lifecycle method", symbol: "AbortModelRequest"}:                                    2,
	{filename: "session_tools_delegate.go", function: "delegateSendTool", kind: "delivery commit method", symbol: "Complete"}:                                                          1,
	{filename: "session_tools.go", function: "abortDelegateToolCallDeliveryCommits", kind: "delivery commit method", symbol: "Complete"}:                                               1,
	{filename: "session_tools.go", function: "(*Session).abortDelegateDeliveryCommits", kind: "delivery commit method", symbol: "Complete"}:                                            1,
	{filename: "session_tools.go", function: "(*Session).abortQueuedDelegateDeliveryCommitsFor", kind: "delivery commit method", symbol: "Complete"}:                                   1,
	{filename: "session_tools.go", function: "(*Session).queueDelegateDeliveryCommit", kind: "delivery commit method", symbol: "Complete"}:                                             1,
	{filename: "session_tools.go", function: "(*Session).admitToolExecution", kind: "lifecycle method", symbol: "BeginTool"}:                                                           1,
	{filename: "subagents.go", function: "(*subagent).run", kind: "lifecycle method", symbol: "BeginRunFinalization"}:                                                                  1,
	{filename: "subagents.go", function: "(*subagent).run", kind: "lifecycle method", symbol: "CompleteSettlement"}:                                                                    1,
	{filename: "subagents.go", function: "(*subagent).run", kind: "lifecycle method", symbol: "AttentionResolutionsForFinalization"}:                                                   1,
	{filename: "subagents.go", function: "(*subagent).settleRun", kind: "lifecycle method", symbol: "FinishGeneration"}:                                                                1,
	{filename: "delegate_send.go", function: "(*Session).releaseFinishedGeneration", kind: "lifecycle method", symbol: "ReportFinalizationQuiesced"}:                                   1,
	{filename: "delegate_delivery.go", function: "prepareColdDelegateDeliveryReplay", kind: "dormant function", symbol: "deliverDelegatePacket"}:                                       1,
	{filename: "delegate_delivery.go", function: "deliverColdDelegatePacket", kind: "dormant function", symbol: "deliverDelegatePacket"}:                                               2,
	{filename: "delegate_delivery.go", function: "(*Session).deliverDelegatedPlan", kind: "dormant function", symbol: "deliverDelegatePacket"}:                                         1,
	{filename: "delegate_delivery.go", function: "(*Session).executeDelegateMutationPlans", kind: "lifecycle method", symbol: "RequireFinalizationRecovery"}:                           1,
	{filename: "delegate_delivery.go", function: "(*Session).requeueReplayableDelegateDeliveries", kind: "lifecycle method", symbol: "ReplayDeliveries"}:                               1,
	{filename: "delegate_delivery.go", function: "(*Session).acceptDelegateDeliveryPlan", kind: "dormant function", symbol: "deliverDelegatePacket"}:                                   1,
	{filename: "delegate_delivery.go", function: "(*Session).flushPendingDelegateDeliveries", kind: "dormant function", symbol: "deliverDelegatePacket"}:                               1,
	{filename: "delegate_delivery.go", function: "deliverDelegatePacket", kind: "lifecycle method", symbol: "BeginDelivery"}:                                                           1,
	{filename: "delegate_delivery.go", function: "deliverDelegatePacket", kind: "lifecycle method", symbol: "CompleteDelivery"}:                                                        6,
	{filename: "delegate_delivery.go", function: "(*delegateToolResultCommit).Complete", kind: "lifecycle method", symbol: "CompleteDelivery"}:                                         1,
	{filename: "delegate_delivery.go", function: "completeDelegateDeliveryCommits", kind: "delivery commit method", symbol: "Complete"}:                                                1,
	{filename: "delegate_tree_restore.go", function: "(*delegateTreeController).executeDelegateAttentionCleanup", kind: "lifecycle method", symbol: "ReportAttentionResolved"}:         1,
	{filename: "delegate_tree_restore.go", function: "(*delegateTreeController).executeDelegateAttentionCleanup", kind: "lifecycle method", symbol: "ReportAttentionConsumed"}:         1,
	{filename: "delegate_tree_restore.go", function: "(*delegateTreeController).executeDelegateAttentionCleanup", kind: "lifecycle method", symbol: "ReportAttentionStabilized"}:       1,
	{filename: "delegate_tree_work.go", function: "(*delegateTreeController).shellAdmission", kind: "lifecycle method", symbol: "BeginShellWork"}:                                      1,
	{filename: "delegate_tree_work.go", function: "(*delegateShellReceipt).commit", kind: "lifecycle method", symbol: "CommitShellWork"}:                                               1,
	{filename: "delegate_tree_work.go", function: "(*delegateShellReceipt).abort", kind: "lifecycle method", symbol: "AbortShellWork"}:                                                 1,
	{filename: "delegate_tree_work.go", function: "(*delegateShellReceipt).finish", kind: "lifecycle method", symbol: "AbortShellWork"}:                                                1,
	{filename: "delegate_tree_work.go", function: "(*delegateShellReceipt).finish", kind: "lifecycle method", symbol: "ReportShellFinished"}:                                           1,
	{filename: "jobs_activity.go", function: "loadLiveActivityBase", kind: "lifecycle method", symbol: "Snapshot"}:                                                                     1,
	{filename: "session_attention.go", function: "(*Session).resolveAttentionDurably", kind: "session attention method", symbol: "resolveAttentionDurablyForGeneration"}:               1,
	{filename: "session_attention.go", function: "(*Session).finishRootDelegateAttentionTurn", kind: "session attention method", symbol: "resolveAttentionDurably"}:                    1,
	{filename: "session_events.go", function: "(*Session).SetDescendantEventFunc", kind: "lifecycle method", symbol: "Snapshot"}:                                                       1,
	{filename: "session_tools_job_list.go", function: "delegateRowsForSession", kind: "lifecycle method", symbol: "Snapshot"}:                                                          1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).capturedPlanLocked", kind: "lifecycle method", symbol: "captureDelegateSnapshotLocked"}:             1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).captureDelegateSnapshotsLocked", kind: "lifecycle method", symbol: "captureDelegateSnapshotLocked"}: 1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).sessionSubtreeStatuses", kind: "lifecycle method", symbol: "captureDelegateSnapshotLocked"}:         1,
	{filename: "session_tools_hub_job_stop.go", function: "(*Session).StopOwnedDelegateForManager", kind: "lifecycle method", symbol: "captureDelegateSnapshotLocked"}:                 1,
	{filename: "delegate_tree_stop.go", function: "(*delegateTreeController).drainStopAbandonable", kind: "lifecycle method", symbol: "stopReconcileRequirements"}:                     1,
	{filename: "delegate_tree_stop.go", function: "(*delegateTreeController).drainStopAbandonable", kind: "lifecycle method", symbol: "Reconcile"}:                                     1,
}

type delegateControllerDormancyViolation struct {
	function string
	kind     string
	symbol   string
	position token.Position
}

type delegateControllerDormancyInventoryKey struct {
	filename string
	function string
	kind     string
	symbol   string
}

func delegateControllerOmittedProductionFiles(production, loaded []string) []string {
	loadedSet := make(map[string]bool, len(loaded))
	for _, filename := range loaded {
		loadedSet[filename] = true
	}
	omitted := make([]string, 0)
	for _, filename := range production {
		if !loadedSet[filename] {
			omitted = append(omitted, filename)
		}
	}
	slices.Sort(omitted)
	return omitted
}

func delegateControllerDormancyInventoryErrors(violations []delegateControllerDormancyViolation, expected map[delegateControllerDormancyInventoryKey]int) []string {
	actual := make(map[delegateControllerDormancyInventoryKey]int)
	positions := make(map[delegateControllerDormancyInventoryKey][]token.Position)
	for _, violation := range violations {
		key := delegateControllerDormancyInventoryKey{
			filename: filepath.Base(violation.position.Filename),
			function: violation.function,
			kind:     violation.kind,
			symbol:   violation.symbol,
		}
		actual[key]++
		positions[key] = append(positions[key], violation.position)
	}
	keys := make(map[delegateControllerDormancyInventoryKey]bool, len(actual)+len(expected))
	for key := range actual {
		keys[key] = true
	}
	for key := range expected {
		keys[key] = true
	}
	ordered := make([]delegateControllerDormancyInventoryKey, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Slice(ordered, func(i, j int) bool {
		left, right := ordered[i], ordered[j]
		return fmt.Sprintf("%s\x00%s\x00%s\x00%s", left.filename, left.function, left.kind, left.symbol) <
			fmt.Sprintf("%s\x00%s\x00%s\x00%s", right.filename, right.function, right.kind, right.symbol)
	})
	var inventoryErrors []string
	for _, key := range ordered {
		if actual[key] == expected[key] {
			continue
		}
		inventoryErrors = append(inventoryErrors, fmt.Sprintf(
			"dormant delegate reference inventory %s %s %s %s count=%d want=%d positions=%v",
			key.filename, key.function, key.kind, key.symbol, actual[key], expected[key], positions[key],
		))
	}
	return inventoryErrors
}

func delegateControllerProductionFiles(directory string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	production := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		production = append(production, name)
	}
	slices.Sort(production)
	return production, nil
}

func delegateControllerDormancyViolations(files *token.FileSet, file *ast.File, info *types.Info, pkg *types.Package) []delegateControllerDormancyViolation {
	controller := types.Unalias(pkg.Scope().Lookup("delegateTreeController").Type())
	session := types.Unalias(pkg.Scope().Lookup("Session").Type())
	deliveryCommit := types.Unalias(pkg.Scope().Lookup("delegateToolResultCommit").Type())
	constructor := pkg.Scope().Lookup("openDelegateTreeController")
	delivery := pkg.Scope().Lookup("deliverDelegatePacket")
	var violations []delegateControllerDormancyViolation
	appendViolation := func(position token.Pos, kind, symbol string) {
		violations = append(violations, delegateControllerDormancyViolation{
			function: delegateControllerEnclosingFunction(file, position, info),
			kind:     kind,
			symbol:   symbol,
			position: files.Position(position),
		})
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.Ident:
			if object := info.Uses[typed]; object == constructor || object == delivery {
				appendViolation(typed.Pos(), "dormant function", typed.Name)
			}
		case *ast.SelectorExpr:
			selection := info.Selections[typed]
			switch {
			case selection != nil && delegateControllerLifecycleMethods[typed.Sel.Name] && delegateControllerMethodHasReceiver(selection.Obj(), controller):
				appendViolation(typed.Pos(), "lifecycle method", typed.Sel.Name)
			case selection != nil && typed.Sel.Name == "appendDelegateSteeringDurably" && delegateControllerMethodHasReceiver(selection.Obj(), session):
				appendViolation(typed.Pos(), "session steering method", typed.Sel.Name)
			case selection != nil && (typed.Sel.Name == "resolveAttentionDurably" || typed.Sel.Name == "resolveAttentionDurablyForGeneration") && delegateControllerMethodHasReceiver(selection.Obj(), session):
				appendViolation(typed.Pos(), "session attention method", typed.Sel.Name)
			case selection != nil && typed.Sel.Name == "Complete" && delegateControllerMethodHasReceiver(selection.Obj(), deliveryCommit):
				appendViolation(typed.Pos(), "delivery commit method", typed.Sel.Name)
			}
		case *ast.CompositeLit:
			if isDelegateControllerType(info.TypeOf(typed), controller) {
				appendViolation(typed.Pos(), "composite literal", "delegateTreeController")
			}
		case *ast.CallExpr:
			identifier, isIdentifier := typed.Fun.(*ast.Ident)
			builtin, isBuiltin := info.Uses[identifier].(*types.Builtin)
			if isIdentifier && isBuiltin && builtin.Name() == "new" && len(typed.Args) == 1 && isDelegateControllerType(info.TypeOf(typed.Args[0]), controller) {
				appendViolation(typed.Pos(), "new expression", "delegateTreeController")
			}
		}
		return true
	})
	return violations
}

func delegateControllerEnclosingFunction(file *ast.File, position token.Pos, info *types.Info) string {
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || position < function.Pos() || position > function.End() {
			continue
		}
		object, ok := info.Defs[function.Name].(*types.Func)
		if !ok {
			return function.Name.Name
		}
		signature, ok := object.Type().(*types.Signature)
		if !ok || signature.Recv() == nil {
			return object.Name()
		}
		receiver := types.Unalias(signature.Recv().Type())
		pointer := false
		if typed, ok := receiver.(*types.Pointer); ok {
			pointer = true
			receiver = types.Unalias(typed.Elem())
		}
		named, ok := receiver.(*types.Named)
		if !ok {
			return object.FullName()
		}
		if pointer {
			return "(*" + named.Obj().Name() + ")." + object.Name()
		}
		return "(" + named.Obj().Name() + ")." + object.Name()
	}
	return "<package>"
}

func delegateControllerMethodHasReceiver(object types.Object, controller types.Type) bool {
	method, ok := object.(*types.Func)
	if !ok {
		return false
	}
	signature, ok := method.Type().(*types.Signature)
	return ok && signature.Recv() != nil && isDelegateControllerType(signature.Recv().Type(), controller)
}

func isDelegateControllerType(candidate, controller types.Type) bool {
	if candidate == nil || controller == nil {
		return false
	}
	candidate = types.Unalias(candidate)
	if pointer, ok := candidate.(*types.Pointer); ok {
		candidate = types.Unalias(pointer.Elem())
	}
	return types.Identical(candidate, controller)
}

func typeCheckDelegateControllerDormancyFixture(t *testing.T, filename, source string) (*token.FileSet, *ast.File, *types.Info, *types.Package) {
	t.Helper()
	files := token.NewFileSet()
	prelude, err := parser.ParseFile(files, "delegate_controller_prelude.go", `package agent
type delegateTreeController struct{}
type delegateTreeControllerConfig struct{}
type delegateStartReservation struct{}
type delegateStartCommit struct{}
type delegateStopState struct{}
type delegateReconcileRequirements struct{}
type Session struct{}
type delegateToolResultCommit struct{}
func openDelegateTreeController(delegateTreeControllerConfig) (*delegateTreeController, error) { return nil, nil }
func deliverDelegatePacket() {}
func (*delegateTreeController) CommitStart(*delegateStartReservation) (delegateStartCommit, error) { return delegateStartCommit{}, nil }
func (*delegateTreeController) captureDelegateSnapshotLocked(string) {}
func (*delegateTreeController) ReconcileRequirements() delegateReconcileRequirements { return delegateReconcileRequirements{} }
func (*delegateTreeController) stopReconcileRequirements(*delegateStopState) (delegateReconcileRequirements, bool) { return delegateReconcileRequirements{}, true }
func (*Session) appendDelegateSteeringDurably(string, string) {}
func (*Session) resolveAttentionDurably([]string, string) {}
func (*delegateToolResultCommit) Complete(bool) {}
`, 0)
	if err != nil {
		t.Fatalf("parse fixture prelude: %v", err)
	}
	file, err := parser.ParseFile(files, filename, source, 0)
	if err != nil {
		t.Fatalf("parse source: %v", err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	pkg, err := (&types.Config{}).Check("primeradiant.com/evener/agent/dormancyfixture", files, []*ast.File{prelude, file}, info)
	if err != nil {
		t.Fatalf("type-check source: %v", err)
	}
	return files, file, info, pkg
}
