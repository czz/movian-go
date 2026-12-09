//go:build android

package core

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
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
