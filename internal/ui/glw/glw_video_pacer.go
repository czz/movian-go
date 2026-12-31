package glw

import mediacore "github.com/czz/movian-go/internal/media/core"

// Five seconds preserves long VFR gaps while bounding discontinuity and fallback waits.
const glwVideoMaxPTSDelta = int64(5000000)

type glwVideoPacer struct {
	valid      bool
	pts        int64
	epoch      int
	releasedAt int64
}

// glwVideoNoAudioDeadline returns the deadline and release anchor for the
// current frame. A wake less than one interval late keeps the planned anchor;
// a stall or clock regression reanchors at now. PTS jumps over five seconds
// fall back to a duration capped at five seconds.
func glwVideoNoAudioDeadline(p glwVideoPacer, pts, duration int64,
	epoch int, now int64) (deadline, anchorAt int64, wait bool) {
	if !p.valid || p.epoch != epoch {
		return now, now, false
	}

	interval := int64(0)
	if p.pts != mediacore.PTSUnset && pts != mediacore.PTSUnset {
		delta := pts - p.pts
		if delta > 0 && delta <= glwVideoMaxPTSDelta {
			interval = delta
		}
	}
	if interval <= 0 && duration > 0 {
		interval = duration
	}
	if interval > glwVideoMaxPTSDelta {
		interval = glwVideoMaxPTSDelta
	}
	if interval <= 0 {
		return now, now, false
	}
	if now < p.releasedAt {
		return now, now, false
	}

	deadline = p.releasedAt + interval
	if now < deadline {
		return deadline, deadline, true
	}
	if now-deadline < interval {
		return deadline, deadline, false
	}
	return deadline, now, false
}

func (p *glwVideoPacer) markReleased(pts int64, epoch int, anchorAt int64) {
	*p = glwVideoPacer{
		valid:      true,
		pts:        pts,
		epoch:      epoch,
		releasedAt: anchorAt,
	}
}
