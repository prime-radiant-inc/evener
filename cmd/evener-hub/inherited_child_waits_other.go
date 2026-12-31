//go:build !linux && !darwin

package hub

func recoverInheritedChildWaits() {}
