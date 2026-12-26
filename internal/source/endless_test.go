package source

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/m314dev/m314dl/internal/httpx"
)

// A source that answers with text and never stops must not be read into
// memory without a limit: LoadManifest refuses it at the most a playlist or a
// page can be, closes the connection and does not ask again.
func TestLoadManifestEndlessText(t *testing.T) {
	var asked, open atomic.Int32
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		open.Add(1)
		defer open.Add(-1)
		w.Header().Set("Content-Type", "text/html")
		chunk := []byte(strings.Repeat("<p>still not the end</p>\n", 4096))
		for sent.Load() < 512<<20 { // far past the limit, and still an end for a build that has none
			n, err := w.Write(chunk)
			if err != nil {
				return
			}
			sent.Add(int64(n))
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, _ := httpx.New(httpx.Options{Retries: 3})

	_, _, err := LoadManifest(ctx, client, srv.URL+"/page", func(string, ...any) {})
	if err == nil || !strings.Contains(err.Error(), "not a manifest or a web page") {
		t.Fatalf("endless text: %v, want it refused as too long", err)
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("the source was asked %d times, want once", n)
	}
	for deadline := time.Now().Add(5 * time.Second); open.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the connection to the source is still open")
		}
	}
	// What the kernel buffers on the way is sent but never read.
	if n := sent.Load(); n > fileMaxSniff+(16<<20) {
		t.Errorf("the source sent %d MiB before the read stopped at %d MiB", n>>20, fileMaxSniff>>20)
	}
}

// A live transport stream is a live transport stream whatever type the server
// gives it. Sent as text/html it used to be taken for a page and read for
// ever.
func TestLoadManifestLiveTSAsHTML(t *testing.T) {
	var open atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		open.Add(1)
		defer open.Add(-1)
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		for n := 0; r.Context().Err() == nil; n += 100 {
			if _, err := w.Write(tsStream(n, 100)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _ := httpx.New(httpx.Options{Retries: 1})

	m, kind, err := LoadManifest(ctx, client, srv.URL+"/live", func(string, ...any) {})
	if err != nil || kind != LiveTSKind || len(m.Streams) != 1 {
		t.Fatalf("live TS sent as text/html: kind %q, %v", kind, err)
	}
	for deadline := time.Now().Add(5 * time.Second); open.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the probe left its connection open")
		}
	}
}
