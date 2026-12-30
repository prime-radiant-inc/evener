package task

// taskFaultPlan is a fault.FromBytes plan that lets every filesystem operation
// succeed except the failAt-th, so a test can fail each step of a save in turn.
func taskFaultPlan(failAt int) []byte {
	plan := make([]byte, failAt+5)
	for i := range plan {
		plan[i] = 1
	}
	plan[failAt] = 0
	return plan
}
