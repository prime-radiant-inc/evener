package hub

import (
	"encoding/binary"
	"os"
	"runtime"
	"syscall"

	"primeradiant.com/evener/execsupport/procgroup"
)

func runningHubImage(info os.FileInfo) bool {
	// Ask for the vnode backing our own code. The executable's pathname can
	// already name a replacement, even before the hub records its launch.
	var pc [1]uintptr
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || runtime.Callers(1, pc[:]) != 1 {
		return false
	}
	// XNU sys/proc_info.h: proc_regionwithpathinfo contains proc_regioninfo
	// (pri_address, pri_size at 80, 88), then vnode_info_path (vinfo_stat first).
	const pidInfo, pidRegionPathInfo = 2, 8
	var region [96 + 152 + 1024]byte
	n, err := procgroup.ProcInfo(pidInfo, os.Getpid(), pidRegionPathInfo, pc[0], region[:])
	if err != nil || n != len(region) {
		return false
	}
	start := binary.NativeEndian.Uint64(region[80:])
	size := binary.NativeEndian.Uint64(region[88:])
	addr := uint64(pc[0])
	return addr >= start && addr-start < size &&
		binary.NativeEndian.Uint32(region[96:]) == uint32(stat.Dev) &&
		binary.NativeEndian.Uint64(region[104:]) == stat.Ino
}
