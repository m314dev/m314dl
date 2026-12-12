package restream

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/m314dev/m314dl/internal/manifest"
)

// A live track can show the source's own DVR window without holding it. The
// media playlist lists every segment the source still lists, oldest first,
// ahead of the in-memory window, so a player shows a seek bar as long as the
// source's. Every segment is named by the source's sequence number, in
// memory and after, so its name never changes between two reloads. A viewer
// who seeks back asks for one the track no longer holds; the track fetches it
// from the source and decrypts it then, keeps the last few for the next
// viewer, and holds nothing else. RAM has the list, not the media.

// dvrCache is how many decrypted backlog segments a track keeps.
const dvrCache = 4

// DVRFetch downloads one source segment and decrypts it.
type DVRFetch func(ctx context.Context, seg *manifest.Segment) ([]byte, error)

type dvr struct {
	fetch DVRFetch

	mu    sync.Mutex
	segs  []manifest.Segment // the source's window, oldest first
	bySeq map[int64]*manifest.Segment
	cache map[int64][]byte
	order []int64 // cache insertion order, for eviction

	// ponytail: one source fetch at a time per track, so a viewer scrubbing
	// through two hours cannot flood a throttled source. A small pool if seek
	// latency with many viewers ever matters.
	fetching sync.Mutex
}

var errNoSegment = errors.New("no such segment")

// EnableDVR shows the source's window through this track. fetch brings a
// segment the track does not hold.
func (t *Track) EnableDVR(fetch DVRFetch) {
	t.dvr = &dvr{fetch: fetch, bySeq: map[int64]*manifest.Segment{}, cache: map[int64][]byte{}}
}

// IsFMP4 reports whether the track's segments are fMP4 rather than TS.
func (t *Track) IsFMP4() bool { return t.fmp4 }

// SetBacklog hands over the source's current segment list, as each refresh
// returns it. Segments the source no longer lists leave the playlist and the
// cache.
func (t *Track) SetBacklog(segs []manifest.Segment) {
	d := t.dvr
	if d == nil {
		return
	}
	longest := 0.0
	d.mu.Lock()
	d.segs = append([]manifest.Segment(nil), segs...)
	d.bySeq = make(map[int64]*manifest.Segment, len(d.segs))
	for i := range d.segs {
		d.bySeq[d.segs[i].Seq] = &d.segs[i]
		longest = max(longest, d.segs[i].Duration)
	}
	kept := d.order[:0]
	for _, seq := range d.order {
		if _, ok := d.bySeq[seq]; ok {
			kept = append(kept, seq)
		} else {
			delete(d.cache, seq)
		}
	}
	d.order = kept
	d.mu.Unlock()
	t.mu.Lock()
	if longest > t.targetDur {
		t.targetDur = longest
	}
	t.mu.Unlock()
	t.bumpVer()
}

// backlogLocked is the part of the source's window that lies before the
// visible in-memory segments: what the playlist lists ahead of them. Caller
// holds t.mu. The media sequence it implies never goes down from one render
// to the next, so a source that renumbers, or an output that carried its
// numbering over from before a source swap, cannot make a player's position
// jump; the window is cut short instead until the numbers catch up.
func (t *Track) backlogLocked(visible []*segment) []manifest.Segment {
	d := t.dvr
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	segs := d.segs
	first := t.seq
	if len(visible) > 0 {
		first = visible[0].seq
		oldest := visible[0].src
		segs = segs[:sort.Search(len(segs), func(i int) bool { return segs[i].Seq >= oldest })]
	}
	if ms := first - int64(len(segs)); ms < t.dvrFloor {
		segs = segs[min(int(t.dvrFloor-ms), len(segs)):]
	}
	t.dvrFloor = first - int64(len(segs))
	return segs
}

// dvrSegment serves a backlog segment by its playlist name, the source's
// sequence number, from the cache or from the source.
func (t *Track) dvrSegment(ctx context.Context, name string) ([]byte, error) {
	d := t.dvr
	seq, err := strconv.ParseInt(strings.TrimSuffix(name, "."+t.segExt), 10, 64)
	if d == nil || err != nil {
		return nil, errNoSegment
	}
	d.mu.Lock()
	if data, hit := d.cache[seq]; hit {
		d.mu.Unlock()
		return data, nil
	}
	src, ok := d.bySeq[seq]
	var seg manifest.Segment
	if ok {
		seg = *src
	}
	d.mu.Unlock()
	if !ok {
		return nil, errNoSegment
	}
	d.fetching.Lock()
	defer d.fetching.Unlock()
	d.mu.Lock()
	data, hit := d.cache[seq]
	d.mu.Unlock()
	if hit {
		return data, nil
	}
	if data, err = d.fetch(ctx, &seg); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.cache[seq] = data
	d.order = append(d.order, seq)
	for len(d.order) > dvrCache {
		delete(d.cache, d.order[0])
		d.order = d.order[1:]
	}
	d.mu.Unlock()
	return data, nil
}
