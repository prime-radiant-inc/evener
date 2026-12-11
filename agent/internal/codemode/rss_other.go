//go:build !linux && !darwin

package codemode

// measureSubtreeRSS is a compile-parity no-op stub on unsupported platforms.
func measureSubtreeRSS(int) (int64, error) {
	return 0, nil
}
