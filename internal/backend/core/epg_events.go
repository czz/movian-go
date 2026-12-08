package core

// Shared EPG→prop plumbing — builds metadata.events (list + current/
// next links) in the canonical HTSP shape so items/list/tvchannel.view
// and the TV page sidebars render events from any source (XMLTV on
// Android TIF, EIT on Linux DVB) unchanged.

import (
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/czz/movian-go/internal/dvb"
	"github.com/czz/movian-go/internal/epg"
	propcore "github.com/czz/movian-go/internal/prop"
)

// tvSetEvents — rebuild metadata.events (full event list + current/
// next links) in the canonical HTSP shape, so every skin feature that
// reads events.* works unchanged for TIF/XMLTV and DVB/EIT data.
// evs must be sorted by start; current/next flags and links are
// derived from `now`. Links are dropped before the old nodes are
// destroyed so subscribers never hold a dead event node.
func tvSetEvents(pm *propcore.PropManager, list, curP, nextP *propcore.Prop,
	evs []epg.Event, now time.Time) {
	pm.Unlink(curP)
	pm.Unlink(nextP)
	pm.DestroyChilds(list)
	u := now.Unix()
	curDone, nextDone := false, false
	for i := range evs {
		e := &evs[i]
		n := pm.CreateEx(list, fmt.Sprintf("e%d", i), nil, false, false)
		pm.SetStringEx(pm.CreateEx(n, "type", nil, false, false),
			nil, "event", propcore.StringUTF8)
		m := pm.CreateEx(n, "metadata", nil, false, false)
		pm.SetStringEx(pm.CreateEx(m, "title", nil, false, false),
			nil, e.Title, propcore.StringUTF8)
		if e.Desc != "" {
			pm.SetStringEx(pm.CreateEx(m, "description", nil,
				false, false), nil, e.Desc, propcore.StringUTF8)
		}
		pm.SetIntEx(pm.CreateEx(m, "start", nil, false, false),
			nil, int(e.Start))
		pm.SetIntEx(pm.CreateEx(m, "stop", nil, false, false),
			nil, int(e.Stop))
		isCur := e.Start <= u && e.Stop > u
		if isCur && !curDone {
			pm.SetIntEx(pm.CreateEx(m, "isCurrent", nil, false,
				false), nil, 1)
			pm.Link(n, curP, nil, false, false)
			curDone = true
		}
		if !isCur && !nextDone && e.Start > u {
			pm.SetIntEx(pm.CreateEx(m, "isNext", nil, false,
				false), nil, 1)
			pm.Link(n, nextP, nil, false, false)
			nextDone = true
		}
	}
}

// chanEvProps — the metadata.events triple on each channel node.
// sig fingerprints the last written state so periodic refills skip
// unchanged channels (guarded by the owning page's fill mutex).
type chanEvProps struct {
	list, cur, next *propcore.Prop
	sig             string
}

// epgEventsSig — fingerprint of everything tvSetEvents would write
// for one channel: the event rows plus where the current/next markers
// would land for `now`. Minute-periodic refills compare it against the
// last written state so unchanged schedules cost no prop churn (the
// rebuild destroys and recreates every node — visible flicker and a
// courier storm on a 100-channel lineup).
func epgEventsSig(evs []epg.Event, now time.Time) string {
	u := now.Unix()
	h := uint64(14695981039346656037) // FNV-1a offset basis
	add := func(v byte) {
		h ^= uint64(v)
		h *= 1099511628211
	}
	addU64 := func(v uint64) {
		for i := 0; i < 8; i++ {
			add(byte(v))
			v >>= 8
		}
	}
	addString := func(s string) {
		addU64(uint64(len(s)))
		for i := 0; i < len(s); i++ {
			add(s[i])
		}
	}
	curDone, nextDone := false, false
	for i := range evs {
		e := &evs[i]
		addU64(uint64(e.Start))
		addU64(uint64(e.Stop))
		addString(e.Title)
		addString(e.Desc)
		isCur := e.Start <= u && e.Stop > u
		if isCur && !curDone {
			add('C')
			curDone = true
		}
		if !isCur && !nextDone && e.Start > u {
			add('N')
			nextDone = true
		}
		add(0)
	}
	return strconv.FormatUint(h, 16)
}

// tvMergeEvents — merge a channel's native (EIT/provider) schedule
// with its XMLTV one: native rows win wherever they exist, XMLTV rows
// fill only the uncovered gaps. A native EPG often carries just the
// present/following pair the scanner has seen so far, so without the
// merge the rest of the day stays blank even when the XMLTV feed
// knows it. Overlap means the XMLTV row is dropped entirely — no
// time-clipping, partial rows would render nonsensical descriptions.
// Inputs must each be sorted by start; the result is sorted too.
func tvMergeEvents(native, xml []epg.Event) []epg.Event {
	if len(native) == 0 {
		return xml
	}
	if len(xml) == 0 {
		return native
	}
	out := make([]epg.Event, len(native), len(native)+len(xml))
	copy(out, native)
	for _, x := range xml {
		overlap := false
		for _, n := range native {
			if x.Start < n.Stop && x.Stop > n.Start {
				overlap = true
				break
			}
		}
		if !overlap {
			out = append(out, x)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out
}

// tvGridSpan — the EPG grid spans 3 hours, aligned to half-hour
// slots and starting one slot in the past so the current programme
// never sits flush against the left edge.
const tvGridSpan = 3 * 3600

// tvGridWindow — rolling guide window [w0,w1) for `now` (unix).
func tvGridWindow(now time.Time) (int64, int64) {
	u := now.Unix()
	w0 := u/1800*1800 - 1800
	return w0, w0 + tvGridSpan
}

// tvGridCell — one programme cell of the EPG grid: times clipped to
// the window (estart/estop carry the untruncated programme times),
// empty cells padding the gaps so every row sums exactly to the
// window span and columns stay aligned across channels.
type tvGridCell struct {
	Title, Desc   string
	Start, Stop   int64
	EStart, EStop int64
	Cur, Empty    bool
}

// tvGridCells — clip a channel's sorted events to the rolling grid
// window and gap-fill with empty cells. Events outside the window
// are dropped; partial overlaps are truncated to the window edges.
func tvGridCells(evs []epg.Event, now time.Time, shiftMin int64) []tvGridCell {
	w0, w1 := tvGridWindow(now)
	w0 += shiftMin * 60
	w1 += shiftMin * 60
	u := now.Unix()
	var cells []tvGridCell
	t := w0
	for i := range evs {
		e := &evs[i]
		if e.Stop <= w0 || e.Start >= w1 {
			continue
		}
		s := max(e.Start, w0)
		e2 := min(e.Stop, w1)
		if s > t {
			cells = append(cells, tvGridCell{
				Start: t, Stop: s, EStart: t, EStop: s,
				Empty: true,
			})
		}
		cells = append(cells, tvGridCell{
			Title: e.Title, Desc: e.Desc, Start: s, Stop: e2,
			EStart: e.Start, EStop: e.Stop,
			Cur: e.Start <= u && e.Stop > u,
		})
		t = e2
	}
	if t < w1 {
		cells = append(cells, tvGridCell{
			Start: t, Stop: w1, EStart: t, EStop: w1,
			Empty: true,
		})
	}
	return cells
}

// eitToEPG adapts broadcast EIT events to the epg.Event shape used by
// the prop layer. Broadcast descriptions come from the short_event
// text first; when absent the extended_event text substitutes.
func eitToEPG(evs []dvb.EITEvent) []epg.Event {
	out := make([]epg.Event, 0, len(evs))
	for _, e := range evs {
		if e.Start == 0 {
			continue
		}
		desc := e.Desc
		if desc == "" {
			desc = e.LongDesc
		}
		out = append(out, epg.Event{
			Title: e.Title,
			Desc:  desc,
			Start: e.Start,
			Stop:  e.Start + int64(e.Duration),
		})
	}
	return out
}
