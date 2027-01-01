package hls

import (
	"github.com/czz/movian-go/internal/libav"
	mediacore "github.com/czz/movian-go/internal/media/core"
)

// adtsFrameSamples returns the sample rate, sample count and format.
func adtsFrameSamples(frame []byte) (int, int, int) {
	if len(frame) < 7 || frame[0] != 0xff || frame[1]&0xf6 != 0xf0 {
		return 0, 0, 0
	}
	rates := [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
	index := int(frame[2]>>2) & 15
	length := int(frame[3]&3)<<11 | int(frame[4])<<3 | int(frame[5]>>5)
	if index >= len(rates) || length != len(frame) || (frame[1]&1 == 0 && length < 9) {
		return 0, 0, 0
	}
	format := int(frame[1]&8)<<12 | int(frame[2]&0xfd)<<2 | int(frame[3]>>6)
	return rates[index], 1024 * (1 + int(frame[6]&3)), format
}

// Go extension: derive raw ADTS timestamps from cumulative frame samples.
func (te *tsES) adtsTimestamps(frame []byte, pts, dts int64) (int64, int64) {
	rate, samples, format := adtsFrameSamples(frame)
	if rate == 0 {
		// Not a frame (e.g. a timed-metadata tag): keep counting.
		return pts, dts
	}
	if te.SampleRate != 0 && te.ADTSFormat != format {
		te.BTS, te.Samples = mediacore.PTSUnset, 0
	}
	if pts != mediacore.PTSUnset {
		te.BTS, te.Samples = pts, 0
	} else if dts != mediacore.PTSUnset {
		te.BTS, te.Samples = dts, 0
	}
	te.SampleRate, te.ADTSFormat = rate, format
	if te.BTS == mediacore.PTSUnset {
		return pts, dts
	}
	stamp := te.BTS + libav.AvRescaleQ(te.Samples, libav.AVRational{Num: 1, Den: rate}, mpegTC)
	te.Samples += int64(samples)
	return stamp, stamp
}
