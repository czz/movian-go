# Live TV

Movian has an integrated TV frontend — no Tvheadend required. It uses
the platform's native tuner stack:

- **Linux / MGOS** — DVB adapters (`/dev/dvb/adapterN`) tuned directly;
  the MPEG-TS stream goes through Movian's own media pipeline
  (`dvbts://`), so media info, recording hooks and subtitles behave
  like any other source.
- **Android TV** — the TV Input Framework (TIF). Movian hosts a
  `TvView`; the vendor's `TvInputService` performs tuning, demuxing,
  decoding and rendering behind Movian's GLW overlay.

A single "Live TV" service appears on the home screen on both
platforms.

## How it works (Android)

The video you see is **not** decoded by Movian's player. The vendor
`TvInputService` renders straight onto a `TvView` surface that sits
under the GLW UI. This is the only way on certified boxes — the TS is
usually not reachable by apps (e.g. on the TIM box the feeder files
under `/mnt/dtvfs` are permission-locked even to adb shell).

A single page (`tvinput:`) hosts the whole experience: the video is
always full screen behind the UI, and a semi-transparent EPG grid
sits on top of it — channel column on the left, programme cells
clipped to a rolling 3-hour window, a now-line, a channel info card
and a player bar. There is no separate channel-list page and no PiP:
the whole screen is already live video. One `TvView` session backs
the page; backing out of Live TV untunes and releases it.

Nothing is tuned while you browse the grid — zapping happens only on
an explicit action (OK on a channel row, Channel±, numeric zap), so
scrolling the guide never interrupts what you are watching.

### Navigation

| Remote key | Action |
|---|---|
| Up / Down | While watching: open the guide. In the grid: move across channels |
| OK / Enter | In the grid: tune that channel and close the guide. While watching: show/hide the info card + player bar |
| Back | While watching: reopen the guide. In the grid: leave Live TV (session released) |
| Menu | Open/close the guide grid |
| Channel± (or PageUp/PageDown) | Zap up/down; works both while watching and inside the grid |
| 0–9 | Numeric zap: type the logical channel number (shown bottom-right); ~2 s after the last digit the matching channel is tuned. No match simply clears the input. Digits typed into a text field still go to the field |

The player bar (shown with the info card) carries guide/channel±/
pause/audio/subtitle buttons and the timeshift seekbar when the
input supports timeshifting.

## Channel discovery (Android)

`Tv.listChannels()` merges two sources:

1. **`TvContract.Channels`** — the standard TIF provider. Populated
   automatically on normal Android TVs once you've done a channel
   scan in the device's own tuner app (Live Channels, vendor TV app).
   Rows written by *another* package are visible to Movian when they
   are marked `searchable` and Movian holds `READ_TV_LISTINGS`;
   unmarked rows remain limited to the owning package or privileged
   apps with `ACCESS_ALL_EPG_DATA`.
2. **Sidecar** — only in *Automatic* mode (below): when the provider
   returns zero channels, the fixed
   `<externalFilesDir>/tv_channels.json` is merged in. The resolved
   path varies by device/ROM — on the TIM box, for example, it's
   `/sdcard/Android/data/com.moviango.mediaplayer/files/tv_channels.json`.
   A different location needs the *Channel list file* source in
   `settings:livetv`, which reads whatever path you pick.

Inputs are enumerated at runtime from `TvInputManager` — nothing is
hardcoded per vendor. Vendor feeder URIs live in the sidecar as data,
not in the code.

### Channel-list source (settings:livetv)

The **Live TV** settings page (`Settings → Live TV`) picks where the
channel list comes from — needed on boxes whose `TvProvider` is
broken or package-locked while their inputs still tune:

- **Automatic** *(default)* — TvProvider, falling back to the Java
  sidecar when the provider is empty (the original behavior).
- **TV provider** — `TvContract` rows only.
- **Channel list file** — only a JSON channel map picked on disk
  (file picker, any location — not just the fixed sidecar path).
- **File + TV provider** — the file's channels merged with the
  provider's, deduplicated.

The file uses the sidecar schema below. Positive `id` values tune
through the TvView (vendor internal ids — what the vendor TV app
uses); `uri` is the raw feeder fallback for id-less entries. Missing
`inputId` falls back to the first non-passthrough input. Selection
persists in the `tvinput:store` kvstore page.

### Sidecar format

```json
{
  "channels": [
    {
      "id": 109863,
      "inputId": "com.technicolor.android.dtvinput/.DtvInputService",
      "name": "Rete4 HD",
      "number": "104",
      "uri": "/mnt/dtvfs/live/dvb:110.3a2.bbc"
    }
  ],
  "epgUrl": "https://epgshare01.online/epgshare01/epg_ripper_IT1.xml.gz"
}
```

| Field | Meaning |
|---|---|
| `id` | The channel's real rowid: a `TvContract` rowid, or the vendor input's *internal* channel id — a positive value tunes through the TvView (`tune(inputId, id)`), which is the path that works on vendor boxes. Missing/0 gets a synthetic negative id and the channel falls back to `uri` |
| `inputId` | Component name of the `TvInputService` (`pkg/.Service` or `pkg/pkg.Service`) |
| `name` | Display name; also used for XMLTV channel matching |
| `number` | LCN — used for sorting and shown as the list prefix. Vendor boxes often hide the LCN; fill it in manually if you know it |
| `uri` | What gets passed to `TvView.tune()`. `content://android.media.tv/channel/<id>` for standard rows, or a vendor feeder URI |
| `epgUrl` | Optional XMLTV feed (plain or .gz) used as EPG fallback |

Vendor URI formats seen so far:

- `content://android.media.tv/channel/<id>` — standard TIF rowid
- `dvb://<onid>.<tsid>.<sid>` — DVB triplet, hex
- `/mnt/dtvfs/live/dvb:<onid>.<tsid>.<sid>` — Technicolor dtvfs feeder

## The dump/generation script

`scripts/tv_channels_dump.py` produces `tv_channels.json` over adb.
Two subcommands:

### scan — standard Android TVs

```bash
./scripts/tv_channels_dump.py scan \
    --epg-url "https://epgshare01.online/epgshare01/epg_ripper_IT1.xml.gz" \
    --push
```

- Enumerates `TvInputService`s via `dumpsys tv_input`
- Reads `content://android.media.tv/channel` (id, input_id, name,
  display_number, service_type)
- Skips passthrough inputs (HDMI), deduplicates, sorts by LCN
- Emits standard `content://` URIs and optionally pushes the file to
  the app's external-files dir

If the provider is empty/locked the script prints the manual template
and hints instead of failing.

### harvest — vendor-locked boxes

Vendor input services often log every channel resolution at debug
level while their own app browses the lineup. Technicolor's
`DtvInputService` prints a complete row per service:

```
DtvUriManager: ComputeFeederUri,
  app uri:content://android.media.tv/channel/109845,
  feeder uri:/mnt/dtvfs/live/dvb:110.3a2.bef,
  name:Mediaset Extra HD, type:TYPE_DVB_T,
  data:{...,"scrambled":false,"type":"SERVICE_TYPE_AUDIO_VIDEO"}
```

This is how the TIM sidecar was originally built (161 services in the
log → 87 named → ~70 after dedup). To reproduce:

```bash
./scripts/tv_channels_dump.py harvest --seconds 120 \
    --input-id "com.technicolor.android.dtvinput/.DtvInputService" \
    --epg-url "<feed>" --push
# then, on the box, open the vendor TV app and browse its channel list
```

The capture window runs while you browse/zap on the device; the
parser extracts `(app uri, feeder uri, name, type, scrambled)` per
line, drops unresolved probes (`name:null`), keeps audio+video
services, dedups by feeder URI then by name (`--keep-dupes` keeps
regional duplicates). Use `--pattern` for a different vendor's log
signature.

### Options (both modes)

| Flag | Default | Meaning |
|---|---|---|
| `-s/--serial` | — | adb device serial |
| `--pkg` | `com.moviango.mediaplayer` | package owning the sidecar dir |
| `--epg-url` | — | XMLTV URL embedded as `epgUrl` |
| `--push` | off | `adb push` the result to the device |
| `-o/--out` | `tv_channels.json` | output path |
| `--pattern` | `ComputeFeederUri` | (harvest) logcat substring |
| `--seconds` | 90 | (harvest) capture window |
| `--input-id` | — | (harvest) inputId stamped on rows |
| `--keep-dupes` | off | (harvest) keep same-name duplicates |

## EPG

On Android TV the vendor's input service can parse guide data (EIT)
from the broadcast stream and write it into `TvContract.Programs`.
Movian queries the readable provider rows in one pass, groups them by
`channelId`, and uses them in the guide grid, the info card and the
player bar. Native provider rows win wherever they exist;
XMLTV fills the rest of the day the native rows do not cover — a
vendor scanner that only writes the present/following pair no longer
leaves the rest of the schedule blank. Overlapping rows are dropped
in favour of the native ones, and channels with no native rows at
all are served entirely by XMLTV.

Provider access is still firmware-dependent: rows written by another
package are visible only when they are marked `searchable` and Movian
holds `READ_TV_LISTINGS` (requested at runtime when Live TV opens).
Rows not marked searchable remain limited to the owning package or
privileged apps with `ACCESS_ALL_EPG_DATA`. Native matching also
requires the channel entry to carry the real `TvContract` rowid —
vendor-internal ids copied into a channel-list file can tune, but do
not necessarily match `Programs.channel_id`.

The XMLTV fallback is configured in
**Settings → Live TV → EPG URL (XMLTV)**: paste the URL, leave and
reopen Live TV — the guide is re-downloaded from scratch. Plain
`.xml` and gzipped `.xml.gz` feeds both work. For Italian channels,
for example:

```
https://epgshare01.online/epgshare01/epg_ripper_IT1.xml.gz
```

(a community feed, rebuilt daily, ~4 days ahead). Any other XMLTV
source works the same — pick one covering your country/bouquet.

The feed URL itself resolves in this order:

1. The value from *Settings → Live TV* (kvstore `epgUrl` — also
   primed when a sidecar or channel-list file carries one).
2. The sidecar `tv_channels.json`'s `epgUrl` key — a fallback
   default only; a user-entered value always wins.

The XMLTV guide is re-downloaded every
three hours (the upstream feed is regenerated with schedule
corrections during the day). Neither source is a
one-shot snapshot: the page re-reads the merged schedule
every minute while open
(rewriting only channels whose rendered state actually changed), so
grid cells, now/next and the info card roll over on their own and
native rows the vendor scanner
writes late are picked up without reopening Live TV. The same
live re-read applies to the Linux/DVB channel list. XMLTV matching
is by channel name and tolerant
of the usual variations ("Rai 1 HD" matches the feed's "Rai1"; HD/SD/
4K quality suffixes and punctuation are stripped) — but a feed whose
names share nothing with the tuned channel names simply won't match.
In that case keep the channel names in your channel-list file close
to the feed's display names.

## Linux / MGOS (DVB)

With a DVB adapter present, "Live TV" opens the scanned channel list:

- First visit (empty list): select **Scan channels** — all adapters
  are swept; results persist in kvstore.
- Channels sort by LCN (parsed from the NIT `logical_channel`
  descriptor during the scan) and show now/next programme rows via
  the shared `tvchannel` list item.
- Playback goes through `dvbts://<adapter>/<onid>.<tsid>.<sid>` —
  the TS enters the normal media pipeline: media info, track
  selection, timeshift-free live playback.
- MGOS appliance images ship this by default.

### EPG on DVB — broadcast EIT

No external feed needed: the multiplex itself carries the guide in
EIT sections on PID `0x12`. While a channel is tuned, a second demux
section filter feeds `internal/dvb`'s EIT parser (`ParseEIT` —
present/following `0x4e`/`0x4f` and schedule `0x50`–`0x6f` tables,
short/extended event descriptors, genre and parental rating). Events
merge into a shared store keyed by `onid.tsid.sid` — so tables for
*other* transport streams enrich the whole lineup while you watch —
and the channel list shows now/next from whatever has been collected
(first playback on each mux starts populating its channels).

`internal/dvb/eit_test.go` covers the parser with synthetic sections;
the collector lives in `dvbService.eitCollect`
(`internal/backend/core/platform_dvb_linux.go`).

## Media info on Android

Because playback bypasses the media pipeline, `media.current` is
populated from `TvTrackInfo` instead: source "Live TV", channel name,
input id, resolution/codec type, frame rate, audio language/channels
— whatever the input service reports. It appears in the usual media
info overlay.

## Limitations

- **No recording / CAM / CI**, no multi-tuner management.
- On Linux/DVB the guide fills in as you watch — EIT only arrives on
  the tuned transport stream (plus whatever other-TS tables the
  broadcaster sends), so the channel list is richest after zapping
  around. No background tuner sweep is done to protect the single
  frontend.
- Channel LCN and EPG depend on what the vendor exposes and marks
  searchable; on fully walled boxes both still come from the sidecar
  + XMLTV.
- Vendor feeder URIs are device-specific — a sidecar is not portable
  between different boxes without re-harvesting.
- On phones/tablets without a `TvInputService` the list shows only a
  "Set up TV channels" entry that launches the native scan activity
  (`tvinput:setup`).

## Troubleshooting

- **Empty channel list** → check `Tv.listChannels` in logcat; if the
  provider is empty, drop a sidecar (script `harvest` mode). Note the
  provider also reads empty when the box simply has never completed a
  channel scan in the vendor tuner app — scan first.
- **No native EPG on any channel** → check `Tv.programsAll` in
  logcat. `0/0` means no program rows are visible to Movian (missing
  grant/searchable rows, or the vendor does not write them); `0/N`
  means rows exist but none fall in the now→24 h window. Set an
  XMLTV URL in *Settings → Live TV → EPG URL (XMLTV)* as fallback.
- **EPG on some channels only** → for native rows, verify that the
  channel id is the real `TvContract` rowid; for XMLTV rows, compare
  the channel names with the feed's `display-name`s (see the EPG
  section).
- **Channels listed but won't tune** → verify the `uri` format the
  input expects (`adb logcat | grep ComputeFeederUri` while tuning
  the same channel from the vendor app shows the exact feeder URI).
- **Black video, UI visible** → the vendor surface is behind GLW; if
  the global background is opaque the video is covered — the TV pages
  already disable it via `fullwindow`.
- **Wrong clock / EPG times** → Movian reads `persist.sys.timezone`
  at JNI load; a stale timezone on the box shifts EPG times.
- **Audio keeps playing after leaving Live TV** → fixed: the session
  is released on page deselect, not only on page destroy (navigator
  keeps pages alive for Forward).
