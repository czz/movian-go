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
// they mirror into. start/cur/posMs are accessed atomically.
type tvTimeshift struct {
	pm   *propcore.PropManager
	posP *propcore.Prop
	bufP *propcore.Prop
	txtP *propcore.Prop

	start int64
	cur   int64
	posMs int64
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
	atomic.StoreInt64(&t.start, st)
	atomic.StoreInt64(&t.cur, cu)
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
	atomic.StoreInt64(&t.posMs, buf)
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
