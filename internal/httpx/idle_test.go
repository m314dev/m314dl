package httpx

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A connection that goes silent must not hold a request for ever: a live
// channel waits for it with nothing to play. One that is slow but moving, or
// whose caller is pausing, must be left alone.
func TestSilentConnectionIsGivenUp(t *testing.T) {
	var asked, lateAsked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/silent-once": // headers and half a body, then nothing
			w.Write([]byte("half"))
			if asked.Add(1) == 1 {
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
		case "/late": // answers, but only after the live limit
			lateAsked.Add(1)
			time.Sleep(500 * time.Millisecond)
			w.Write([]byte("late"))
		case "/never":
			<-r.Context().Done()
		case "/slow": // a byte at a time, for longer than any limit
			for range 10 {
				w.Write([]byte("x"))
				w.(http.Flusher).Flush()
				time.Sleep(60 * time.Millisecond)
			}
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := func() *Client {
		c, _ := New(Options{Retries: 1})
		c.s.Load().limits = idleLimits{fetch: time.Hour, live: 300 * time.Millisecond, retired: 300 * time.Millisecond, check: 20 * time.Millisecond}
		return c
	}

	c := client()
	if b, _, err := c.FetchLive(ctx, srv.URL+"/silent-once"); err != nil || string(b) != "half" {
		t.Fatalf("a playlist that went silent once: %q %v, want it fetched again", b, err)
	}
	if b, _, err := c.FetchLive(ctx, srv.URL+"/slow"); err != nil || len(b) != 10 {
		t.Fatalf("a slow playlist was cut: %d bytes, %v", len(b), err)
	}

	// A proxy that always answers late is waited for: the first playlist costs
	// one try given up, the ones after it none.
	c = client()
	for range 3 {
		if b, _, err := c.FetchLive(ctx, srv.URL+"/late"); err != nil || string(b) != "late" {
			t.Fatalf("a playlist that is always late: %q %v, want it waited for", b, err)
		}
	}
	if n := lateAsked.Load(); n != 4 {
		t.Fatalf("asked %d times for 3 late playlists, want 4", n)
	}

	// On a transport that was replaced, silence ends a request that had no
	// limit of its own. A slow one, or one nobody is reading, goes on.
	open := func(path string) (*http.Response, error) { return c.RangeGet(ctx, srv.URL+path, "") }
	slow, err := open("/slow")
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Body.Close()
	gone := make(chan error, 1)
	go func() { _, err := open("/never"); gone <- err }()
	time.Sleep(400 * time.Millisecond)
	select {
	case err := <-gone:
		t.Fatalf("given up before the transport was replaced: %v", err)
	default:
	}
	c.Replace(client())
	select {
	case err := <-gone:
		if err == nil || ctx.Err() != nil {
			t.Fatalf("silent request: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a silent request outlived the transport it was on")
	}
	if b, err := io.ReadAll(slow.Body); err != nil || len(b) != 10 {
		t.Fatalf("a paused download was cut: %d bytes, %v", len(b), err)
	}
}
