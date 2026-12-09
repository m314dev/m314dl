package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/m314dev/m314dl/internal/engine"
	"github.com/m314dev/m314dl/internal/httpx"
	"github.com/m314dev/m314dl/internal/manifest"
)

// Live is a running channel's input as its download loops see it: the HTTP
// client, the content keys and the current playlist of every selected track.
// All of it can be replaced while the loops run. A refresh reads the track's
// playlist URL from here each time, a segment fetch goes through Client, a
// decrypt looks its key up in Keys, so after Replace the very next refresh
// follows the new manifest and the output carries on in the same sequence.
// That is what lets a channel outlive a manifest URL whose token expires.
type Live struct {
	Kind   string
	Client *httpx.Client // replaced in place with Client.Replace
	Keys   *engine.Keyring

	// Reconnects counts the times the raw TS pipe had to open the source
	// again. Segmented sources do not reconnect; their refreshes fail and
	// retry instead, which Client's error count shows.
	Reconnects atomic.Int64

	// Reload, when set, loads the input again from the URL the channel was
	// started with and returns the same selection, so every track gets a
	// fresh playlist URL. Refresh calls it when the source refuses a track's
	// playlist (401, 403, 404 or 410). IPTV panels and signed CDNs answer the
	// input URL with a redirect to a link that lives for seconds or minutes;
	// once it expires every refresh fails until a new one is asked for.
	Reload func(ctx context.Context) ([]*manifest.Stream, error)

	// Relinks counts the reloads that gave the tracks a new playlist URL.
	Relinks atomic.Int64

	mu     sync.RWMutex
	tracks map[string]*manifest.Stream // by stream ID
	gen    int

	// relink is the state of asking for a new link, shared by the tracks.
	relink struct {
		mu        sync.Mutex
		last      time.Time     // when Reload last ran
		holdUntil time.Time     // nothing is fetched before this
		backoff   time.Duration // the next hold; doubles while links keep failing
		dead      bool          // the current links were refused; do not touch them again
	}
}

// relinkGap is the least time between two reloads. A link refused sooner
// than this after it was issued means the source is refusing the channel, not
// that the link expired, and asking again at once only makes that worse.
const relinkGap = 5 * time.Second

// relinkHold and relinkHoldMax bound the pause after a refused reload. Some
// providers tie a live session to the line, the channel and the client
// address, and refuse every new link while the old one is still being hit.
// The pause gives that session time to close.
const (
	relinkHold    = 5 * time.Second
	relinkHoldMax = time.Minute
)

// NewLive holds the input a channel starts with.
func NewLive(kind string, client *httpx.Client, keys map[[16]byte][]byte, selected []*manifest.Stream) *Live {
	l := &Live{Kind: kind, Client: client, Keys: engine.NewKeyring(keys), tracks: map[string]*manifest.Stream{}}
	for _, st := range selected {
		l.tracks[st.ID] = st
	}
	return l
}

// Track returns the current view of the track with this ID, or nil.
func (l *Live) Track(id string) *manifest.Stream {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.tracks[id]
}

// Tracks returns the current view of every track, in no particular order.
func (l *Live) Tracks() []*manifest.Stream {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]*manifest.Stream, 0, len(l.tracks))
	for _, st := range l.tracks {
		out = append(out, st)
	}
	return out
}

// Generation counts the replacements so far, starting at 0.
func (l *Live) Generation() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.gen
}

// Replace swaps the input. selected is the new source's selection and must
// contain every track currently running, matched by ID; a track that is
// missing fails the whole call and nothing changes, because a loop with no
// playlist to follow would have to stop. A nil client keeps the current one,
// nil keys keep the current keys. Whether the new tracks are compatible with
// the output (same codec and picture size) is for the caller to check.
func (l *Live) Replace(client *httpx.Client, keys map[[16]byte][]byte, selected []*manifest.Stream) error {
	byID := make(map[string]*manifest.Stream, len(selected))
	for _, st := range selected {
		byID[st.ID] = st
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id := range l.tracks {
		if byID[id] == nil {
			return fmt.Errorf("track %s is not in the new source", id)
		}
	}
	for id := range l.tracks {
		l.tracks[id] = byID[id]
	}
	if client != nil {
		l.Client.Replace(client)
	}
	if keys != nil {
		l.Keys.Set(keys)
	}
	l.gen++
	return nil
}

// Refresh returns the engine's refresh function for one track. Each call
// re-reads the track's current playlist URL, so a Replace takes effect on the
// next refresh tick with nothing else to do.
//
// With Reload set, a refused playlist (the link expired) makes the refresh
// ask for a new link and read that one in the same tick, so the output
// carries on without a gap. A link that is refused as well puts the channel
// on hold: nothing is fetched for a while, and the hold doubles each time up
// to a minute, then the next tick asks again.
func (l *Live) Refresh(id string, logv func(string, ...any)) engine.RefreshFunc {
	return func(ctx context.Context) (*manifest.Stream, error) {
		st := l.Track(id)
		if st == nil {
			return nil, fmt.Errorf("track %s has no source", id)
		}
		if l.Reload == nil {
			return RefreshFunc(l.Client, l.Kind, st, logv)(ctx)
		}
		if wait, dead := l.relinkState(); wait > 0 {
			return nil, fmt.Errorf("source refused the link; asking for a new one in %s", wait.Round(time.Second))
		} else if !dead {
			cur, err := RefreshFunc(l.Client, l.Kind, st, logv)(ctx)
			if err == nil || !refused(err) {
				return cur, err
			}
			logv("live: %s: the source refused the playlist link (%v); asking for a new one", id, err)
		}
		if err := l.doRelink(ctx, st, logv); err != nil {
			return nil, err
		}
		// Reload read the new link's playlist already; use it for this tick
		// instead of spending another fetch of a link that may live seconds.
		if fresh := l.Track(id); len(fresh.Segments) > 0 {
			l.relinkOK()
			cur := *fresh
			return &cur, nil
		}
		cur, err := RefreshFunc(l.Client, l.Kind, l.Track(id), logv)(ctx)
		switch {
		case err == nil:
			l.relinkOK()
		case refused(err):
			l.hold()
		}
		return cur, err
	}
}

// refused reports whether err is the source turning a link down for good:
// the statuses an expired or revoked signed link answers with.
func refused(err error) bool {
	var se *httpx.StatusError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	}
	return false
}

// relinkState says how long the hold has left, and whether the current links
// are known dead and must not be fetched again.
func (l *Live) relinkState() (wait time.Duration, dead bool) {
	l.relink.mu.Lock()
	defer l.relink.mu.Unlock()
	return time.Until(l.relink.holdUntil), l.relink.dead
}

// doRelink runs Reload once for all the tracks that were refused at the same
// time: the lock is held while it runs, so the others wait for it and then
// find their track already replaced. A refusal that comes within relinkGap of
// the last reload, or a reload that fails, puts the channel on hold.
func (l *Live) doRelink(ctx context.Context, stale *manifest.Stream, logv func(string, ...any)) error {
	l.relink.mu.Lock()
	defer l.relink.mu.Unlock()
	if l.tracks[stale.ID] != stale {
		return nil // another track already got the new links
	}
	if since := time.Since(l.relink.last); since < relinkGap {
		l.holdLocked()
		return fmt.Errorf("the new link was refused after %s; waiting %s before asking again", since.Round(time.Second), l.relink.backoff/2)
	}
	sel, err := l.Reload(ctx)
	l.relink.last = time.Now()
	if err != nil {
		l.holdLocked()
		return fmt.Errorf("ask for a new link: %w", err)
	}
	if err := l.Replace(nil, nil, sel); err != nil {
		l.holdLocked()
		return fmt.Errorf("ask for a new link: %w", err)
	}
	l.relink.dead = false
	l.Relinks.Add(1)
	logv("live: the source gave new playlist links for %d tracks", len(sel))
	return nil
}

// hold pauses every refresh for the current backoff and doubles it.
func (l *Live) hold() {
	l.relink.mu.Lock()
	defer l.relink.mu.Unlock()
	l.holdLocked()
}

func (l *Live) holdLocked() {
	if l.relink.backoff == 0 {
		l.relink.backoff = relinkHold
	}
	l.relink.holdUntil = time.Now().Add(l.relink.backoff)
	l.relink.dead = true
	if l.relink.backoff < relinkHoldMax {
		l.relink.backoff *= 2
	}
}

// relinkOK forgets the backoff once a new link works.
func (l *Live) relinkOK() {
	l.relink.mu.Lock()
	defer l.relink.mu.Unlock()
	l.relink.backoff = 0
}
