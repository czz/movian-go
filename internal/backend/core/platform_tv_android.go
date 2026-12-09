//go:build android

package core

// TV Input Framework backend — "tvinput:" URLs. New in Go: upstream C
// has no TIF support (Tvheadend via HTSP was its answer). Channels come
// from the system TvProvider — whatever TvInputService published them
// (OEM tuner, IPTV, streaming inputs). Playback happens in a TvView
// owned by GLWActivity: the surface renders below the translucent GLW
// layer, exactly like the video renderer.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/czz/movian-go/internal/epg"

	"github.com/czz/movian-go/internal/arch"
	"github.com/czz/movian-go/internal/db/kvstore"
	"github.com/czz/movian-go/internal/event"
	propcore "github.com/czz/movian-go/internal/prop"
	"github.com/czz/movian-go/internal/trace"
)

// tvOpenError — inline nav_open_error equivalent (navigator can't be
// imported from backend/core — import cycle).
func tvOpenError(pm *propcore.PropManager, root *propcore.Prop,
	msg string) error {
	model := pm.CreateEx(root, "model", nil, false, false)
	pm.RefInc(model)
	pm.SetStringEx(pm.CreateEx(model, "type", nil, false, false),
		nil, "openerror", propcore.StringUTF8)
	pm.SetIntEx(pm.CreateEx(model, "loading", nil, false, false),
		nil, 0)
	pm.SetStringEx(pm.CreateEx(model, "error", nil, false, false),
		nil, msg, propcore.StringUTF8)
	pm.SetIntEx(pm.CreateEx(root, "directClose", nil, false, false),
		nil, 1)
	pm.RefDec(model)
	return nil
}

// tvInput — one TvInputService from Tv.listInputs() (JSON).
type tvInput struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Passthrough bool   `json:"passthrough"`
	Setup       bool   `json:"setup"`
}

// tvChannel — one browsable TvProvider channel from Tv.listChannels().
// URI is optional: when set (discovered vendor channel maps, e.g. TIM
// box /mnt/dtvfs/live/dvb:<triplet>) it tunes the raw feeder URI and
// the rowid is only a list key — it goes stale on rescan, the URI
// survives because the triplet is the vendor's stable service id.
type tvChannel struct {
	ID      int64  `json:"id"`
	InputID string `json:"inputId"`
	Name    string `json:"name"`
	Number  string `json:"number"`
	URI     string `json:"uri,omitempty"`
}

// tvLoadChannels fetches the channel list from the configured source:
// "auto"/"provider" → the system TvProvider (Java side, incl. its
// discovered-channels sidecar); "file" → only the JSON channel map
// picked in settings:livetv; "merge" → file entries followed by the
// provider's, deduplicated.
func (bs *BackendSystem) tvLoadChannels() []tvChannel {
	src := bs.tvChannelSource()
	if src != tvSrcAuto && src != tvSrcProvider {
		if chans := bs.tvLoadChannelsFromFile(); chans != nil {
			if src == tvSrcFile {
				return chans
			}
			return mergeTvChannels(chans, bs.tvLoadProviderChannels())
		}
		bs.traceSystem.Trace(trace.TRACE_ERROR, "TV",
			"channel list file %q unreadable or empty", bs.tvKvGet("chanList"))
		if src == tvSrcMerge {
			return bs.tvLoadProviderChannels()
		}
		return nil
	}
	return bs.tvLoadProviderChannels()
}

// tvLoadProviderChannels — TvProvider channels via the Java side.
func (bs *BackendSystem) tvLoadProviderChannels() []tvChannel {
	if arch.AndroidGetPermission(
		"android.permission.READ_TV_LISTINGS", true) == 0 {
		bs.traceSystem.Trace(trace.TRACE_DEBUG, "TV",
			"READ_TV_LISTINGS denied — provider rows limited")
	}
	raw := arch.AndroidTvListChannels()
	var chans []tvChannel
	if err := json.Unmarshal([]byte(raw), &chans); err != nil {
		bs.traceSystem.Trace(trace.TRACE_ERROR, "TV",
			"listChannels failed: %v raw=%q", err, raw)
		return nil
	}
	sortTvChannels(chans)
	return chans
}

// sortTvChannels — Logical Channel Numbering: order by numeric
// "number" when the source publishes it (TvContract
// COLUMN_DISPLAY_NUMBER, the sidecar, or the channel list file).
// Unnumbered entries keep their discovery order at the tail — a
// stable sort keeps zap indices consistent everywhere.
func sortTvChannels(chans []tvChannel) {
	sort.SliceStable(chans, func(a, b int) bool {
		na, ea := strconv.Atoi(chans[a].Number)
		nb, eb := strconv.Atoi(chans[b].Number)
		if ea == nil && eb == nil {
			return na < nb
		}
		return ea == nil
	})
}

// tvLoadInputs fetches the input list from the Java side.
func (bs *BackendSystem) tvLoadInputs() []tvInput {
	raw := arch.AndroidTvListInputs()
	var inputs []tvInput
	if err := json.Unmarshal([]byte(raw), &inputs); err != nil {
		bs.traceSystem.Trace(trace.TRACE_ERROR, "TV",
			"listInputs failed: %v raw=%q", err, raw)
		return nil
	}
	return inputs
}

// tvOpen — backend Open for "tvinput:" URLs:
//
//	tvinput:                    → channel list page
//	tvinput:setup               → first input's setup activity (channel scan)
//	tvinput:play/<input>/<id>   → tune TvView to the channel, minimal OSD page
func (bs *BackendSystem) tvOpen(page any, url0 string, sync bool) error {
	pm := bs.propManager
	propRoot, ok := page.(*propcore.Prop)
	if !ok {
		return fmt.Errorf("tvinput: backend cannot handle non-prop page")
	}
	path := strings.TrimPrefix(url0, "tvinput:")

	switch {
	case strings.HasPrefix(path, "play/"):
		return bs.tvGuidePage(propRoot, path[len("play/"):])

	case strings.HasPrefix(path, "setup"):
		// Optional explicit input id after "setup/".
		inputID := ""
		if rest := strings.TrimPrefix(path, "setup/"); rest != path {
			if un, err := url.PathUnescape(rest); err == nil {
				inputID = un
			}
		}
		if inputID == "" {
			for _, in := range bs.tvLoadInputs() {
				if in.Setup {
					inputID = in.ID
					break
				}
			}
		}
		if inputID == "" || !arch.AndroidTvSetup(inputID) {
			return tvOpenError(pm, propRoot,
				"No TV input provides a setup activity")
		}
		// Like androidsettings: the system activity is now in front;
		// self-close so BACK lands on the channel list.
		pm.SetIntEx(pm.CreateEx(propRoot, "close", nil, false, false),
			nil, 1)
		return nil
	}

	return bs.tvGuidePage(propRoot, "")
}

// ---- shared TV session state ----------------------------------------
// The channel list page (PiP) and the play page (fullscreen) share one
// TvView session. tvTunedKey tracks what's tuned so page hand-offs
// don't retune; tvGuide caches the XMLTV guide across page opens.
var (
	tvTunedKey      string
	tvGuideMu       sync.Mutex
	tvGuide         *epg.Guide
	tvGuideAt       time.Time // last successful fetch
	tvGuideTryAt    time.Time // last attempt (rate-limits retries)
	tvGuideFetching atomic.Bool
	tvGuideURL      string
)

// tvGuideMaxAge — the upstream XMLTV feed is regenerated with
// schedule corrections during the day; refetch instead of serving
// the same document for the whole process lifetime.
// tvGuideRetryAfter — floor between attempts when fetches fail.
const (
	tvGuideMaxAge     = 3 * time.Hour
	tvGuideRetryAfter = 5 * time.Minute
)

// tvEPGURL — XMLTV source: kvstore override, primed by the channels
// sidecar's "epg" field.
func (bs *BackendSystem) tvEPGURL() string {
	if tvGuideURL != "" {
		return tvGuideURL
	}
	u := ""
	if bs.kvstore != nil {
		u = bs.kvstore.UrlOptGetString("tvinput:store",
			kvstore.DomainPlugin, "epgUrl")
	}
	// The Java sidecar is only a fallback default: a user-configured
	// URL (settings:livetv) must win, or the field would silently
	// revert on boxes whose vendor ships a discovered-channels
	// sidecar with its own epgUrl.
	if u == "" {
		if v := arch.AndroidTvEpgURL(); v != "" {
			u = v
			if bs.kvstore != nil {
				bs.kvstore.UrlOptSet("tvinput:store", kvstore.DomainPlugin,
					"epgUrl", kvstore.SetString, u)
			}
		}
	}
	tvGuideURL = u
	return u
}

// tvGuideGet — returns the cached guide (possibly stale) and kicks
// off a background fetch when there is none, when it is older than
// tvGuideMaxAge, or after tvGuideRetryAfter since a failed attempt.
// onLoaded (may be nil) runs when the async fetch lands.
func (bs *BackendSystem) tvGuideGet(chans []tvChannel,
	onLoaded func(*epg.Guide)) *epg.Guide {
	now := time.Now()
	url := bs.tvEPGURL()
	tvGuideMu.Lock()
	g := tvGuide
	expired := g == nil || now.Sub(tvGuideAt) >= tvGuideMaxAge
	attempted := now.Sub(tvGuideTryAt) < tvGuideRetryAfter
	if expired && !attempted && url != "" &&
		tvGuideFetching.CompareAndSwap(false, true) {
		tvGuideTryAt = now
		tvGuideMu.Unlock()
		go func() {
			defer tvGuideFetching.Store(false)
			names := make([]string, len(chans))
			for i := range chans {
				names[i] = chans[i].Name
			}
			ctx, cancel := context.WithTimeout(context.Background(),
				60*time.Second)
			defer cancel()
			fresh, err := epg.FetchXMLTV(ctx, bs.tvEPGURL(),
				epg.KeepForNames(names))
			if err != nil {
				bs.traceSystem.Trace(trace.TRACE_ERROR, "TV",
					"epg fetch %s: %v", tvGuideURL, err)
				return
			}
			tvGuideMu.Lock()
			tvGuide = fresh
			tvGuideAt = time.Now()
			tvGuideMu.Unlock()
			bs.traceSystem.Trace(trace.TRACE_DEBUG, "TV",
				"epg guide loaded: %s", tvGuideURL)
			if onLoaded != nil {
				onLoaded(fresh)
			}
		}()
		return g
	}
	tvGuideMu.Unlock()
	return g
}

type tvProgramRow struct {
	ChannelID   int64  `json:"channelId"`
	Title       string `json:"title"`
	Description string `json:"desc"`
	Start       int64  `json:"start"`
	Stop        int64  `json:"stop"`
}

func (bs *BackendSystem) tvLoadNativeEPG() map[int64][]epg.Event {
	raw := arch.AndroidTvProgramsAll()
	if raw == "" || raw == "[]" {
		return nil
	}
	var rows []tvProgramRow
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		bs.traceSystem.Trace(trace.TRACE_ERROR, "TV",
			"programsAll failed: %v raw=%q", err, raw)
		return nil
	}
	out := make(map[int64][]epg.Event)
	for i := range rows {
		if rows[i].ChannelID <= 0 || rows[i].Start <= 0 ||
			rows[i].Stop <= rows[i].Start {
			continue
		}
		out[rows[i].ChannelID] = append(out[rows[i].ChannelID], epg.Event{
			Title: rows[i].Title,
			Desc:  rows[i].Description,
			Start: rows[i].Start / 1000,
			Stop:  rows[i].Stop / 1000,
		})
	}
	return out
}

func tvNativeEventsFor(native map[int64][]epg.Event, ch tvChannel,
	from, to time.Time) []epg.Event {
	if ch.ID <= 0 {
		return nil
	}
	lo, hi := from.Unix(), to.Unix()
	var out []epg.Event
	for _, e := range native[ch.ID] {
		if e.Stop <= lo {
			continue
		}
		if e.Start >= hi {
			break
		}
		out = append(out, e)
	}
	return out
}

// tvTuneChannel — tune, deduplicated by channel key across page
// openings.
func (bs *BackendSystem) tvTuneChannel(ch tvChannel) {
	// Media-URI channels without a provider rowid play through
	// movian's own pipeline (their item URL is the media URL
	// itself) — nothing to feed the TvView. Rowid channels must
	// continue to the real tune below.
	if ch.ID <= 0 && tvIsMediaURI(ch.URI) {
		return
	}
	// The TvView session renders outside the media-pipe system, so no
	// MpBecomePrimary runs to stop a previous primary (radio/audio
	// file). Stop it explicitly, exactly like a pipe-based playback
	// becoming primary would.
	if bs.mediaSys != nil {
		bs.mediaSys.MediaStopPrimary(bs.propManager)
	}
	key := ch.InputID + "|" + ch.URI
	if ch.URI == "" {
		key = fmt.Sprintf("%s|%d", ch.InputID, ch.ID)
	}
	if tvTunedKey == key && arch.AndroidTvIsTuned() {
		return
	}
	// Prefer the provider rowid when real (file-loaded channels get
	// negative synthetic ids): it is the tune path that has always
	// worked on vendor boxes — a raw uri is only the fallback.
	if ch.ID > 0 && ch.InputID != "" {
		arch.AndroidTvTune(ch.InputID, ch.ID)
	} else if ch.URI != "" {
		arch.AndroidTvTuneUri(ch.InputID, ch.URI)
	} else {
		arch.AndroidTvTune(ch.InputID, ch.ID)
	}
	tvTunedKey = key
}

// tvRelease — stop the session and restore the fullscreen rect.
func (bs *BackendSystem) tvRelease() {
	arch.AndroidTvUntune()
	tvTunedKey = ""
	arch.AndroidTvSetVideoRect(0, 0, 0, 0)
}

// tvPlayURL — canonical play URL for a channel. Input id goes in
// unescaped: the guide page matches it as a literal prefix, and a
// decoded '%2F' inside it would be indistinguishable from the path
// separator.
// Media URIs (file:///mnt/dtvfs/…, http://…) play through
// movian's own pipeline: wrap in video: so the video backend
// opens them directly — a raw file:// URL would just hit the
// file browser (the dvb node has no extension to sniff).
// Only when the channel lacks a real provider rowid: a positive
// id always wins the TvView tune path (proven on vendor boxes).
func tvPlayURL(ch tvChannel) string {
	if ch.ID <= 0 && tvIsMediaURI(ch.URI) {
		return "video:" + ch.URI
	}
	tail := fmt.Sprintf("%d", ch.ID)
	if ch.URI != "" {
		tail = url.PathEscape(ch.URI)
	}
	return "tvinput:play/" + ch.InputID + "/" + tail
}

// tvChanKey — stable identity of a channel across app runs, used to
// persist the last watched channel in kvstore.
func tvChanKey(ch tvChannel) string {
	if ch.ID > 0 {
		return fmt.Sprintf("%s/%d", ch.InputID, ch.ID)
	}
	return ch.InputID + "/" + ch.URI
}

// tvTrack — one TvTrackInfo row from Tv.tracks() (JSON).
type tvTrack struct {
	Type     int     `json:"type"` // TvTrackInfo: 0 video, 1 audio, 2 subtitle
	ID       string  `json:"id"`
	Lang     string  `json:"lang"`
	Desc     string  `json:"desc"`
	Selected bool    `json:"selected"`
	Enc      string  `json:"enc"`
	W        int     `json:"w"`
	H        int     `json:"h"`
	FPS      float64 `json:"fps"`
	Ch       int     `json:"ch"`
	SR       int     `json:"sr"`
}

// TvTrackInfo type constants — the real Android values
// (TYPE_AUDIO=0, TYPE_VIDEO=1, TYPE_SUBTITLE=2); Tv.tracks() passes
// them through verbatim, so they must match exactly.
const (
	tvTrackTypeAudio    = 0
	tvTrackTypeVideo    = 1
	tvTrackTypeSubtitle = 2
)

// tvLoadTracks — audio/subtitle tracks reported by the tuned session.
func tvLoadTracks() []tvTrack {
	raw := arch.AndroidTvTracks()
	if raw == "" {
		return nil
	}
	var tracks []tvTrack
	if err := json.Unmarshal([]byte(raw), &tracks); err != nil {
		return nil
	}
	return tracks
}

// tvTrackTitle — display label for one track in the OSD sidebar:
// language, then description, then raw id.
func tvTrackTitle(t tvTrack) string {
	for _, s := range []string{t.Lang, t.Desc, t.ID} {
		if s != "" {
			return s
		}
	}
	return "?"
}

// ---- unified guide page ------------------------------------------------

// tvGuidePage — the single-page Live TV: video always fullscreen
// behind a semi-transparent EPG grid overlay (design ported from the
// xctv plugin's livetv.view). The grid is the browsing UI and the
// player at once — no separate channel-list page, no PiP: the whole
// screen is already live video. tuneSpec may be empty (open the grid
// without tuning) or a play/ tail (deep-link straight to a channel).
func (bs *BackendSystem) tvGuidePage(propRoot *propcore.Prop,
	tuneSpec string) error {
	pm := bs.propManager

	chans := bs.tvLoadChannels()
	if len(chans) == 0 {
		// Empty provider — offer the input's own setup (e.g. the OEM
		// DVB-T scan) through a plain directory row.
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

	model := pm.CreateEx(propRoot, "model", nil, false, false)
	pm.SetStringEx(pm.CreateEx(model, "type", nil, false, false),
		nil, "tvguide", propcore.StringUTF8)
	meta := pm.CreateEx(model, "metadata", nil, false, false)
	titleProp := pm.CreateEx(meta, "title", nil, false, false)
	pm.SetStringEx(titleProp, nil, "Live TV", propcore.StringUTF8)
	pm.SetIntEx(pm.CreateEx(model, "loading", nil, false, false),
		nil, 0)

	// Grid window model — ruler slots plus the window math the
	// now-line and the date cell bind.
	gridslotsProp := pm.CreateEx(model, "gridslots", nil, false, false)
	gridspanProp := pm.CreateEx(model, "gridspan", nil, false, false)
	nowoffProp := pm.CreateEx(model, "nowoff", nil, false, false)
	nowunixProp := pm.CreateEx(model, "nowunix", nil, false, false)
	pm.SetIntEx(gridspanProp, nil, tvGridSpan/60)
	pm.SetIntEx(nowunixProp, nil, int(time.Now().Unix()))

	// Tuned-channel state for the info card and the player bar.
	// zapurl is not a playable widget source here (the TvView renders
	// behind GLW) — it is the play-URL token the view's visibility
	// bindings test with isVoid: void = nothing tuned yet.
	zapurlProp := pm.CreateEx(model, "zapurl", nil, false, false)
	zapidxProp := pm.CreateEx(model, "zapidx", nil, false, false)
	pm.SetIntEx(zapidxProp, nil, -1)
	zapnumProp := pm.CreateEx(model, "zapnum", nil, false, false)
	zaptitleProp := pm.CreateEx(model, "zaptitle", nil, false, false)
	znStart := pm.CreateEx(model, "zapnowstart", nil, false, false)
	znStop := pm.CreateEx(model, "zapnowstop", nil, false, false)
	znTitle := pm.CreateEx(model, "zapnowtitle", nil, false, false)
	znDesc := pm.CreateEx(model, "zapnowdesc", nil, false, false)
	zxStart := pm.CreateEx(model, "zapnextstart", nil, false, false)
	zxStop := pm.CreateEx(model, "zapnextstop", nil, false, false)
	zxTitle := pm.CreateEx(model, "zapnexttitle", nil, false, false)
	pm.SetIntEx(znStart, nil, 0)
	pm.SetIntEx(znStop, nil, 0)
	pm.SetIntEx(zxStart, nil, 0)
	pm.SetIntEx(zxStop, nil, 0)
	// Media OSD state: same contract the two-page design had —
	// paused, timeshift position/window, zap digit buffer, track lists.
	pausedProp := pm.CreateEx(model, "paused", nil, false, false)
	pm.SetIntEx(pausedProp, nil, 0)
	tsPosProp := pm.CreateEx(model, "tsPos", nil, false, false)
	tsBufProp := pm.CreateEx(model, "tsBuf", nil, false, false)
	tsTextProp := pm.CreateEx(model, "tsText", nil, false, false)
	pm.SetStringEx(tsTextProp, nil, "LIVE", propcore.StringUTF8)
	numinputProp := pm.CreateEx(model, "numinput", nil, false, false)
	pm.SetStringEx(numinputProp, nil, "", propcore.StringUTF8)
	audioTracksProp := pm.CreateEx(model, "audioTracks", nil, false, false)
	subTracksProp := pm.CreateEx(model, "subTracks", nil, false, false)

	// Channel rows — each carries the metadata the grid binds:
	// xidx/num/title plus the gridcells container filled below. The
	// canonical metadata.events list is deliberately not materialized:
	// the unified guide reads only the clipped grid cells and the
	// tuned channel's now/next scalars, and a 24h event tree for every
	// channel costs tens of megabytes of prop nodes on large lineups.
	nodesProp := pm.CreateEx(model, "nodes", nil, false, false)
	type chRow struct {
		ch                tvChannel
		xidx              int
		gridcells         *propcore.Prop
		sig               string
		winStart, winStop *propcore.Prop
		winTitle, winDesc *propcore.Prop
	}
	rows := make([]chRow, len(chans))
	for i, ch := range chans {
		item := pm.CreateEx(nil, "", nil, false, false)
		im := pm.CreateEx(item, "metadata", nil, false, false)
		pm.SetIntEx(pm.CreateEx(im, "xidx", nil, false, false),
			nil, i)
		num := strings.TrimSpace(ch.Number)
		if num == "" {
			num = strconv.Itoa(i + 1)
		}
		pm.SetStringEx(pm.CreateEx(im, "num", nil, false, false),
			nil, num, propcore.StringUTF8)
		pm.SetStringEx(pm.CreateEx(im, "title", nil, false, false),
			nil, ch.Name, propcore.StringUTF8)
		rows[i].gridcells = pm.CreateEx(im, "gridcells", nil,
			false, false)
		rows[i].winStart = pm.CreateEx(im, "winstart", nil,
			false, false)
		rows[i].winStop = pm.CreateEx(im, "winstop", nil,
			false, false)
		rows[i].winTitle = pm.CreateEx(im, "wintitle", nil,
			false, false)
		rows[i].winDesc = pm.CreateEx(im, "windesc", nil,
			false, false)
		rows[i].ch = ch
		rows[i].xidx = i
		pm.SetParentEx(item, nodesProp, nil, "")
	}

	// ---- tuning ----
	var cur atomic.Int32
	cur.Store(-1)

	// zapWriteNowNext — info-card EPG scalars for the tuned channel.
	var zapWriteNowNext func(evs []epg.Event, now time.Time)
	zapWriteNowNext = func(evs []epg.Event, now time.Time) {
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
		setE(znStart, znStop, znTitle, znDesc, curE)
		setE(zxStart, zxStop, zxTitle, nil, nextE)
	}

	// channelEvents — merged native+XMLTV schedule for one channel,
	// window starting an hour in the past so the grid's past slot
	// and the still-airing programme are covered.
	channelEvents := func(ch tvChannel,
		native map[int64][]epg.Event, g *epg.Guide,
		now time.Time) []epg.Event {
		from := now.Add(-time.Hour)
		end := now.Add(24 * time.Hour)
		evs := tvNativeEventsFor(native, ch, from, end)
		if g != nil {
			evs = tvMergeEvents(evs, g.EventsFor(ch.Name, from, end))
		}
		return evs
	}

	// fillGrid — rebuild ruler + per-channel gridcells, skipping
	// channels whose rendered state is unchanged. The
	// signature must include the window start: at half-hour
	// boundaries the grid shifts even when the schedule does not.
	// gridShift — manual horizontal scroll of the guide window in
	// minutes (left/right in the grid), clamped to [0, 20h]: the
	// rolling window covers the near past already and the schedule
	// reaches ~24 h ahead, so shifting backwards makes little sense.
	var gridShift atomic.Int64
	var fillGrid func(native map[int64][]epg.Event, g *epg.Guide)
	fillGrid = func(native map[int64][]epg.Event, g *epg.Guide) {
		now := time.Now()
		pm.SetIntEx(nowunixProp, nil, int(now.Unix()))
		w0, _ := tvGridWindow(now)
		w0 += gridShift.Load() * 60
		pm.SetIntEx(nowoffProp, nil,
			int((now.Unix()-w0)/60))
		// Ruler — one 30-minute slot per cell.
		pm.DestroyChilds(gridslotsProp)
		for t := w0; t < w0+tvGridSpan; t += 1800 {
			n := pm.CreateEx(nil, "", nil, false, false)
			m := pm.CreateEx(n, "metadata", nil, false, false)
			pm.SetIntEx(pm.CreateEx(m, "start", nil, false, false),
				nil, int(t))
			pm.SetIntEx(pm.CreateEx(m, "stop", nil, false, false),
				nil, int(t+1800))
			pm.SetIntEx(pm.CreateEx(m, "w", nil, false, false),
				nil, 30)
			pm.SetParentEx(n, gridslotsProp, nil, "")
		}
		for i := range rows {
			evs := channelEvents(rows[i].ch, native, g, now)
			sig := epgEventsSig(evs, now) +
				fmt.Sprintf("@%d", w0)
			if int(cur.Load()) == i {
				zapWriteNowNext(evs, now)
			}
			if sig == rows[i].sig {
				continue
			}
			rows[i].sig = sig
			pm.DestroyChilds(rows[i].gridcells)
			cells := tvGridCells(evs, now, gridShift.Load())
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
					false, false), nil, rows[i].xidx)
				pm.SetParentEx(n, rows[i].gridcells, nil, "")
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
				pm.SetIntEx(rows[i].winStart, nil, int(c.EStart))
				pm.SetIntEx(rows[i].winStop, nil, int(c.EStop))
				pm.SetStringEx(rows[i].winTitle, nil, c.Title,
					propcore.StringUTF8)
				pm.SetStringEx(rows[i].winDesc, nil, c.Desc,
					propcore.StringUTF8)
			} else {
				pm.SetIntEx(rows[i].winStart, nil, 0)
				pm.SetIntEx(rows[i].winStop, nil, 0)
				pm.SetStringEx(rows[i].winTitle, nil, "",
					propcore.StringUTF8)
				pm.SetStringEx(rows[i].winDesc, nil, "",
					propcore.StringUTF8)
			}
		}
	}

	// Media info — same TvTrackInfo-based population the play page
	// had (TvView bypasses the media pipeline).
	miURL, miFormat, miVCodec, miFPS, miACodec, miInfo :=
		(*propcore.Prop)(nil), (*propcore.Prop)(nil),
		(*propcore.Prop)(nil), (*propcore.Prop)(nil),
		(*propcore.Prop)(nil), (*propcore.Prop)(nil)
	if global := pm.GetGlobal(); global != nil {
		if media := pm.Find(global, "media"); media != nil {
			if curP := pm.Find(media, "current"); curP != nil {
				miURL = pm.CreateEx(curP, "url", nil, false, false)
				im := pm.CreateEx(curP, "metadata", nil, false, false)
				miFormat = pm.CreateEx(im, "format", nil, false, false)
				iv := pm.CreateEx(curP, "video", nil, false, false)
				miVCodec = pm.CreateEx(iv, "codec", nil, false, false)
				miFPS = pm.CreateEx(curP, "fps", nil, false, false)
				ia := pm.CreateEx(curP, "audio", nil, false, false)
				miACodec = pm.CreateEx(ia, "codec", nil, false, false)
				io := pm.CreateEx(curP, "io", nil, false, false)
				miInfo = pm.CreateEx(io, "infoNodes", nil, false, false)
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
			}
		}
	}
	miClear := func() {
		for _, q := range []*propcore.Prop{miURL, miFormat, miVCodec,
			miFPS, miACodec} {
			if q != nil {
				pm.SetVoidEx(q, nil)
			}
		}
		if miInfo != nil {
			pm.DestroyChilds(miInfo)
		}
	}
	miAddInfo := func(title, info string) {
		if miInfo == nil {
			return
		}
		n := pm.CreateEx(nil, "", nil, false, false)
		pm.SetStringEx(pm.CreateEx(n, "title", nil, false, false),
			nil, title, propcore.StringUTF8)
		pm.SetStringEx(pm.CreateEx(n, "info", nil, false, false),
			nil, info, propcore.StringUTF8)
		pm.SetParentEx(n, miInfo, nil, "")
	}
	miSetChannel := func(ch tvChannel) {
		pm.SetStringEx(miURL, nil, tvPlayURL(ch), propcore.StringUTF8)
		pm.SetStringEx(miFormat, nil, "Live TV", propcore.StringUTF8)
		pm.DestroyChilds(miInfo)
		miAddInfo("Channel", ch.Name)
		miAddInfo("Input", ch.InputID)
	}

	// ---- timeshift + tracks (same machinery the play page had) ----
	var (
		paused         atomic.Bool
		tsStart, tsCur int64
		tsPosMs        int64
		tracks         []tvTrack
		lastTracksRaw  string
	)

	rebuildTrackNodes := func() {
		pm.DestroyChilds(audioTracksProp)
		pm.DestroyChilds(subTracksProp)
		subOn := false
		for _, t := range tracks {
			if t.Type == tvTrackTypeSubtitle && t.Selected {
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
		add(subTracksProp, "", "Off", !subOn)
		for _, t := range tracks {
			switch t.Type {
			case tvTrackTypeAudio:
				add(audioTracksProp, t.ID, tvTrackTitle(t), t.Selected)
			case tvTrackTypeSubtitle:
				add(subTracksProp, t.ID, tvTrackTitle(t), t.Selected)
			}
		}
	}

	refreshTracks := func() {
		raw := arch.AndroidTvTracks()
		if raw == "" || raw == lastTracksRaw {
			return
		}
		lastTracksRaw = raw
		var parsed []tvTrack
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return
		}
		tracks = parsed
		rebuildTrackNodes()

		var v *tvTrack
		var au *tvTrack
		for i := range tracks {
			t := &tracks[i]
			if t.Type == tvTrackTypeVideo && (v == nil || t.Selected) {
				v = t
			}
			if t.Type == tvTrackTypeAudio && (au == nil || t.Selected) {
				au = t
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
			pm.SetStringEx(miVCodec, nil, codec, propcore.StringUTF8)
			if v.FPS > 0 {
				pm.SetFloatEx(miFPS, nil, float32(v.FPS))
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
			pm.SetStringEx(miACodec, nil, codec, propcore.StringUTF8)
		}
	}

	selectTrack := func(typ int, id string) {
		arch.AndroidTvSelectTrack(typ, id)
		for i := range tracks {
			if tracks[i].Type == typ {
				tracks[i].Selected = tracks[i].ID == id
			}
		}
		rebuildTrackNodes()
	}

	tsPoll := func() {
		s := arch.AndroidTvTimeshift()
		if s == "" {
			return
		}
		var st, cu int64
		if n, _ := fmt.Sscanf(s, "%d;%d", &st, &cu); n != 2 {
			return
		}
		atomic.StoreInt64(&tsStart, st)
		atomic.StoreInt64(&tsCur, cu)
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
		atomic.StoreInt64(&tsPosMs, buf)
		pm.SetFloatEx(tsPosProp, nil, float32(buf)/1000)
		pm.SetFloatEx(tsBufProp, nil, float32(win)/1000)
		if behind < 3000 {
			pm.SetStringEx(tsTextProp, nil,
				fmt.Sprintf("LIVE · buffer %d:%02d",
					buf/60000, buf/1000%60), propcore.StringUTF8)
		} else {
			pm.SetStringEx(tsTextProp, nil,
				fmt.Sprintf("-%d:%02d · buffer %d:%02d",
					behind/60000, behind/1000%60,
					buf/60000, buf/1000%60), propcore.StringUTF8)
		}
	}

	// ---- numeric zap ----
	const numericZapTimeout = 1800 * time.Millisecond
	const numericZapMaxDigits = 4
	var zapMu sync.Mutex
	var zapInput string
	var zapSeq uint64
	var zapTimer *time.Timer

	zapClearLocked := func() {
		zapInput = ""
		zapSeq++
		if zapTimer != nil {
			zapTimer.Stop()
			zapTimer = nil
		}
	}
	zapCancel := func() {
		zapMu.Lock()
		had := zapInput != ""
		zapClearLocked()
		zapMu.Unlock()
		if had {
			pm.SetStringEx(numinputProp, nil, "", propcore.StringUTF8)
		}
	}

	zapLookup := func(input string) int {
		iv, ierr := strconv.Atoi(input)
		for i, ch := range chans {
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

	var trackTicks int32
	var refreshEPG func()

	tuneIdx := func(i int) {
		if i < 0 || i >= len(chans) {
			return
		}
		zapCancel()
		cur.Store(int32(i))
		ch := chans[i]
		bs.traceSystem.Trace(trace.TRACE_DEBUG, "TV",
			"zap -> %s (%s)", ch.Name, ch.URI)
		pm.SetStringEx(titleProp, nil, ch.Name, propcore.StringUTF8)
		pm.SetIntEx(zapidxProp, nil, i)
		num := strings.TrimSpace(ch.Number)
		if num == "" {
			num = strconv.Itoa(i + 1)
		}
		pm.SetStringEx(zapnumProp, nil, num, propcore.StringUTF8)
		pm.SetStringEx(zaptitleProp, nil, ch.Name, propcore.StringUTF8)
		pm.SetStringEx(zapurlProp, nil, tvPlayURL(ch), propcore.StringUTF8)
		bs.tvKvSet("lastChan", tvChanKey(ch))
		if miURL != nil {
			miSetChannel(ch)
		}
		arch.AndroidTvSetVideoRect(0, 0, 0, 0)
		tvTunedKey = "" // force — dedup is for repeated identical zaps
		bs.tvTuneChannel(ch)
		atomic.StoreInt32(&trackTicks, 0)
		paused.Store(false)
		pm.SetIntEx(pausedProp, nil, 0)
		refreshEPG()
	}

	zapCommit := func(seq uint64) {
		zapMu.Lock()
		if seq != zapSeq || zapInput == "" {
			zapMu.Unlock()
			return
		}
		input := zapInput
		zapMu.Unlock()
		if idx := zapLookup(input); idx >= 0 {
			tuneIdx(idx)
		} else {
			bs.traceSystem.Trace(trace.TRACE_DEBUG, "TV",
				"numeric zap: no channel numbered %q", input)
			zapCancel()
		}
	}

	zapDigit := func(d int) {
		zapMu.Lock()
		if len(zapInput) >= numericZapMaxDigits {
			zapMu.Unlock()
			return
		}
		zapInput += string(rune('0' + d))
		zapSeq++
		seq := zapSeq
		input := zapInput
		if zapTimer != nil {
			zapTimer.Stop()
		}
		zapTimer = time.AfterFunc(numericZapTimeout, func() {
			zapCommit(seq)
		})
		zapMu.Unlock()
		pm.SetStringEx(numinputProp, nil, input, propcore.StringUTF8)
	}

	// ---- EPG refresh ----
	var onGuide func(*epg.Guide)
	var epgMu sync.Mutex
	var lastNative map[int64][]epg.Event
	var lastGuide *epg.Guide
	refreshEPG = func() {
		epgMu.Lock()
		defer epgMu.Unlock()
		native := bs.tvLoadNativeEPG()
		g := bs.tvGuideGet(chans, onGuide)
		lastNative, lastGuide = native, g
		fillGrid(native, g)
	}
	// Minute ticks must advance the rolling window and programme
	// progress, but that does not require dumping and unmarshalling the
	// provider's whole programme table every time. Use the cached
	// schedule here; refreshEPG re-reads the provider on a slower clock.
	refreshEPGCache := func() {
		epgMu.Lock()
		defer epgMu.Unlock()
		fillGrid(lastNative, lastGuide)
	}
	// gridShiftBy — cheap window re-render on left/right scroll:
	// reuses the last fetched schedule instead of re-querying the
	// provider on every key repeat.
	gridShiftBy := func(d int64) {
		epgMu.Lock()
		defer epgMu.Unlock()
		v := gridShift.Load() + d
		if v < 0 {
			v = 0
		}
		if v > 20*60 {
			v = 20 * 60
		}
		if v == gridShift.Load() && d != 0 {
			return
		}
		gridShift.Store(v)
		fillGrid(lastNative, lastGuide)
	}
	onGuide = func(g *epg.Guide) {
		refreshEPG()
	}
	bs.tvGuideGet(chans, onGuide)
	refreshEPG()

	// Fullscreen video behind the grid; no initial tune — the user
	// picks a channel (or zaps) explicitly.
	arch.AndroidTvSetVideoRect(0, 0, 0, 0)

	// Deep-link: tvinput:play/<input>/<id> tunes right away.
	if tuneSpec != "" {
		inputID, tail := "", ""
		for _, in := range bs.tvLoadInputs() {
			if strings.HasPrefix(tuneSpec, in.ID+"/") {
				inputID, tail = in.ID, tuneSpec[len(in.ID)+1:]
				break
			}
		}
		if inputID != "" {
			if idPart, err := url.PathUnescape(tail); err == nil {
				for i, ch := range chans {
					if ch.InputID == inputID &&
						(fmt.Sprintf("%d", ch.ID) == idPart ||
							ch.URI == idPart) {
						tuneIdx(i)
						break
					}
				}
			}
		}
	} else if last := bs.tvKvGet("lastChan"); last != "" {
		// No deep-link: resume the last watched channel, so Live TV
		// opens in watching mode and the grid stays an overlay.
		for i, ch := range chans {
			if tvChanKey(ch) == last {
				tuneIdx(i)
				break
			}
		}
	}

	// Poll timeshift once a second; refresh tracks in the seconds
	// after each tune; re-read the schedule every minute.
	done := make(chan struct{})
	var epgTicks int32
	var nativeEPGTicks int32
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(time.Second):
				if int(cur.Load()) >= 0 {
					tsPoll()
				}
				if atomic.AddInt32(&trackTicks, 1) <= 15 {
					refreshTracks()
				}
				if atomic.AddInt32(&epgTicks, 1) >= 60 {
					atomic.StoreInt32(&epgTicks, 0)
					if atomic.AddInt32(&nativeEPGTicks, 1) >= 15 {
						atomic.StoreInt32(&nativeEPGTicks, 0)
						refreshEPG()
					} else {
						refreshEPGCache()
					}
				}
			}
		}
	}()

	// Seekbar drag — same write/ignore-loop protection as before.
	tsPosProp.Subscribe(func(o any, et propcore.EventType, args ...any) {
		if et != propcore.EventSetFloat || len(args) == 0 {
			return
		}
		v, ok := args[0].(float32)
		if !ok {
			return
		}
		ms := int64(v * 1000)
		diff := ms - atomic.LoadInt64(&tsPosMs)
		if diff < 0 {
			diff = -diff
		}
		start := atomic.LoadInt64(&tsStart)
		if diff <= 1500 || start <= 0 {
			return
		}
		arch.AndroidTvSeekTo(start + ms)
	}, nil, propcore.SubNoInitialUpdate)

	es := pm.CreateEx(model, "eventSink", nil, false, false)
	es.Subscribe(func(o any, et propcore.EventType, args ...any) {
		if et != propcore.EventExtEvent || len(args) == 0 {
			return
		}
		e := event.BaseEvent(args[0])
		if e == nil {
			return
		}
		switch {
		case e.IsAction(event.ACTION_NEXT_CHANNEL):
			if len(chans) > 0 {
				if c := int(cur.Load()); c < 0 {
					tuneIdx(0)
				} else {
					tuneIdx((c + 1) % len(chans))
				}
			}
		case e.IsAction(event.ACTION_PREV_CHANNEL):
			if len(chans) > 0 {
				if c := int(cur.Load()); c < 0 {
					tuneIdx(len(chans) - 1)
				} else {
					tuneIdx((c - 1 + len(chans)) % len(chans))
				}
			}
		case e.IsAction(event.ACTION_PLAYPAUSE):
			if int(cur.Load()) < 0 {
				return
			}
			p := !paused.Load()
			paused.Store(p)
			v := 0
			if p {
				v = 1
			}
			pm.SetIntEx(pausedProp, nil, v)
			arch.AndroidTvPause(p)
		case e.IsAction(event.ACTION_SEEK_BACKWARD):
			tsPoll()
			start, cu := atomic.LoadInt64(&tsStart),
				atomic.LoadInt64(&tsCur)
			if cu-start > 5000 {
				t := cu - 30000
				if t < start {
					t = start
				}
				arch.AndroidTvSeekTo(t)
			}
		case e.IsAction(event.ACTION_SEEK_FORWARD):
			tsPoll()
			t := atomic.LoadInt64(&tsCur) + 30000
			if now := time.Now().UnixMilli(); t > now {
				t = now
			}
			arch.AndroidTvSeekTo(t)
		case e.Type == event.EVENT_DYNAMIC_ACTION:
			switch payload := e.Payload; {
			case strings.HasPrefix(payload, "selaudio:"):
				selectTrack(tvTrackTypeAudio, payload[9:])
			case strings.HasPrefix(payload, "selsub:"):
				selectTrack(tvTrackTypeSubtitle, payload[7:])
			case strings.HasPrefix(payload, "watch:"):
				if idx, err := strconv.Atoi(payload[6:]); err == nil {
					tuneIdx(idx)
				}
			case payload == "gridfwd":
				gridShiftBy(30)
			case payload == "gridback":
				gridShiftBy(-30)
			case payload == "gridhome":
				if gridShift.Load() != 0 {
					gridShiftBy(-gridShift.Load())
				}
			}
		case e.Type == event.EVENT_UNICODE:
			if ei, ok := e.Concrete().(*event.EventInt); ok &&
				ei.Val >= '0' && ei.Val <= '9' {
				zapDigit(ei.Val - '0')
			}
		}
	}, nil, propcore.SubNoInitialUpdate)

	// Session lifecycle — simpler than the two-page design: any
	// other page taking over untunes; coming back retunes the last
	// channel. Destroy releases everything.
	var selSub *propcore.Subscription
	stopped := false
	if parent := propRoot.GetParent(); parent != nil {
		selSub = parent.Subscribe(func(o any,
			et propcore.EventType, args ...any) {
			if et != propcore.EventSelectChild ||
				len(args) == 0 {
				return
			}
			sel, _ := args[0].(*propcore.Prop)
			if sel == propRoot {
				arch.AndroidTvSetVideoRect(0, 0, 0, 0)
				if c := int(cur.Load()); stopped && c >= 0 {
					stopped = false
					tuneIdx(c)
				}
			} else if !stopped {
				stopped = true
				arch.AndroidTvUntune()
				tvTunedKey = ""
				miClear()
			}
		}, nil, propcore.SubNoInitialUpdate)
	}

	propRoot.Subscribe(func(o any, et propcore.EventType, args ...any) {
		if et == propcore.EventDestroyed {
			close(done)
			zapMu.Lock()
			zapClearLocked()
			zapMu.Unlock()
			if selSub != nil {
				selSub.Unsubscribe()
			}
			bs.tvRelease()
			miClear()
		}
	}, nil, propcore.SubNoInitialUpdate|propcore.SubFlagTrackDestroy)

	return nil
}
