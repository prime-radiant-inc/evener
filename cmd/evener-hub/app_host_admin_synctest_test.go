package hub

import (
	"testing"
	"testing/synctest"
)

// A provisioning call that a host never answers waits out its production
// timeout, which is minutes long. The bodies live in
// app_host_provision_run_test.go.
func TestProvisionWorkerStalledMarketplaceFetchTimesOut(t *testing.T) {
	synctest.Test(t, testProvisionStalledMarketplaceFetchTimesOut)
}

func TestProvisionWorkerTimedOutSkillBatchLeavesLaterBatchesToRun(t *testing.T) {
	synctest.Test(t, testProvisionTimedOutSkillBatchLeavesLaterBatchesToRun)
}

func TestProvisionWorkerSlowSkillUploadDoesNotTripReplyTimeout(t *testing.T) {
	synctest.Test(t, testProvisionSlowSkillUploadDoesNotTripReplyTimeout)
}
