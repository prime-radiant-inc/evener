package hosts

import (
	"testing"
	"testing/synctest"
)

func TestHostAdminFanOutLeavesReconnectToTheSupervisorWhileOffline(t *testing.T) {
	synctest.Test(t, testHostAdminFanOutLeavesReconnectToTheSupervisorWhileOffline)
}

func TestHostAdminAttachWakesBackoffSleepingFanOut(t *testing.T) {
	synctest.Test(t, testHostAdminAttachWakesBackoffSleepingFanOut)
}

func TestHostAdminFanOutExitClearSparesReplacementWake(t *testing.T) {
	synctest.Test(t, testHostAdminFanOutExitClearSparesReplacementWake)
}

func waitQuiescent() { synctest.Wait() }
