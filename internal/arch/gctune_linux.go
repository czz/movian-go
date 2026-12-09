//go:build linux

package arch

import (
	"runtime/debug"
)

// AutoTuneGC scales the Go garbage collector's appetite to the amount
// of RAM the device actually has. It is a no-op on machines with
// plenty of memory, so it is safe to call from every build.
//
// The trade-off the GC cannot make by itself: memory and CPU are both
// finite, but which one is scarcer depends on the hardware. With the
// default GOGC=100 the collector waits for the heap to double before
// running — the right choice when RAM is abundant, fatal on a 1 GiB
// TV box where the UI churns gigabytes of small allocations per hour
// and the kernel low-memory killer reaps whoever balloons. Tiers are
// steps rather than a continuous formula because the behavior should
// be predictable and testable, not surprising:
//
//	< 1.5 GiB  — scarce RAM: collect early (30%), cap at RAM/3
//	< 3 GiB    — moderate:   collect at 50%, cap at RAM/3
//	>= 3 GiB   — plenty:     runtime defaults, no cap
func AutoTuneGC() {
	total := GetTotalMemory()
	if total == 0 {
		return
	}
	const gib = 1 << 30
	const mib = 1 << 20
	switch {
	case total < 3*gib/2:
		debug.SetGCPercent(30)
		limit := int64(total / 3)
		if limit < 256*mib {
			limit = 256 * mib
		}
		debug.SetMemoryLimit(limit)
	case total < 3*gib:
		debug.SetGCPercent(50)
		debug.SetMemoryLimit(int64(total / 3))
	}
}
