//go:build android

package core

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/czz/movian-go/internal/arch"
	"github.com/czz/movian-go/internal/epg"
	propcore "github.com/czz/movian-go/internal/prop"
	"github.com/czz/movian-go/internal/trace"
)

// tvEmptyGuidePage — empty provider: offer the input's own setup
// (e.g. the OEM DVB-T scan) through a plain directory row.
func tvEmptyGuidePage(bs *BackendSystem, propRoot *propcore.Prop) error {
	pm := bs.propManager
	arch.AndroidTvSetVideoRect(0, 0, 0, 0)
	model := pm.CreateEx(propRoot, "model", nil, false, false)
	pm.SetStringEx(pm.CreateEx(model, "type", nil, false, false),
		nil, "directory", propcore.StringUTF8)
	meta := pm.CreateEx(model, "metadata", nil, false, false)
	pm.SetStringEx(pm.CreateEx(meta, "title", nil, false, false),
		nil, "Live TV", propcore.StringUTF8)
	nodes := pm.CreateEx(model, "nodes", nil, false, false)
	pm.SetIntEx(pm.CreateEx(model, "loading", nil, false, false),
		nil, 0)
	item := pm.CreateEx(nil, "", nil, false, false)
	pm.SetStringEx(pm.CreateEx(item, "type", nil, false, false),
		nil, "androidapp", propcore.StringUTF8)
	im := pm.CreateEx(item, "metadata", nil, false, false)
	pm.SetStringEx(pm.CreateEx(im, "title", nil, false, false),
		nil, "Set up TV channels…", propcore.StringUTF8)
	pm.SetStringEx(pm.CreateEx(im, "icon", nil, false, false),
		nil, "skin://icons/ic_tv_48px.svg", propcore.StringUTF8)
	es := pm.CreateEx(item, "eventSink", nil, false, false)
	es.Subscribe(func(o any, et propcore.EventType, args ...any) {
		if et != propcore.EventExtEvent {
			return
		}
		for _, in := range bs.tvLoadInputs() {
			if in.Setup {
				arch.AndroidTvSetup(in.ID)
				return
			}
		}
	}, nil, propcore.SubNoInitialUpdate)
	pm.SetParentEx(item, nodes, nil, "")
	return nil
}

const (
	numericZapTimeout   = 1800 * time.Millisecond
	numericZapMaxDigits = 4
)

// tvZap — numeric zap state machine: digits accumulate in a buffer
// with a timeout; on commit the input is looked up in the channel
// list and the matching channel tuned through the tune callback.
type tvZap struct {
	bs      *BackendSystem
	chans   []tvChannel
	onInput func(string) // mirrors the digit buffer into the model
	tune    func(i int)  // tunes the channel at row index i

	mu    sync.Mutex
	input string
	seq   uint64
	timer *time.Timer
}

func (z *tvZap) clearLocked() {
	z.input = ""
	z.seq++
	if z.timer != nil {
		z.timer.Stop()
		z.timer = nil
	}
}

func (z *tvZap) cancel() {
	z.mu.Lock()
	had := z.input != ""
	z.clearLocked()
	z.mu.Unlock()
	if had {
		z.onInput("")
	}
}

func (z *tvZap) lookup(input string) int {
	iv, ierr := strconv.Atoi(input)
	for i, ch := range z.chans {
		num := strings.TrimSpace(ch.Number)
		if num == "" {
			num = strconv.Itoa(i + 1)
		}
		if num == input {
			return i
		}
		if ierr == nil {
			if nv, err := strconv.Atoi(num); err == nil && nv == iv {
				return i
			}
		}
	}
	return -1
}

func (z *tvZap) commit(seq uint64) {
	z.mu.Lock()
	if seq != z.seq || z.input == "" {
		z.mu.Unlock()
		return
	}
	input := z.input
	z.mu.Unlock()
	if idx := z.lookup(input); idx >= 0 {
		z.tune(idx)
	} else {
		z.bs.traceSystem.Trace(trace.TRACE_DEBUG, "TV",
			"numeric zap: no channel numbered %q", input)
		z.cancel()
	}
}

func (z *tvZap) digit(d int) {
	z.mu.Lock()
	if len(z.input) >= numericZapMaxDigits {
		z.mu.Unlock()
		return
	}
	z.input += string(rune('0' + d))
	z.seq++
	seq := z.seq
	input := z.input
	if z.timer != nil {
		z.timer.Stop()
	}
	z.timer = time.AfterFunc(numericZapTimeout, func() {
		z.commit(seq)
	})
	z.mu.Unlock()
	z.onInput(input)
}

// tvTracks — audio/subtitle track state: the deserialized provider
// track list, the model nodes the OSD binds, and the codec scalars
// mirrored into the media-info tree.
type tvTracks struct {
	pm        *propcore.PropManager
	audioProp *propcore.Prop
	subProp   *propcore.Prop
	miVCodec  *propcore.Prop
	miFPS     *propcore.Prop
	miACodec  *propcore.Prop

	list    []tvTrack
	lastRaw string
}

func (t *tvTracks) rebuildNodes() {
	pm := t.pm
	pm.DestroyChilds(t.audioProp)
	pm.DestroyChilds(t.subProp)
	subOn := false
	for _, tr := range t.list {
		if tr.Type == tvTrackTypeSubtitle && tr.Selected {
			subOn = true
		}
	}
	add := func(parent *propcore.Prop, id, title string, sel bool) {
		n := pm.CreateEx(nil, "", nil, false, false)
		pm.SetStringEx(pm.CreateEx(n, "trackId", nil, false, false),
			nil, id, propcore.StringUTF8)
		pm.SetStringEx(pm.CreateEx(n, "title", nil, false, false),
			nil, title, propcore.StringUTF8)
		s := 0
		if sel {
			s = 1
		}
		pm.SetIntEx(pm.CreateEx(n, "sel", nil, false, false), nil, s)
		pm.SetParentEx(n, parent, nil, "")
	}
	add(t.subProp, "", "Off", !subOn)
	for _, tr := range t.list {
		switch tr.Type {
		case tvTrackTypeAudio:
			add(t.audioProp, tr.ID, tvTrackTitle(tr), tr.Selected)
		case tvTrackTypeSubtitle:
			add(t.subProp, tr.ID, tvTrackTitle(tr), tr.Selected)
		}
	}
}

func (t *tvTracks) refresh() {
	pm := t.pm
	raw := arch.AndroidTvTracks()
	if raw == "" || raw == t.lastRaw {
		return
	}
	t.lastRaw = raw
	var parsed []tvTrack
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return
	}
	t.list = parsed
	t.rebuildNodes()

	var v *tvTrack
	var au *tvTrack
	for i := range t.list {
		tr := &t.list[i]
		if tr.Type == tvTrackTypeVideo && (v == nil || tr.Selected) {
			v = tr
		}
		if tr.Type == tvTrackTypeAudio && (au == nil || tr.Selected) {
			au = tr
		}
	}
	if v != nil {
		codec := v.Enc
		if codec == "" {
			codec = "video"
		}
		if v.W > 0 && v.H > 0 {
			codec = fmt.Sprintf("%s %dx%d", codec, v.W, v.H)
		}
		pm.SetStringEx(t.miVCodec, nil, codec, propcore.StringUTF8)
		if v.FPS > 0 {
			pm.SetFloatEx(t.miFPS, nil, float32(v.FPS))
		}
	}
	if au != nil {
		codec := strings.TrimSpace(au.Enc + " " + au.Lang)
		if codec == "" {
			codec = "audio"
		}
		if au.Ch > 0 {
			codec = fmt.Sprintf("%s %dch", codec, au.Ch)
		}
		pm.SetStringEx(t.miACodec, nil, codec, propcore.StringUTF8)
	}
}

func (t *tvTracks) selectTrack(typ int, id string) {
	arch.AndroidTvSelectTrack(typ, id)
	for i := range t.list {
		if t.list[i].Type == typ {
			t.list[i].Selected = t.list[i].ID == id
		}
	}
	t.rebuildNodes()
}

// tvMediaInfo — the media-info tree the OSD reads while a channel
// plays (TvView bypasses the media pipeline, so the guide populates
// it itself). nil props mean the media tree does not exist on this
// build; every writer tolerates that.
type tvMediaInfo struct {
	pm     *propcore.PropManager
	url    *propcore.Prop
	format *propcore.Prop
	vcodec *propcore.Prop
	fps    *propcore.Prop
	acodec *propcore.Prop
	info   *propcore.Prop
}

// tvGuideMediaInfo — same TvTrackInfo-based population the play page
// had: hooks the guide into the global media.current tree, voiding
// the pipeline-owned scalars that make no sense for a TvView.
func tvGuideMediaInfo(pm *propcore.PropManager) *tvMediaInfo {
	mi := &tvMediaInfo{pm: pm}
	global := pm.GetGlobal()
	if global == nil {
		return mi
	}
	media := pm.Find(global, "media")
	if media == nil {
		return mi
	}
	curP := pm.Find(media, "current")
	if curP == nil {
		return mi
	}
	mi.url = pm.CreateEx(curP, "url", nil, false, false)
	im := pm.CreateEx(curP, "metadata", nil, false, false)
	mi.format = pm.CreateEx(im, "format", nil, false, false)
	iv := pm.CreateEx(curP, "video", nil, false, false)
	mi.vcodec = pm.CreateEx(iv, "codec", nil, false, false)
	mi.fps = pm.CreateEx(curP, "fps", nil, false, false)
	ia := pm.CreateEx(curP, "audio", nil, false, false)
	mi.acodec = pm.CreateEx(ia, "codec", nil, false, false)
	io := pm.CreateEx(curP, "io", nil, false, false)
	mi.info = pm.CreateEx(io, "infoNodes", nil, false, false)
	ivoid := func(p *propcore.Prop, name string) {
		pm.SetVoidEx(pm.CreateEx(p, name, nil,
			false, false), nil)
	}
	ivoid(iv, "bitrate")
	ivoid(iv, "dqlen")
	ivoid(ia, "bitrate")
	ivoid(ia, "dqlen")
	ivoid(curP, "avdiff")
	ivoid(curP, "avdiffError")
	if buf := pm.CreateEx(curP, "buffer", nil, false,
		false); buf != nil {
		ivoid(buf, "current")
		ivoid(buf, "limit")
		ivoid(buf, "delay")
	}
	return mi
}

func (m *tvMediaInfo) clear() {
	for _, q := range []*propcore.Prop{m.url, m.format,
		m.vcodec, m.fps, m.acodec} {
		if q != nil {
			m.pm.SetVoidEx(q, nil)
		}
	}
	if m.info != nil {
		m.pm.DestroyChilds(m.info)
	}
}

func (m *tvMediaInfo) addInfo(title, info string) {
	if m.info == nil {
		return
	}
	n := m.pm.CreateEx(nil, "", nil, false, false)
	m.pm.SetStringEx(m.pm.CreateEx(n, "title", nil, false, false),
		nil, title, propcore.StringUTF8)
	m.pm.SetStringEx(m.pm.CreateEx(n, "info", nil, false, false),
		nil, info, propcore.StringUTF8)
	m.pm.SetParentEx(n, m.info, nil, "")
}

func (m *tvMediaInfo) setChannel(ch tvChannel) {
	m.pm.SetStringEx(m.url, nil, tvPlayURL(ch), propcore.StringUTF8)
	m.pm.SetStringEx(m.format, nil, "Live TV", propcore.StringUTF8)
	m.pm.DestroyChilds(m.info)
	m.addInfo("Channel", ch.Name)
	m.addInfo("Input", ch.InputID)
}

// tvTimeshift — timeshift window state: the provider start/current
// cursors in milliseconds, the derived position, and the OSD props
// they mirror into. start/cur/posMs are typed atomics: the ticker
// goroutine writes them while the eventsink reads them, and on
// 32-bit ARM a plain int64 in a struct has no alignment guarantee.
type tvTimeshift struct {
	pm   *propcore.PropManager
	posP *propcore.Prop
	bufP *propcore.Prop
	txtP *propcore.Prop

	start atomic.Int64
	cur   atomic.Int64
	posMs atomic.Int64
}

func (t *tvTimeshift) poll() {
	pm := t.pm
	s := arch.AndroidTvTimeshift()
	if s == "" {
		return
	}
	var st, cu int64
	if n, _ := fmt.Sscanf(s, "%d;%d", &st, &cu); n != 2 {
		return
	}
	t.start.Store(st)
	t.cur.Store(cu)
	now := time.Now().UnixMilli()
	behind := now - cu
	if behind < 0 {
		behind = 0
	}
	buf := cu - st
	if buf < 0 {
		buf = 0
	}
	win := now - st
	if win < buf {
		win = buf
	}
	t.posMs.Store(buf)
	pm.SetFloatEx(t.posP, nil, float32(buf)/1000)
	pm.SetFloatEx(t.bufP, nil, float32(win)/1000)
	if behind < 3000 {
		pm.SetStringEx(t.txtP, nil,
			fmt.Sprintf("LIVE · buffer %d:%02d",
				buf/60000, buf/1000%60), propcore.StringUTF8)
	} else {
		pm.SetStringEx(t.txtP, nil,
			fmt.Sprintf("-%d:%02d · buffer %d:%02d",
				behind/60000, behind/1000%60,
				buf/60000, buf/1000%60), propcore.StringUTF8)
	}
}

// tvGuideRow — one channel row of the guide grid: metadata props the
// view binds plus the rendered-state signature used to skip rebuilds.
type tvGuideRow struct {
	ch                tvChannel
	xidx              int
	gridcells         *propcore.Prop
	sig               string
	winStart, winStop *propcore.Prop
	winTitle, winDesc *propcore.Prop
}

// tvGrid — the guide grid machinery: ruler slots, per-channel clipped
// cells, the tuned channel's now/next scalars, the scroll offset and
// the cached native+XMLTV schedule everything redraws from.
type tvGrid struct {
	bs   *BackendSystem
	pm   *propcore.PropManager
	rows []tvGuideRow
	cur  *atomic.Int32

	slotsProp   *propcore.Prop
	nowoffProp  *propcore.Prop
	nowunixProp *propcore.Prop

	znStart, znStop, znTitle, znDesc *propcore.Prop
	zxStart, zxStop, zxTitle         *propcore.Prop

	shift atomic.Int64

	// fetchMu serializes the slow provider reads only; renderMu
	// covers the cache swap plus the prop-tree redraw. The split is
	// what keeps grid scrolling responsive: a left/right key repeat
	// never waits for a multi-second XMLTV dump of a large lineup,
	// only for the redraw already in flight.
	fetchMu    sync.Mutex
	renderMu   sync.Mutex
	lastNative map[int64][]epg.Event
	lastGuide  *epg.Guide
}

// writeNowNext — info-card EPG scalars for the tuned channel.
func (g *tvGrid) writeNowNext(evs []epg.Event, now time.Time) {
	pm := g.pm
	u := now.Unix()
	var curE, nextE *epg.Event
	for i := range evs {
		e := &evs[i]
		if curE == nil && e.Start <= u && e.Stop > u {
			curE = e
			continue
		}
		if nextE == nil && e.Start > u {
			nextE = e
			break
		}
	}
	setE := func(start, stop, title, desc *propcore.Prop,
		e *epg.Event) {
		if e == nil {
			pm.SetIntEx(start, nil, 0)
			pm.SetIntEx(stop, nil, 0)
			pm.SetStringEx(title, nil, "", propcore.StringUTF8)
			if desc != nil {
				pm.SetStringEx(desc, nil, "", propcore.StringUTF8)
			}
			return
		}
		pm.SetIntEx(start, nil, int(e.Start))
		pm.SetIntEx(stop, nil, int(e.Stop))
		pm.SetStringEx(title, nil, e.Title, propcore.StringUTF8)
		if desc != nil {
			pm.SetStringEx(desc, nil, e.Desc, propcore.StringUTF8)
		}
	}
	setE(g.znStart, g.znStop, g.znTitle, g.znDesc, curE)
	setE(g.zxStart, g.zxStop, g.zxTitle, nil, nextE)
}

// channelEvents — merged native+XMLTV schedule for one channel,
// window starting an hour in the past so the grid's past slot
// and the still-airing programme are covered.
func (g *tvGrid) channelEvents(ch tvChannel,
	native map[int64][]epg.Event, gd *epg.Guide,
	now time.Time) []epg.Event {
	from := now.Add(-time.Hour)
	end := now.Add(24 * time.Hour)
	evs := tvNativeEventsFor(native, ch, from, end)
	if gd != nil {
		evs = tvMergeEvents(evs, gd.EventsFor(ch.Name, from, end))
	}
	return evs
}

// fill — rebuild ruler + per-channel gridcells, skipping channels
// whose rendered state is unchanged. The signature must include the
// window start: at half-hour boundaries the grid shifts even when
// the schedule does not. shift is the manual horizontal scroll of
// the guide window in minutes (left/right in the grid), clamped to
// [0, 20h]: the rolling window covers the near past already and the
// schedule reaches ~24 h ahead, so shifting backwards makes little
// sense.
func (g *tvGrid) fill(native map[int64][]epg.Event, gd *epg.Guide) {
	pm := g.pm
	now := time.Now()
	pm.SetIntEx(g.nowunixProp, nil, int(now.Unix()))
	w0, _ := tvGridWindow(now)
	w0 += g.shift.Load() * 60
	pm.SetIntEx(g.nowoffProp, nil,
		int((now.Unix()-w0)/60))
	// Ruler — one 30-minute slot per cell.
	pm.DestroyChilds(g.slotsProp)
	for t := w0; t < w0+tvGridSpan; t += 1800 {
		n := pm.CreateEx(nil, "", nil, false, false)
		m := pm.CreateEx(n, "metadata", nil, false, false)
		pm.SetIntEx(pm.CreateEx(m, "start", nil, false, false),
			nil, int(t))
		pm.SetIntEx(pm.CreateEx(m, "stop", nil, false, false),
			nil, int(t+1800))
		pm.SetIntEx(pm.CreateEx(m, "w", nil, false, false),
			nil, 30)
		pm.SetParentEx(n, g.slotsProp, nil, "")
	}
	for i := range g.rows {
		evs := g.channelEvents(g.rows[i].ch, native, gd, now)
		sig := epgEventsSig(evs, now) +
			fmt.Sprintf("@%d", w0)
		if int(g.cur.Load()) == i {
			g.writeNowNext(evs, now)
		}
		if sig == g.rows[i].sig {
			continue
		}
		g.rows[i].sig = sig
		pm.DestroyChilds(g.rows[i].gridcells)
		cells := tvGridCells(evs, now, g.shift.Load())
		first := -1
		curCell := -1
		for ci, c := range cells {
			if !c.Empty && first < 0 {
				first = ci
			}
			if c.Cur {
				curCell = ci
			}
			n := pm.CreateEx(nil, "", nil, false, false)
			m := pm.CreateEx(n, "metadata", nil, false, false)
			pm.SetStringEx(pm.CreateEx(m, "title", nil,
				false, false), nil, c.Title, propcore.StringUTF8)
			pm.SetIntEx(pm.CreateEx(m, "start", nil,
				false, false), nil, int(c.Start))
			pm.SetIntEx(pm.CreateEx(m, "stop", nil,
				false, false), nil, int(c.Stop))
			pm.SetIntEx(pm.CreateEx(m, "estart", nil,
				false, false), nil, int(c.EStart))
			pm.SetIntEx(pm.CreateEx(m, "estop", nil,
				false, false), nil, int(c.EStop))
			v := 0
			if c.Cur {
				v = 1
			}
			pm.SetIntEx(pm.CreateEx(m, "cur", nil,
				false, false), nil, v)
			v = 0
			if c.Empty {
				v = 1
			}
			pm.SetIntEx(pm.CreateEx(m, "empty", nil,
				false, false), nil, v)
			pm.SetIntEx(pm.CreateEx(m, "xidx", nil,
				false, false), nil, g.rows[i].xidx)
			pm.SetParentEx(n, g.rows[i].gridcells, nil, "")
		}
		// Strip programme — the cell on air now when it is
		// inside the window (it is the one the row highlights),
		// otherwise the first programme of the scrolled window.
		sel := first
		if curCell >= 0 {
			sel = curCell
		}
		if sel >= 0 {
			c := cells[sel]
			pm.SetIntEx(g.rows[i].winStart, nil, int(c.EStart))
			pm.SetIntEx(g.rows[i].winStop, nil, int(c.EStop))
			pm.SetStringEx(g.rows[i].winTitle, nil, c.Title,
				propcore.StringUTF8)
			pm.SetStringEx(g.rows[i].winDesc, nil, c.Desc,
				propcore.StringUTF8)
		} else {
			pm.SetIntEx(g.rows[i].winStart, nil, 0)
			pm.SetIntEx(g.rows[i].winStop, nil, 0)
			pm.SetStringEx(g.rows[i].winTitle, nil, "",
				propcore.StringUTF8)
			pm.SetStringEx(g.rows[i].winDesc, nil, "",
				propcore.StringUTF8)
		}
	}
}

// refreshEPG — re-read the provider schedule and redraw. The fetch
// runs outside the render lock on purpose: it is the slow part
// (provider dump + XMLTV download) and must not block scrolling.
func (g *tvGrid) refreshEPG(chans []tvChannel, onGuide func(*epg.Guide)) {
	// fetchMu is held across the render too: not to block scrolling
	// (it never takes fetchMu) but to keep concurrent refreshes fully
	// ordered — otherwise a slow fetch finishing late could overwrite
	// a newer schedule with a stale one.
	g.fetchMu.Lock()
	defer g.fetchMu.Unlock()
	native := g.bs.tvLoadNativeEPG()
	gd := g.bs.tvGuideGet(chans, onGuide)

	g.renderMu.Lock()
	defer g.renderMu.Unlock()
	g.lastNative, g.lastGuide = native, gd
	g.fill(native, gd)
}

// refreshCache — minute ticks must advance the rolling window and
// programme progress, but that does not require dumping and
// unmarshalling the provider's whole programme table every time.
// Use the cached schedule here; refreshEPG re-reads the provider
// on a slower clock.
func (g *tvGrid) refreshCache() {
	g.renderMu.Lock()
	defer g.renderMu.Unlock()
	g.fill(g.lastNative, g.lastGuide)
}

// shiftBy — cheap window re-render on left/right scroll: reuses the
// last fetched schedule instead of re-querying the provider on every
// key repeat.
func (g *tvGrid) shiftBy(d int64) {
	g.renderMu.Lock()
	defer g.renderMu.Unlock()
	v := g.shift.Load() + d
	if v < 0 {
		v = 0
	}
	if v > 20*60 {
		v = 20 * 60
	}
	if v == g.shift.Load() && d != 0 {
		return
	}
	g.shift.Store(v)
	g.fill(g.lastNative, g.lastGuide)
}
