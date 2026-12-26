package worker

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/m314dev/m314dl/internal/serve"
)

// A source that sends live MPEG-TS and calls it a web page. The worker used
// to take it for a page and read it into memory for as long as it ran, with
// no channel to show for it. It is a live TS source like any other.
func TestWorkerLiveTSLabelledHTML(t *testing.T) {
	var open atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		open.Add(1)
		defer open.Add(-1)
		w.Header().Set("Content-Type", "text/html")
		run := make([]byte, 100*188)
		for n := uint32(0); r.Context().Err() == nil; {
			for off := 0; off < len(run); off, n = off+188, n+1 {
				run[off], run[off+1], run[off+2], run[off+3] = 0x47, 0x01, 0x00, 0x10
				binary.BigEndian.PutUint32(run[off+4:], n) // numbered, as watchTS checks
			}
			if _, err := w.Write(run); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
	}))
	defer origin.Close()
	w := newWorkerServer("", 32, "", "test", 0, nil)

	rec := workerReq(t, w, "POST", "/api/channels", `{"id":"tv","url":"`+origin.URL+`/s","format":"ts"}`, "")
	if rec.Code != 200 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	var v channelView
	json.Unmarshal(rec.Body.Bytes(), &v)
	if v.State != "running" || v.Source.Kind != "livets" {
		t.Fatalf("channel view: %+v", v)
	}
	media := httptest.NewServer(w.handler())
	defer media.Close()
	watchTS(t, media.URL+"/tv/live.ts", 2000)
	waitOpen(t, &open, 1)
	if rec := workerReq(t, w, "DELETE", "/api/channels/tv", "", ""); rec.Code != 200 {
		t.Fatalf("stop: %d", rec.Code)
	}
	waitOpen(t, &open, 0)
}

// A source that answers and then never finishes must not hold a channel start
// for ever: the start fails after its time limit, the connection is closed
// and no channel is left behind. The same holds when a viewer starts an
// on-demand channel.
func TestWorkerStartHasATimeLimit(t *testing.T) {
	defer func(d time.Duration) { serve.StartTimeout = d }(serve.StartTimeout)
	serve.StartTimeout = 300 * time.Millisecond
	var open atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		open.Add(1)
		defer open.Add(-1)
		w.Header().Set("Content-Type", "text/html")
		for r.Context().Err() == nil { // a few bytes now and then, never an end
			w.Write([]byte("<p>"))
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer origin.Close()
	w := newWorkerServer("", 32, "", "test", 0, nil)

	began := time.Now()
	rec := workerReq(t, w, "POST", "/api/channels", `{"id":"tv","url":"`+origin.URL+`/s"}`, "")
	if rec.Code != 400 {
		t.Fatalf("start from a source that never finishes: %d %s", rec.Code, rec.Body)
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("the start took %s to fail, with a limit of %s", d, serve.StartTimeout)
	}
	waitOpen(t, &open, 0)
	if rec := workerReq(t, w, "GET", "/api/channels/tv", "", ""); rec.Code != 404 {
		t.Errorf("a failed start left a channel: %d", rec.Code)
	}

	rec = workerReq(t, w, "POST", "/api/channels", `{"id":"od","url":"`+origin.URL+`/s","idle":"30s","lazy":true}`, "")
	if rec.Code != 200 {
		t.Fatalf("lazy registration: %d %s", rec.Code, rec.Body)
	}
	began = time.Now()
	if rec := workerReq(t, w, "GET", "/od/live.m3u8", "", ""); rec.Code != 503 {
		t.Fatalf("a viewer of a source that never finishes: %d %s", rec.Code, rec.Body)
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("the on-demand start took %s to fail, with a limit of %s", d, serve.StartTimeout)
	}
	waitOpen(t, &open, 0)
	workerReq(t, w, "DELETE", "/api/channels/od", "", "")
}
