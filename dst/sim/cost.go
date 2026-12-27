//go:build dst

package sim

import (
	"syscall"
	"unsafe"
)

// Phase is a part of a run and the processor time it took.
type Phase struct {
	Name     string  `json:"name"`
	CPUMS    float64 `json:"cpu_ms"`    // of the simulator
	ClientMS float64 `json:"client_ms"` // of the client hosts
}

// phase ends the phase before and begins one with this name, or none if it has
// no name.
func (r *Runner) phase(name string, hosts map[string]*Host) {
	own, theirs := cpuTime(0), 0.0
	for _, h := range hosts {
		theirs += cpuTime(h.pid)
	}
	if n := len(r.Phases); n > 0 {
		last := &r.Phases[n-1]
		last.CPUMS += own
		last.ClientMS += theirs
	}
	if name != "" {
		r.Phases = append(r.Phases, Phase{name, -own, -theirs})
	}
}

// cpuTime is the processor time in ms that a process has used so far; 0 is
// this one.
func cpuTime(pid int) float64 {
	const processClock = 2 // CPUCLOCK_SCHED of a whole process, as clock_getcpuclockid makes it
	clock := processClock
	if pid != 0 {
		clock = int(^int32(pid)<<3 | processClock)
	}
	var t syscall.Timespec
	if _, _, e := syscall.RawSyscall(syscall.SYS_CLOCK_GETTIME, uintptr(clock), uintptr(unsafe.Pointer(&t)), 0); e != 0 {
		return 0
	}
	return float64(t.Nano()) / 1e6
}
