package core

import (
	"sync"

	mediacore "github.com/czz/movian-go/internal/media/core"
)

const slesMarkSlots = 16

// slesMarks serializes ring timestamps and clock publication with a flush.
type slesMarks struct {
	mu          sync.Mutex
	timestamp   [slesMarkSlots]int64
	epoch       [slesMarkSlots]int
	mark        int64
	markEpoch   int
	markSamples int64
}

func (m *slesMarks) clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.timestamp {
		m.timestamp[i] = mediacore.PTSUnset
	}
	m.mark = mediacore.PTSUnset
}

func (m *slesMarks) put(slot int, pts int64, epoch int) {
	m.mu.Lock()
	m.timestamp[slot], m.epoch[slot] = pts, epoch
	m.mu.Unlock()
}

func (m *slesMarks) selectSlot(slot int, samples int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pts := m.timestamp[slot]
	m.timestamp[slot] = mediacore.PTSUnset
	if pts != mediacore.PTSUnset {
		m.mark, m.markEpoch, m.markSamples = pts, m.epoch[slot], samples
	}
}

// slesDelay is the time in µs until a tile put into the ring now is heard: what
// the player was sent and has not played, plus the ring before it.
// C: android_audio.c:183-188.
func slesDelay(sent, positionMs int64, rate, tileSize int) int64 {
	samples := sent - positionMs*int64(rate)/1000 + int64(tileSize)*slesMarkSlots
	return samples * 1000000 / int64(rate)
}

// slesPacer holds the pace of sound used up without a player. The decode thread
// also wakes on every enqueue, so sleeping alone does not hold it.
type slesPacer struct{ next int64 } // avtime from which the next tile may go

// take reports whether a tile lasting tile µs may be used up now, and for how
// many ms to sleep. After a gap it starts afresh instead of catching up.
func (p *slesPacer) take(now, tile int64) (due bool, sleep int) {
	if now >= p.next {
		if now-p.next >= tile {
			p.next = now
		}
		p.next += tile
		due = true
	}
	return due, max(int((p.next-now+999)/1000), 1)
}

// slesDiscardClock keeps the clock on sound that is used up without a player.
// The picture follows it, and the player that comes back does not count the
// outage as a pause: resume starts from the newest anchor.
func slesDiscardClock(mp *mediacore.MediaPipe, pts, delay int64, epoch int, now int64) {
	mp.ClockMutex.Lock()
	defer mp.ClockMutex.Unlock()
	mp.AudioClockEpoch = int64(epoch)
	mp.AudioClockAvtime = now
	mp.AudioClock = pts - delay
	mp.RealtimeDelta = now - mp.AudioClock
}

func (m *slesMarks) apply(mp *mediacore.MediaPipe, delay, now int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mark == mediacore.PTSUnset {
		return
	}
	if mp != nil {
		mp.ClockMutex.Lock()
		mp.AudioClockAvtime = now
		mp.AudioClock, mp.RealtimeDelta = slesMarkedClock(
			m.mark, delay, now, mp.RealtimeDelta, int64(m.markEpoch) != mp.AudioClockEpoch)
		mp.AudioClockEpoch = int64(m.markEpoch)
		mp.ClockMutex.Unlock()
	}
	m.mark = mediacore.PTSUnset
}

// slesMarkedClock applies a marked timestamp and keeps the realtime delta's
// existing snap and slew policy.
func slesMarkedClock(mark, delay, now, realtimeDelta int64, epochChanged bool) (clock, delta int64) {
	clock = mark - delay
	newDelta := now - clock
	diff := newDelta - realtimeDelta
	if epochChanged || diff > 200000 || diff < -200000 {
		return clock, newDelta
	}
	if diff > 2000 {
		diff = 2000
	} else if diff < -2000 {
		diff = -2000
	}
	return clock, realtimeDelta + diff
}
