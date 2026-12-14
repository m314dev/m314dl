package worker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func liveOrigin(hits *atomic.Int32) *httptest.Server {
	o := &dvrOrigin{key: []byte("0123456789abcdef"), first: 1000, served: map[int64]int{}}
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		o.ServeHTTP(rw, r)
	}))
}

// A lazy channel is registered without a single request to its source, however
// many channels there are, and meets it when a viewer first asks for it.
func TestWorkerLazyRegistrationMakesNoRequest(t *testing.T) {
	var hits atomic.Int32
	src := liveOrigin(&hits)
	defer src.Close()
	w := newWorkerServer("", 32, "", "test", 0, nil)

	rec := workerReq(t, w, "POST", "/api/channels", `{"id":"tv","url":"`+src.URL+`/live.m3u8","idle":"30s","lazy":true}`, "")
	if rec.Code != 200 {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	var v channelView
	json.Unmarshal(rec.Body.Bytes(), &v)
	if v.State != "idle" || v.Media != "/tv/live.m3u8" || v.Source.Kind != "" {
		t.Fatalf("a lazy channel before its first viewer: %+v", v)
	}
	time.Sleep(300 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("registering a lazy channel made %d requests to the source", n)
	}
	if rec := workerReq(t, w, "GET", "/api/channels/tv", "", ""); rec.Code != 200 || hits.Load() != 0 {
		t.Fatalf("looking at the channel contacted the source: %d, %d requests", rec.Code, hits.Load())
	}

	// The first viewer starts it: now the source is loaded and the channel plays.
	if rec := workerReq(t, w, "GET", "/tv/live.m3u8", "", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "video/index.m3u8") {
		t.Fatalf("first viewer: %d %s", rec.Code, rec.Body)
	}
	if hits.Load() == 0 {
		t.Fatal("the first viewer did not load the source")
	}
	json.Unmarshal(workerReq(t, w, "GET", "/api/channels/tv", "", "").Body.Bytes(), &v)
	if v.Source.Kind != "hls" || !v.Source.Live || v.State != "running" {
		t.Fatalf("after the first viewer: %+v", v)
	}
	workerReq(t, w, "DELETE", "/api/channels/tv", "", "")
}

// A source that is down: a normal channel refuses to register, a lazy one
// registers, and with a cooldown the source is hit once, not once per viewer.
func TestWorkerLazyDeadSourceWithCooldown(t *testing.T) {
	var hits atomic.Int32
	dead := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(rw, r)
	}))
	defer dead.Close()
	w := newWorkerServer("", 32, "", "test", 0, nil)

	if rec := workerReq(t, w, "POST", "/api/channels", `{"id":"eager","url":"`+dead.URL+`/live.m3u8","idle":"30s"}`, ""); rec.Code != 400 {
		t.Fatalf("an ordinary channel with a dead source should be refused: %d", rec.Code)
	}
	hits.Store(0)

	rec := workerReq(t, w, "POST", "/api/channels", `{"id":"tv","url":"`+dead.URL+`/live.m3u8","idle":"30s","lazy":true,"cooldown":"30s"}`, "")
	if rec.Code != 200 || hits.Load() != 0 {
		t.Fatalf("lazy registration of a dead source: %d, %d requests", rec.Code, hits.Load())
	}

	if rec := workerReq(t, w, "GET", "/tv/live.m3u8", "", ""); rec.Code != 503 {
		t.Fatalf("first viewer of a dead source: %d", rec.Code)
	}
	after := hits.Load()
	if after == 0 {
		t.Fatal("the first viewer should have tried the source")
	}
	for i := 0; i < 5; i++ {
		rec := workerReq(t, w, "GET", "/tv/live.m3u8", "", "")
		if rec.Code != 503 || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("viewer %d in the cooldown: %d, Retry-After %q", i, rec.Code, rec.Header().Get("Retry-After"))
		}
	}
	if hits.Load() != after {
		t.Fatalf("viewers inside the cooldown caused %d more requests to the source", hits.Load()-after)
	}
	var v channelView
	json.Unmarshal(workerReq(t, w, "GET", "/api/channels/tv", "", "").Body.Bytes(), &v)
	if v.Source.CooldownS <= 0 || v.Source.LastError == "" || v.State != "idle" {
		t.Fatalf("the view should show the cooldown and why: %+v", v)
	}
}

// Replacing the input of a lazy channel that has not started is just stored:
// no request, and the new input is what the first viewer loads.
func TestWorkerLazyPatchBeforeFirstStart(t *testing.T) {
	var oldHits, newHits atomic.Int32
	oldSrc, newSrc := liveOrigin(&oldHits), liveOrigin(&newHits)
	defer oldSrc.Close()
	defer newSrc.Close()
	w := newWorkerServer("", 32, "", "test", 0, nil)
	workerReq(t, w, "POST", "/api/channels", `{"id":"tv","url":"`+oldSrc.URL+`/live.m3u8","idle":"30s","lazy":true}`, "")

	rec := workerReq(t, w, "PATCH", "/api/channels/tv", `{"url":"`+newSrc.URL+`/live.m3u8"}`, "")
	if rec.Code != 200 || oldHits.Load() != 0 || newHits.Load() != 0 {
		t.Fatalf("patch: %d, requests old=%d new=%d", rec.Code, oldHits.Load(), newHits.Load())
	}
	if rec := workerReq(t, w, "GET", "/tv/live.m3u8", "", ""); rec.Code != 200 {
		t.Fatalf("first viewer: %d %s", rec.Code, rec.Body)
	}
	if oldHits.Load() != 0 || newHits.Load() == 0 {
		t.Fatalf("the first start should use the new input: old=%d new=%d", oldHits.Load(), newHits.Load())
	}
}

// What cannot work is refused when the channel is registered; a finite source
// is refused when the first viewer finds out it is one.
func TestWorkerLazyValidation(t *testing.T) {
	w := newWorkerServer("", 32, "", "test", 0, nil)
	for name, body := range map[string]string{
		"lazy without idle":     `{"id":"a","url":"http://127.0.0.1:1/x.m3u8","lazy":true}`,
		"cooldown without idle": `{"id":"b","url":"http://127.0.0.1:1/x.m3u8","cooldown":"30s"}`,
		"bad cooldown":          `{"id":"c","url":"http://127.0.0.1:1/x.m3u8","idle":"30s","cooldown":"soon"}`,
		"negative cooldown":     `{"id":"d","url":"http://127.0.0.1:1/x.m3u8","idle":"30s","cooldown":"-5s"}`,
		"bad lazy format":       `{"id":"e","url":"http://127.0.0.1:1/x.m3u8","idle":"30s","lazy":true,"format":"mp4"}`,
	} {
		if rec := workerReq(t, w, "POST", "/api/channels", body, ""); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}

	vod := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg0.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer vod.Close()
	if rec := workerReq(t, w, "POST", "/api/channels", `{"id":"vod","url":"`+vod.URL+`/m.m3u8","idle":"30s","lazy":true}`, ""); rec.Code != 200 {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	rec := workerReq(t, w, "GET", "/vod/live.m3u8", "", "")
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "live") {
		t.Fatalf("a finite source on a lazy channel: %d %s", rec.Code, rec.Body)
	}
}

// A raw live MPEG-TS source on a lazy channel. The registration opens no
// connection to it (an ordinary one opens a probe). Without a format a lazy
// channel is hls, where an ordinary one is ts for this kind of source, so a
// lazy channel that wants the continuous TS has to say so.
func TestWorkerLazyRawLiveTS(t *testing.T) {
	var open atomic.Int32
	var drop atomic.Bool
	hlsOrigin := tsOrigin(&open, &drop)
	defer hlsOrigin.Close()
	w := newWorkerServer("", 32, "", "test", 0, nil)

	// No format: hls, cut at keyframes.
	rec := workerReq(t, w, "POST", "/api/channels", `{"id":"h","url":"`+hlsOrigin.URL+`/live.ts","idle":"30s","lazy":true}`, "")
	var v channelView
	json.Unmarshal(rec.Body.Bytes(), &v)
	if rec.Code != 200 || v.Media != "/h/live.m3u8" {
		t.Fatalf("lazy, no format: %d media=%q", rec.Code, v.Media)
	}
	waitOpen(t, &open, 0)
	if rec := workerReq(t, w, "GET", "/h/live.m3u8", "", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "#EXT-X-STREAM-INF") {
		t.Fatalf("first viewer: %d %s", rec.Code, rec.Body)
	}
	json.Unmarshal(workerReq(t, w, "GET", "/api/channels/h", "", "").Body.Bytes(), &v)
	if v.Source.Kind != "livets" || v.State != "running" {
		t.Fatalf("after the first viewer: %+v", v)
	}

	// The same without lazy and without a format is ts.
	rec = workerReq(t, w, "POST", "/api/channels", `{"id":"o","url":"`+hlsOrigin.URL+`/live.ts","idle":"30s"}`, "")
	json.Unmarshal(rec.Body.Bytes(), &v)
	if rec.Code != 200 || v.Media != "/o/live.ts" {
		t.Fatalf("ordinary, no format: %d media=%q (want /o/live.ts)", rec.Code, v.Media)
	}

	// Lazy with format ts: the pipe, and an output the source cannot take is
	// refused at the first viewer.
	var open2 atomic.Int32
	pipe := liveSource(&open2)
	defer pipe.Close()
	rec = workerReq(t, w, "POST", "/api/channels", `{"id":"t","url":"`+pipe.URL+`/stream","format":"ts","idle":"30s","lazy":true}`, "")
	json.Unmarshal(rec.Body.Bytes(), &v)
	if rec.Code != 200 || v.Media != "/t/live.ts" {
		t.Fatalf("lazy ts: %d media=%q", rec.Code, v.Media)
	}
	waitOpen(t, &open2, 0)
	media := httptest.NewServer(w.handler())
	defer media.Close()
	watchTS(t, media.URL+"/t/live.ts", 2000)

	rec = workerReq(t, w, "POST", "/api/channels", `{"id":"d","url":"`+pipe.URL+`/stream","format":"dash","idle":"30s","lazy":true}`, "")
	if rec.Code != 200 {
		t.Fatalf("lazy dash register: %d", rec.Code)
	}
	if rec := workerReq(t, w, "GET", "/d/live.mpd", "", ""); rec.Code != 503 || !strings.Contains(rec.Body.String(), "ts or hls") {
		t.Fatalf("dash from a raw TS source: %d %s", rec.Code, rec.Body)
	}
	// Free the sources now: the test servers wait for open connections, which
	// the channels would hold until their idle period.
	for _, id := range []string{"h", "o", "t", "d"} {
		workerReq(t, w, "DELETE", "/api/channels/"+id, "", "")
	}
}
