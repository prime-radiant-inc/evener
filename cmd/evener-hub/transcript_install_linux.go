package hub

import "os"

func runningHubImage(info os.FileInfo) bool {
	// Stat the kernel's executable reference, not the pathname it prints.
	image, err := os.Stat("/proc/self/exe")
	return err == nil && os.SameFile(image, info)
}
