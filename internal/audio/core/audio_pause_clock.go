package core

import mediacore "github.com/czz/movian-go/internal/media/core"

// audioPause keeps time without audio out of the audio clock.
// Go extension: C does not correct the clock anchor after a pause.
type audioPause struct {
	paused   bool
	priming  bool  // player held PAUSED until the ring refills
	pausedAt int64 // start of the silence not yet taken out of the clock
}

// pause restamps even after a flush or reconfig: video has followed the clock
// until now, so only the time from here on may be removed.
func (p *audioPause) pause(now int64) {
	if !p.paused {
		p.paused, p.pausedAt = true, now
	}
}

// stall marks the silence of a flush or reconfig.
func (p *audioPause) stall(now int64) {
	if p.pausedAt == 0 {
		p.pausedAt = now
	}
}

// play ends a pause at once, because more audio may never come. It reports
// whether the player may start: while priming the fill gate starts it.
func (p *audioPause) play(mp *mediacore.MediaPipe, now int64) bool {
	if p.paused {
		p.paused = false
		p.resume(mp, now)
		if p.priming {
			p.pausedAt = now // silent until the refill
		}
	}
	return !p.priming
}

// resume moves the clock anchor past the silence.
func (p *audioPause) resume(mp *mediacore.MediaPipe, now int64) {
	if mp != nil {
		mp.ClockMutex.Lock()
		old := mp.AudioClockAvtime
		mp.AudioClockAvtime = audioResumeClockAvtime(old, p.pausedAt, now)
		mp.RealtimeDelta += mp.AudioClockAvtime - old
		mp.ClockMutex.Unlock()
	}
	p.pausedAt = 0
}

// audioResumeClockAvtime excludes the time spent paused from the clock anchor.
func audioResumeClockAvtime(anchor, pausedAt, now int64) int64 {
	if anchor == 0 || pausedAt == 0 || now <= pausedAt {
		return anchor
	}
	if anchor > pausedAt {
		pausedAt = anchor
	}
	if now <= pausedAt {
		return anchor
	}
	return anchor + now - pausedAt
}
