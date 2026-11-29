package restream

import (
	"encoding/binary"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m314dev/m314dl/internal/engine"
	"github.com/m314dev/m314dl/internal/manifest"
)

func feed(sink engine.Sink, n int, dur float64) {
	for i := 0; i < n; i++ {
		sink.Segment(engine.SegmentInfo{Duration: dur, Seq: int64(i)}, []byte(fmt.Sprintf("seg-%d", i)))
	}
}

func TestMediaPlaylistFMP4(t *testing.T) {
	pub := NewPublisher()
	st := &manifest.Stream{Type: manifest.Video, ID: "v", Init: &manifest.InitMap{URL: "init.mp4"}}
	sink := pub.AddTrack(TrackFromStream("video", st, true, ""))
	sink.Init([]byte("INIT"))
	feed(sink, 3, 6.0)

	pl := string(pub.tracks[0].mediaPlaylist())
	for _, want := range []string{
		"#EXT-X-VERSION:6", // fMP4 requires v6 (the worker shipped v3 here, a bug)
		"#EXT-X-TARGETDURATION:6",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-MAP:URI=\"init.mp4\"",
		"#EXTINF:6.000,\n000000.m4s",
		"000002.m4s",
	} {
		if !strings.Contains(pl, want) {
			t.Fatalf("media playlist missing %q\n%s", want, pl)
		}
	}
	if strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Fatal("live playlist must not have ENDLIST")
	}
}

func TestMediaPlaylistTS(t *testing.T) {
	pub := NewPublisher()
	st := &manifest.Stream{Type: manifest.Video, ID: "v",
		Segments: []manifest.Segment{{URL: "http://x/0.ts"}}}
	sink := pub.AddTrack(TrackFromStream("video", st, true, ""))
	feed(sink, 2, 4.0)

	pl := string(pub.tracks[0].mediaPlaylist())
	if !strings.Contains(pl, "#EXT-X-VERSION:3") {
		t.Fatalf("TS output should be v3\n%s", pl)
	}
	if strings.Contains(pl, "EXT-X-MAP") {
		t.Fatalf("TS output must not emit EXT-X-MAP\n%s", pl)
	}
	if !strings.Contains(pl, "000000.ts") {
		t.Fatalf("TS segment name wrong\n%s", pl)
	}
}

// The window keeps the newest windowSize segments; MEDIA-SEQUENCE only ever
// goes up as older ones age out.
func TestWindowAndSequence(t *testing.T) {
	pub := NewPublisher()
	st := &manifest.Stream{Type: manifest.Video, ID: "v", Init: &manifest.InitMap{URL: "i"}}
	sink := pub.AddTrack(TrackFromStream("video", st, true, ""))
	sink.Init([]byte("INIT"))
	feed(sink, windowSize+10, 2.0)

	tr := pub.tracks[0]
	pl := string(tr.mediaPlaylist())
	lines := 0
	for _, l := range strings.Split(pl, "\n") {
		if strings.HasSuffix(l, ".m4s") {
			lines++
		}
	}
	if lines != windowSize {
		t.Fatalf("visible segments = %d, want %d", lines, windowSize)
	}
	// oldest visible = total(16) - window(6) = seq 10
	if !strings.Contains(pl, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", windowSize+10-windowSize)) {
		t.Fatalf("media-sequence wrong\n%s", pl)
	}
}

// A source that rewinds its media sequence must not rewind or wedge the output.
// The packager renumbers under its own always-increasing counter (worker bug
// #18).
func TestSourceSequenceRewindIgnored(t *testing.T) {
	pub := NewPublisher()
	sink := pub.AddTrack(TrackFromStream("video", &manifest.Stream{Type: manifest.Video, Init: &manifest.InitMap{URL: "i"}}, true, ""))
	sink.Init([]byte("i"))
	sink.Segment(engine.SegmentInfo{Duration: 2, Seq: 5000}, []byte("a"))
	sink.Segment(engine.SegmentInfo{Duration: 2, Seq: 3}, []byte("b")) // source rewound
	pl := string(pub.tracks[0].mediaPlaylist())
	if !strings.Contains(pl, "000000.m4s") || !strings.Contains(pl, "000001.m4s") {
		t.Fatalf("output sequence not monotonic under source rewind\n%s", pl)
	}
}

func TestDiscontinuityPassthrough(t *testing.T) {
	pub := NewPublisher()
	sink := pub.AddTrack(TrackFromStream("video", &manifest.Stream{Type: manifest.Video, Init: &manifest.InitMap{URL: "i"}}, true, ""))
	sink.Init([]byte("i"))
	sink.Segment(engine.SegmentInfo{Duration: 2}, []byte("a"))
	sink.Segment(engine.SegmentInfo{Duration: 2, Discontinuity: true}, []byte("b"))
	pl := string(pub.tracks[0].mediaPlaylist())
	i := strings.Index(pl, "#EXT-X-DISCONTINUITY")
	j := strings.Index(pl, "000001.m4s")
	if i < 0 || i > j {
		t.Fatalf("discontinuity tag missing or misplaced\n%s", pl)
	}
}

func TestZeroDurationFallback(t *testing.T) {
	pub := NewPublisher()
	sink := pub.AddTrack(TrackFromStream("video", &manifest.Stream{Type: manifest.Video, Init: &manifest.InitMap{URL: "i"}}, true, ""))
	sink.Init([]byte("i"))
	sink.Segment(engine.SegmentInfo{Duration: 0}, []byte("a")) // unknown, so the 2s default
	pl := string(pub.tracks[0].mediaPlaylist())
	if !strings.Contains(pl, "#EXTINF:2.000,") {
		t.Fatalf("zero duration should fall back to 2s\n%s", pl)
	}
}

func TestMasterPlaylist(t *testing.T) {
	pub := NewPublisher()
	v := &manifest.Stream{Type: manifest.Video, ID: "v", Width: 1920, Height: 1080,
		FrameRate: 25, Codecs: "avc1.640028", Bandwidth: 5_000_000, Init: &manifest.InitMap{URL: "i"}}
	a := &manifest.Stream{Type: manifest.Audio, ID: "a", Language: "en", Codecs: "mp4a.40.2",
		Channels: "2", Bandwidth: 128_000, Init: &manifest.InitMap{URL: "i"}}
	vs := pub.AddTrack(TrackFromStream("video", v, true, ""))
	as := pub.AddTrack(TrackFromStream("audio-en", a, true, ""))
	vs.Init([]byte("i"))
	as.Init([]byte("i"))
	feed(vs, 2, 6)
	feed(as, 2, 6)

	m := string(pub.masterPlaylist())
	for _, want := range []string{
		"#EXT-X-VERSION:6",
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\"",
		"LANGUAGE=\"en\"",
		"CHANNELS=\"2\"",
		"URI=\"audio-en/index.m3u8\"",
		"#EXT-X-STREAM-INF:",
		"RESOLUTION=1920x1080",
		"AUDIO=\"aud\"",
		"video/index.m3u8",
	} {
		if !strings.Contains(m, want) {
			t.Fatalf("master playlist missing %q\n%s", want, m)
		}
	}
	// BANDWIDTH must include audio: 5_000_000 + 128_000
	if !strings.Contains(m, "BANDWIDTH=5128000") {
		t.Fatalf("variant bandwidth should sum video+audio\n%s", m)
	}
	// CODECS must list both video and audio
	if !strings.Contains(m, "avc1.640028,mp4a.40.2") {
		t.Fatalf("variant codecs should list video+audio\n%s", m)
	}
}

// Writers (one per track) publish while HTTP handlers read playlists and
// segments at the same time. Run under -race to prove the locking holds.
func TestConcurrentServeAndWrite(t *testing.T) {
	pub := NewPublisher()
	vs := pub.AddTrack(TrackFromStream("video", &manifest.Stream{Type: manifest.Video, Init: &manifest.InitMap{URL: "i"}}, true, ""))
	as := pub.AddTrack(TrackFromStream("audio", &manifest.Stream{Type: manifest.Audio, Init: &manifest.InitMap{URL: "i"}}, true, ""))
	vs.Init([]byte("vi"))
	as.Init([]byte("ai"))
	h := NewServer(pub).Handler()

	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			vs.Segment(engine.SegmentInfo{Duration: 2}, []byte("v"))
			as.Segment(engine.SegmentInfo{Duration: 2}, []byte("a"))
		}
		close(done)
	}()
	for {
		select {
		case <-done:
			return
		default:
			for _, p := range []string{"/live.m3u8", "/video/index.m3u8", "/audio/index.m3u8", "/video/000010.m4s"} {
				h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
			}
		}
	}
}

// A finite (VOD) source keeps every segment (no rolling window) in an
// append-only EVENT playlist. The playlist is seekable while it grows and, once
// ended, gains EXT-X-ENDLIST.
func TestVODKeepsAllSegments(t *testing.T) {
	pub := NewPublisher()
	st := &manifest.Stream{Type: manifest.Video, ID: "v", Init: &manifest.InitMap{URL: "i"}}
	sink := pub.AddTrack(TrackFromStream("video", st, false, t.TempDir())) // VOD
	sink.Init([]byte("i"))
	feed(sink, windowSize+10, 3.0)

	pl := string(pub.tracks[0].mediaPlaylist())
	if !strings.Contains(pl, "#EXT-X-PLAYLIST-TYPE:EVENT") {
		t.Fatalf("growing VOD playlist must be EVENT (append-only, seekable)\n%s", pl)
	}
	if strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Fatalf("still-growing VOD playlist must not have ENDLIST\n%s", pl)
	}
	pub.End()

	pl = string(pub.tracks[0].mediaPlaylist())
	segs := strings.Count(pl, ".m4s\n")
	if segs != windowSize+10 {
		t.Fatalf("VOD should list all %d segments, listed %d\n%s", windowSize+10, segs, pl)
	}
	if !strings.Contains(pl, "#EXT-X-MEDIA-SEQUENCE:0") {
		t.Fatalf("VOD media-sequence should start at 0\n%s", pl)
	}
	if !strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Fatalf("ended VOD playlist must have ENDLIST\n%s", pl)
	}
}

func TestServeEndpoints(t *testing.T) {
	pub := NewPublisher()
	st := &manifest.Stream{Type: manifest.Video, ID: "v", Init: &manifest.InitMap{URL: "i"}}
	sink := pub.AddTrack(TrackFromStream("video", st, true, ""))
	sink.Init([]byte("INITDATA"))
	feed(sink, windowSize+tailExtra+5, 4.0) // force eviction

	h := NewServer(pub).Handler()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}

	if rec := get("/live.m3u8"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "video/index.m3u8") {
		t.Fatalf("master: code=%d body=%s", rec.Code, rec.Body)
	}
	if rec := get("/video/index.m3u8"); rec.Code != 200 || rec.Header().Get("Content-Type") != mimeM3U8 {
		t.Fatalf("media: code=%d ctype=%s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec := get("/video/init.mp4"); rec.Code != 200 || rec.Body.String() != "INITDATA" {
		t.Fatalf("init: code=%d body=%q", rec.Code, rec.Body)
	}
	if rec := get("/video/000000.m4s"); rec.Code != 404 {
		t.Fatalf("evicted segment should 404, got %d", rec.Code)
	}
	// a currently visible segment is served with the right type and CORS
	rec := get("/video/000013.m4s")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("visible segment: code=%d ctype=%s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("segment missing CORS header")
	}
	if rec := get("/nope/index.m3u8"); rec.Code != 404 {
		t.Fatalf("unknown track should 404, got %d", rec.Code)
	}
}

// A VOD track spools segment bytes to disk and holds only metadata in RAM, so
// a long asset cannot run out of memory. The HTTP handler serves the bytes back
// from the spool file.
func TestVODSpoolsToDisk(t *testing.T) {
	dir := t.TempDir()
	pub := NewPublisher()
	st := &manifest.Stream{ID: "v", Type: manifest.Video, Segments: []manifest.Segment{{URL: "x.ts"}}}
	sink := pub.AddTrack(TrackFromStream("video", st, false, dir))
	for i := 0; i < 30; i++ {
		if err := sink.Segment(engine.SegmentInfo{Duration: 2, Seq: int64(i)}, []byte(fmt.Sprintf("seg-%d", i))); err != nil {
			t.Fatal(err)
		}
	}

	tr := pub.tracks[0]
	tr.mu.RLock()
	if len(tr.segs) != 30 {
		t.Fatalf("VOD must keep every segment, held %d of 30", len(tr.segs))
	}
	for _, s := range tr.segs {
		if s.data != nil {
			t.Fatalf("VOD segment %s held in RAM; must be spooled only", s.name)
		}
	}
	tr.mu.RUnlock()

	if _, err := os.Stat(filepath.Join(dir, "video-000007.ts")); err != nil {
		t.Fatalf("spool file missing: %v", err)
	}

	h := NewServer(pub).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/video/000007.ts", nil))
	if rec.Code != 200 || rec.Body.String() != "seg-7" {
		t.Fatalf("spooled segment not served from disk: code=%d body=%q", rec.Code, rec.Body)
	}
	if rec.Header().Get("Content-Type") != "video/mp2t" {
		t.Fatalf("spooled segment content-type = %q", rec.Header().Get("Content-Type"))
	}
}

// A live source can change its init mid-stream (a channel with server side
// ads moving to a new period). Segments already in the window must keep the
// init they were made for, the new ones get the new init, and the playlist
// marks the change as a discontinuity with a new EXT-X-MAP.
func TestInitChangeKeepsBothInits(t *testing.T) {
	pub := NewPublisher()
	sink := pub.AddTrack(TrackFromStream("video", &manifest.Stream{Type: manifest.Video, ID: "v", Init: &manifest.InitMap{URL: "i"}}, true, ""))
	sink.Init([]byte("INIT-A"))
	sink.Segment(engine.SegmentInfo{Duration: 2}, []byte("a0"))
	sink.Init([]byte("INIT-A")) // the same init again changes nothing
	sink.Segment(engine.SegmentInfo{Duration: 2}, []byte("a1"))
	sink.Init([]byte("INIT-B"))
	sink.Segment(engine.SegmentInfo{Duration: 2}, []byte("b0"))

	pl := string(pub.tracks[0].mediaPlaylist())
	want := "#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2.000,\n000000.m4s\n#EXTINF:2.000,\n000001.m4s\n#EXT-X-DISCONTINUITY\n#EXT-X-MAP:URI=\"init1.mp4\"\n#EXTINF:2.000,\n000002.m4s\n"
	if !strings.Contains(pl, want) {
		t.Fatalf("playlist does not switch init once:\n%s", pl)
	}

	h := NewServer(pub).Handler()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}
	if rec := get("/video/init.mp4"); rec.Code != 200 || rec.Body.String() != "INIT-A" {
		t.Fatalf("init.mp4: code=%d body=%q", rec.Code, rec.Body)
	}
	if rec := get("/video/init1.mp4"); rec.Code != 200 || rec.Body.String() != "INIT-B" {
		t.Fatalf("init1.mp4: code=%d body=%q", rec.Code, rec.Body)
	}
	if rec := get("/video/init2.mp4"); rec.Code != 404 {
		t.Fatalf("init2.mp4 should 404, got %d", rec.Code)
	}
}

// A plain WebVTT rendition is listed as SUBTITLES and served as .vtt; an fMP4
// text track goes into the DASH manifest as a text adaptation set. Neither
// holds readiness back.
func TestSubtitleTracks(t *testing.T) {
	pub := NewPublisher()
	v := &manifest.Stream{Type: manifest.Video, ID: "v", Width: 1280, Height: 720, Codecs: "avc1.64001f", Init: &manifest.InitMap{URL: "i"}}
	vtt := &manifest.Stream{Type: manifest.Subtitles, ID: "s", Language: "en", Name: "English",
		Segments: []manifest.Segment{{URL: "http://x/c0.vtt?tok=1"}}}
	vs := pub.AddTrack(TrackFromStream("video", v, true, ""))
	ss := pub.AddTrack(TrackFromStream("sub-en", vtt, true, ""))
	vs.Init([]byte("i"))
	feed(vs, 2, 6)
	if !pub.Ready() {
		t.Fatal("an empty subtitle track held readiness back")
	}
	feed(ss, 1, 6)
	m := string(pub.masterPlaylist())
	for _, want := range []string{`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English"`, `LANGUAGE="en"`, `URI="sub-en/index.m3u8"`, `SUBTITLES="subs"`} {
		if !strings.Contains(m, want) {
			t.Fatalf("master missing %q\n%s", want, m)
		}
	}
	if strings.Contains(m, `CODECS="avc1.64001f,`) {
		t.Fatalf("WebVTT must not be named in CODECS\n%s", m)
	}
	sub, _ := pub.Track("sub-en")
	pl := string(sub.mediaPlaylist())
	if !strings.Contains(pl, "000000.vtt") || strings.Contains(pl, "EXT-X-MAP") || !strings.Contains(pl, "#EXT-X-VERSION:3") {
		t.Fatalf("subtitle playlist\n%s", pl)
	}
	if segmentMIME("000000.vtt") != "text/vtt" || segmentMIME("000000.ttml") != "application/ttml+xml" {
		t.Fatal("subtitle segment MIME")
	}

	dash := NewPublisher()
	dv := dash.AddTrack(TrackFromStream("video", v, true, ""))
	wv := &manifest.Stream{Type: manifest.Subtitles, ID: "w", Language: "ar", Codecs: "wvtt", Init: &manifest.InitMap{URL: "i"}}
	ws := dash.AddTrack(TrackFromStream("sub-ar", wv, true, ""))
	dv.Init([]byte("i"))
	ws.Init([]byte("i"))
	feed(dv, 2, 6)
	feed(ws, 2, 6)
	mpd := string(dash.DASHManifest())
	for _, want := range []string{`<AdaptationSet contentType="text" mimeType="application/mp4" segmentAlignment="true" lang="ar">`,
		`value="subtitle"`, `<Representation id="sub-ar" bandwidth="6" codecs="wvtt">`} {
		if !strings.Contains(mpd, want) {
			t.Fatalf("mpd missing %q\n%s", want, mpd)
		}
	}
	hm := string(dash.masterPlaylist())
	if !strings.Contains(hm, `CODECS="avc1.64001f,wvtt"`) {
		t.Fatalf("fMP4 text codec should be in CODECS\n%s", hm)
	}
}

// Every track of a live fMP4 channel stamps its segments with
// EXT-X-PROGRAM-DATE-TIME from one shared media clock, so a segment covering
// the same media time carries the same date in every rendition, whatever
// media sequence number each track gave it.
func TestProgramDateTimeAlignsTracks(t *testing.T) {
	box := func(typ string, payload []byte) []byte {
		b := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(b, uint32(8+len(payload)))
		copy(b[4:], typ)
		copy(b[8:], payload)
		return b
	}
	init := func(ts uint32) []byte {
		mdhd := make([]byte, 24) // version 0: v/f, creation, modification, timescale, duration
		binary.BigEndian.PutUint32(mdhd[12:16], ts)
		return box("moov", box("trak", box("mdia", box("mdhd", mdhd))))
	}
	frag := func(dt uint64) []byte {
		tfdt := make([]byte, 12)
		tfdt[0] = 1
		binary.BigEndian.PutUint64(tfdt[4:], dt)
		return append(box("moof", box("traf", box("tfdt", tfdt))), box("mdat", []byte("x"))...)
	}
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	pub := NewPublisher()
	pub.now = func() time.Time { return clock }
	st := func(typ manifest.MediaType) *manifest.Stream {
		return &manifest.Stream{Type: typ, Init: &manifest.InitMap{URL: "i"}}
	}
	video := pub.AddTrack(TrackFromStream("video", st(manifest.Video), true, ""))
	audio := pub.AddTrack(TrackFromStream("audio-ara", st(manifest.Audio), true, ""))
	video.Init(init(90_000))
	audio.Init(init(48_000))
	// The audio track joined two segments earlier, so its numbering runs ahead.
	const start = 37_168_076.0 // seconds on the source timeline, as on StarzPlay
	for i := 0; i < 2; i++ {
		audio.Segment(engine.SegmentInfo{Duration: 3.84}, frag(uint64((start-7.68+3.84*float64(i))*48_000)))
	}
	for i := 0; i < 3; i++ {
		m := start + 3.84*float64(i)
		video.Segment(engine.SegmentInfo{Duration: 3.84}, frag(uint64(m*90_000)))
		audio.Segment(engine.SegmentInfo{Duration: 3.84}, frag(uint64(m*48_000)))
	}
	vt, _ := pub.Track("video")
	at, _ := pub.Track("audio-ara")
	dates := func(pl string) []string {
		var out []string
		for _, l := range strings.Split(pl, "\n") {
			if strings.HasPrefix(l, "#EXT-X-PROGRAM-DATE-TIME:") {
				out = append(out, strings.TrimPrefix(l, "#EXT-X-PROGRAM-DATE-TIME:"))
			}
		}
		return out
	}
	vd, ad := dates(string(vt.mediaPlaylist())), dates(string(at.mediaPlaylist()))
	if len(vd) != 3 || len(ad) != 5 {
		t.Fatalf("dates: video %v, audio %v", vd, ad)
	}
	for i := range vd {
		if vd[i] != ad[i+2] {
			t.Fatalf("segment %d: video %s, audio %s; the same media time must carry the same date", i, vd[i], ad[i+2])
		}
	}
}
