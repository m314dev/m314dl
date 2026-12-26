package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// A body that never ends must not be read into memory without a limit. The
// read stops at the limit, the connection is closed, and the URL is not asked
// for again.
func TestEndlessBodyIsGivenUp(t *testing.T) {
	defer func(n int64) { maxBody = n }(maxBody)
	maxBody = 1 << 20
	var asked, open atomic.Int32
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 64<<10)
		switch r.URL.Path {
		case "/endless":
			asked.Add(1)
			open.Add(1)
			defer open.Add(-1)
			for sent.Load() < 256<<20 { // far past the limit, and still an end for a build that has none
				n, err := w.Write(chunk)
				if err != nil {
					return
				}
				sent.Add(int64(n))
			}
			<-r.Context().Done()
		case "/long": // says up front that it is too long
			w.Header().Set("Content-Length", strconv.FormatInt(maxBody+1, 10))
			w.Write(chunk)
		case "/fits":
			w.Write(make([]byte, maxBody))
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, _ := New(Options{Retries: 3})

	if _, _, err := c.FetchBytes(ctx, srv.URL+"/endless", ""); !errors.Is(err, ErrTooBig) {
		t.Fatalf("an endless body: %v, want ErrTooBig", err)
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("an endless body was asked for %d times, want once", n)
	}
	for deadline := time.Now().Add(5 * time.Second); open.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the connection to the endless body is still open")
		}
	}
	// What the kernel buffers on the way is sent but never read.
	if n := sent.Load(); n > 16<<20 {
		t.Errorf("the source sent %d MiB before the read stopped at %d MiB", n>>20, maxBody>>20)
	}
	if _, _, err := c.FetchLive(ctx, srv.URL+"/endless"); !errors.Is(err, ErrTooBig) {
		t.Errorf("an endless live playlist: %v, want ErrTooBig", err)
	}
	if _, _, err := c.FetchBytes(ctx, srv.URL+"/long", ""); !errors.Is(err, ErrTooBig) {
		t.Errorf("a body with a length over the limit: %v, want ErrTooBig", err)
	}
	if b, _, err := c.FetchBytes(ctx, srv.URL+"/fits", ""); err != nil || int64(len(b)) != maxBody {
		t.Errorf("a body at the limit: %d bytes, %v", len(b), err)
	}
}
