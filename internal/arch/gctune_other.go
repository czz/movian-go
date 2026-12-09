//go:build !linux

package arch

// AutoTuneGC is a no-op on non-Linux platforms: they are desktop-class
// targets with abundant memory where the runtime defaults are right.
func AutoTuneGC() {}
