package source

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m314dev/m314dl/internal/httpx"
	"github.com/m314dev/m314dl/internal/manifest"
)

// signingProvider stands in for an IPTV panel: the input URL answers 302 to
// a signed link, and each link answers the playlist a few times, then 403.
// Every visit to the input URL issues a new link. With refuseNew set, new
// links are refused at once, the way a provider that ties a live session to
// the client behaves while the old session is still open.
type signingProvider struct {
	mu        sync.Mutex
	issued    int            // links handed out
	fetches   map[string]int // playlist fetches per token
	seq       int64
	lives     int  // fetches a link survives
	refuseNew bool // every token after the first answers 403 at once
	srv       *httptest.Server
}

func newSigningProvider(lives int) *signingProvider {
	p := &signingProvider{fetches: map[string]int{}, lives: lives}
	mux := http.NewServeMux()
	mux.HandleFunc("/live/u/p/7.m3u8", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.issued++
		tok := fmt.Sprintf("t%d", p.issued)
		p.mu.Unlock()
		http.Redirect(w, r, "/lb/7.m3u8?token="+tok, http.StatusFound)
	})
	mux.HandleFunc("/lb/7.m3u8", func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("token")
		p.mu.Lock()
		p.fetches[tok]++
		n := p.fetches[tok]
		refuse := n > p.lives || (p.refuseNew && tok != "t1")
		p.seq++
		seq := p.seq
		p.mu.Unlock()
		if refuse {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:4,\nseg%d.ts\n#EXTINF:4,\nseg%d.ts\n", seq, seq, seq+1)
	})
	p.srv = httptest.NewServer(mux)
	return p
}

func (p *signingProvider) counts() (issued int, perToken map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]int{}
	for k, v := range p.fetches {
		out[k] = v
	}
	return p.issued, out
}

// liveOn loads the provider's channel the way a worker does and returns a
// Live whose Reload loads it again.
func liveOn(t *testing.T, p *signingProvider) (*Live, *httpx.Client) {
	t.Helper()
	client, err := httpx.New(httpx.Options{Retries: 1})
	if err != nil {
		t.Fatal(err)
	}
	logv := func(string, ...any) {}
	input := p.srv.URL + "/live/u/p/7.m3u8"
	m, kind, err := LoadManifest(context.Background(), client, input, logv)
	if err != nil {
		t.Fatal(err)
	}
	if kind != "hls" || len(m.Streams) != 1 || !strings.Contains(m.Streams[0].PlaylistURL, "token=t1") {
		t.Fatalf("loaded %s with %d streams, playlist %q; want hls, 1 stream on the signed link", kind, len(m.Streams), m.Streams[0].PlaylistURL)
	}
	in := NewLive(kind, client, nil, m.Streams)
	in.Reload = func(ctx context.Context) ([]*manifest.Stream, error) {
		m, _, err := LoadManifest(ctx, client, input, logv)
		if err != nil {
			return nil, err
		}
		return m.Streams, nil
	}
	return in, client
}

// An expired link is replaced in the same tick: the refresh that was refused
// still returns a playlist, read from the new link, and the old link is never
// fetched again.
func TestRefreshRenewsAnExpiredLink(t *testing.T) {
	p := newSigningProvider(3)
	defer p.srv.Close()
	in, _ := liveOn(t, p)
	refresh := in.Refresh("v1", func(string, ...any) {})
	ctx := context.Background()

	// the first link: loaded once, then two refreshes, then it is spent
	for i := 0; i < 2; i++ {
		if _, err := refresh(ctx); err != nil {
			t.Fatalf("refresh %d on the first link: %v", i, err)
		}
	}
	cur, err := refresh(ctx)
	if err != nil {
		t.Fatalf("the refresh that found the link expired should have renewed it: %v", err)
	}
	if !strings.Contains(in.Track("v1").PlaylistURL, "token=t2") {
		t.Fatalf("track still on %q after a refused refresh", in.Track("v1").PlaylistURL)
	}
	if len(cur.Segments) != 2 || cur.MediaSeq == 0 {
		t.Fatalf("renewed refresh returned %d segments, seq %d", len(cur.Segments), cur.MediaSeq)
	}
	if n := in.Relinks.Load(); n != 1 {
		t.Fatalf("Relinks = %d, want 1", n)
	}
	if _, err := refresh(ctx); err != nil {
		t.Fatalf("refresh on the new link: %v", err)
	}
	issued, per := p.counts()
	if issued != 2 || per["t1"] != 4 || per["t2"] != 2 {
		t.Fatalf("issued %d links, fetches per token %v; want 2 links, t1 fetched 4 times (3 good, 1 refused), t2 twice", issued, per)
	}
}

// A provider that refuses new links too puts the channel on hold: no fetch
// at all during the hold, the dead link is not retried after it, and the
// hold doubles while links keep failing.
func TestRefreshBacksOffWhenNewLinksAreRefused(t *testing.T) {
	p := newSigningProvider(1)
	p.refuseNew = true
	defer p.srv.Close()
	in, _ := liveOn(t, p)
	refresh := in.Refresh("v1", func(string, ...any) {})
	ctx := context.Background()

	// t1 was spent by the load; this refresh is refused, t2 is issued and
	// refused at once: hold.
	if _, err := refresh(ctx); err == nil {
		t.Fatal("expected the refresh to fail when the new link is refused too")
	}
	issued, per := p.counts()
	if issued != 2 || per["t2"] != 1 {
		t.Fatalf("after the first refusal: %d links, fetches %v; want t2 issued and tried once", issued, per)
	}
	wait, dead := in.relinkState()
	if !dead || wait <= 0 || wait > relinkHold {
		t.Fatalf("hold %s, dead %v; want a hold of up to %s with the links marked dead", wait, dead, relinkHold)
	}
	// During the hold nothing is fetched.
	if _, err := refresh(ctx); err == nil || !strings.Contains(err.Error(), "asking for a new one in") {
		t.Fatalf("refresh during the hold: %v", err)
	}
	if issued2, per2 := p.counts(); issued2 != issued || per2["t2"] != per["t2"] || per2["t1"] != per["t1"] {
		t.Fatalf("a refresh during the hold touched the provider: %d links, fetches %v", issued2, per2)
	}
	// After the hold the dead link is skipped: straight to a new link, which
	// is refused, and the hold doubles.
	in.relink.mu.Lock()
	in.relink.holdUntil = time.Now().Add(-time.Second)
	in.relink.last = time.Now().Add(-relinkGap - time.Second)
	in.relink.mu.Unlock()
	if _, err := refresh(ctx); err == nil {
		t.Fatal("expected the refresh after the hold to fail: the new link is refused")
	}
	issued3, per3 := p.counts()
	if issued3 != 3 || per3["t2"] != 1 || per3["t3"] != 1 {
		t.Fatalf("after the hold: %d links, fetches %v; want t3 issued and tried once, t2 not touched again", issued3, per3)
	}
	in.relink.mu.Lock()
	backoff := in.relink.backoff
	in.relink.mu.Unlock()
	if backoff != 4*relinkHold {
		t.Fatalf("backoff after two refused links = %s, want %s", backoff, 4*relinkHold)
	}
	// A link that is refused sooner than relinkGap after it was issued does
	// not trigger another ask: the provider gets quiet time instead.
	in.relink.mu.Lock()
	in.relink.holdUntil = time.Time{}
	in.relink.mu.Unlock()
	if _, err := refresh(ctx); err == nil || !strings.Contains(err.Error(), "waiting") {
		t.Fatalf("a refusal right after a reload should wait, got: %v", err)
	}
	if issued4, _ := p.counts(); issued4 != 3 {
		t.Fatalf("asked for a link %d times, want 3: the fourth ask came too soon", issued4)
	}
	// Once a link works again the backoff is forgotten.
	p.mu.Lock()
	p.refuseNew = false
	p.lives = 100
	p.mu.Unlock()
	in.relink.mu.Lock()
	in.relink.holdUntil = time.Time{}
	in.relink.last = time.Now().Add(-relinkGap - time.Second)
	in.relink.mu.Unlock()
	if _, err := refresh(ctx); err != nil {
		t.Fatalf("refresh once links work again: %v", err)
	}
	in.relink.mu.Lock()
	backoff, dead = in.relink.backoff, in.relink.dead
	in.relink.mu.Unlock()
	if backoff != 0 || dead {
		t.Fatalf("backoff %s, dead %v after a working link; want both cleared", backoff, dead)
	}
}

// Two tracks refused in the same tick ask for a new link once.
func TestRefreshRenewsOnceForAllTracks(t *testing.T) {
	p := newSigningProvider(1)
	defer p.srv.Close()
	in, _ := liveOn(t, p)
	// a second track that follows the same link
	a := *in.Track("v1")
	a.ID, a.Type = "a1", manifest.Audio
	in.mu.Lock()
	in.tracks["a1"] = &a
	in.mu.Unlock()
	in.Reload = func(ctx context.Context) ([]*manifest.Stream, error) {
		m, _, err := LoadManifest(ctx, in.Client, p.srv.URL+"/live/u/p/7.m3u8", func(string, ...any) {})
		if err != nil {
			return nil, err
		}
		b := *m.Streams[0]
		b.ID, b.Type = "a1", manifest.Audio
		return []*manifest.Stream{m.Streams[0], &b}, nil
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, id := range []string{"v1", "a1"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = in.Refresh(id, func(string, ...any) {})(context.Background())
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("track %d: %v", i, err)
		}
	}
	if issued, _ := p.counts(); issued != 2 {
		t.Fatalf("asked for a link %d times, want 2 (the load and one renewal for both tracks)", issued)
	}
	if n := in.Relinks.Load(); n != 1 {
		t.Fatalf("Relinks = %d, want 1", n)
	}
}
