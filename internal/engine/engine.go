// Package engine downloads one stream (VOD or live) through a single
// pipeline: a feeder, then a worker pool, then an ordered writer. A live
// stream only differs in the feeder, which keeps discovering new segments.
// Everything after the feeder is the same code, so there are no separate VOD
// and live managers.
package engine

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/m314dev/m314dl/internal/bbts"
	"github.com/m314dev/m314dl/internal/httpx"
	"github.com/m314dev/m314dl/internal/manifest"
	"github.com/m314dev/m314dl/internal/mp4"
	"github.com/m314dev/m314dl/internal/sampleaes"
)

type Config struct {
	Client    *httpx.Client
	Threads   int      // concurrency ceiling; 0 = auto (up to adaptiveMax)
	Keys      *Keyring // CENC content keys by KID (zero KID = bare key); nil = none
	BBTSKey   []byte   // 16-byte AES key; when set, every .ts segment is BBTS-decrypted
	NoDecrypt bool     // -no-decrypt: write segments and init as received, encryption and all; no key is demanded
	AdFilters []*regexp.Regexp
	LiveLimit time.Duration   // stop live recording after this long (0 = until end)
	Stop      <-chan struct{} // graceful live stop: feeder exits, pipeline drains, mux proceeds
	FromStart bool            // live: download the whole DVR window instead of starting at the edge
	Progress  *Progress       // shared across streams; may be nil
	Verbose   func(format string, args ...any)
	// PartDir, when set, is where segment part files go instead of beside the
	// output. A stream's output already sits in its download's temp folder, so
	// this matters for a plain file, whose output is the finished file itself.
	PartDir string
	// Tee, when set, gets every committed segment right after it is written
	// to the output file, in order: a mux that runs while the download does.
	Tee io.Writer
	// Verbatim commits segment bytes exactly as received: no fake-image-header
	// strip, no decryption. A plain file's chunks are its own bytes. A PNG, or
	// a chunk that happens to start with 0xFFD8, must not be "de-obfuscated".
	Verbatim bool
	// PaceRealtime slows a Sink restream down to the source's real playback
	// rate. Without it a finite (VOD) source downloads as fast as it can and
	// floods the live output, overrunning a TS viewer's buffer or piling the
	// whole asset into the packager window at once. A live source already paces
	// itself, so leave this off there.
	PaceRealtime bool
	// Sink, when non-nil, receives the ordered, decrypted segments instead of a
	// file (live restreaming). The rest of the download pipeline is the same:
	// the same feeder, workers, decryption and strict in-order commit. So
	// restreaming gets every property the file path has (adaptive concurrency,
	// CENC/AES-128/BBTS decryption, live refresh, hole tolerance).
	Sink Sink
	// Warn reports a live source that has stopped moving: refreshes that keep
	// failing, or a window that keeps listing the same segments. Printed even
	// without -v, since a viewer sees only a frozen stream. Falls back to
	// Verbose when nil.
	Warn func(format string, args ...any)

	fileURL *fileURL // direct file behind an expiring redirect; set by DownloadFile
}

// InitChanger is an optional Sink capability: a sink that can take a new init
// segment mid-stream (the HLS publisher, which lists every init under its own
// name). A sink without it, such as the ffmpeg TS remux, gets only segments
// that decode with the first init; the others, typically a server side ad
// break with its own encoding, are skipped and the stream resumes when the
// first init returns.
type InitChanger interface {
	InitChangeOK() bool
}

// Sink is where one stream's ordered, decrypted segments go. It is the point
// where file output (the default) and live restreaming part ways. The packager
// on the other side turns these calls into a live HLS, DASH or TS output.
type Sink interface {
	// Init hands over the fMP4 initialization segment (the HLS EXT-X-MAP / DASH
	// init payload). Called at most once per init change, before the segments
	// that reference it. TS streams have no init and never call this.
	Init(data []byte) error
	// Segment hands over one decrypted media segment, in strict playback order.
	Segment(info SegmentInfo, data []byte) error
}

// SegmentInfo is the metadata a packager needs for each segment. Seq is the
// source's media sequence number and is for diagnostics only. The packager
// assigns its own output sequence that only ever goes up, so a source that
// rewinds its numbering cannot jam the output.
type SegmentInfo struct {
	Seq           int64
	Duration      float64 // seconds; 0 = unknown
	Discontinuity bool    // source signaled a discontinuity before this segment
}

// RefreshFunc re-fetches the playlist and returns the fresh stream state.
type RefreshFunc func(ctx context.Context) (*manifest.Stream, error)

type item struct {
	idx    int64
	seg    *manifest.Segment
	isInit bool
	url    string
	rng    *manifest.ByteRange
	key    *manifest.Key
	seq    int64
}

// DownloadStream downloads st into outPath as raw media, the segments written
// one after another. refresh is non-nil for live streams.
func DownloadStream(ctx context.Context, cfg Config, st *manifest.Stream, outPath string, refresh RefreshFunc) error {
	// cfg.Threads is the concurrency ceiling; 0 means auto (handled below).
	if cfg.Verbose == nil {
		cfg.Verbose = func(string, ...any) {}
	}
	if cfg.Warn == nil {
		cfg.Warn = cfg.Verbose
	}
	// CENC: decryption happens in this process, with no external mp4decrypt.
	//
	// The init segment decides whether a stream is encrypted; the manifest does
	// not. Packagers do leave out ContentProtection. A stream judged clear on
	// the manifest's word has its encrypted samples copied straight through,
	// which reaches the player as a black picture with working audio, and no
	// error is raised anywhere along the way.
	// An fMP4 stream, including fMP4 SAMPLE-AES (the cbcs scheme of CENC),
	// has its init segment's tenc and schm boxes name the scheme. The init is
	// fetched while the first segments download, and the writer waits for it
	// before the first commit, so its round trip costs nothing.
	init := &initInfo{done: make(chan struct{})}
	needInit := st.Init != nil && st.Init.URL != ""
	if !needInit {
		// -no-decrypt lifts both refusals: nothing is decrypted, so no key is
		// needed and there is nothing to check.
		if streamIsCENC(st) && !cfg.NoDecrypt {
			return fmt.Errorf("stream %s is CENC/DRM-protected; supply the content key with -key KID:KEY", st.ID)
		}
		// Transport-stream SAMPLE-AES (no init) needs a content key up front,
		// like CENC. Fail fast with a clear message instead of downloading
		// every segment and only then failing to decrypt.
		if !cfg.NoDecrypt {
			if err := sampleAESKeyKnown(cfg, st); err != nil {
				return err
			}
		}
		close(init.done)
	}

	// A stream with a single segment (SegmentBase or a plain file) streams
	// straight to disk. Restreaming skips this path because a sink needs
	// segment boundaries, and this path produces one blob.
	if cfg.Sink == nil && !st.Live && len(st.Segments) == 1 && st.Segments[0].Key == nil && st.Segments[0].Range == nil {
		if needInit {
			// The init has the final say on encryption, before any download.
			if _, _, err := init.load(ctx, cfg, st); err != nil {
				return err
			}
		}
		if err := downloadSingleFile(ctx, cfg, st, outPath); err != nil {
			return err
		}
		os.Remove(statePath(outPath)) // stale checkpoint from a chunked attempt that fell back here
		return nil
	}

	// File output opens the target and loads any resume checkpoint. Restreaming
	// has neither: its segments are short-lived and live starts at the edge, so
	// the state stays at zero and the feeder behaves like a fresh live run.
	var state *resumeState
	var out *os.File
	if cfg.Sink == nil {
		s, f, err := openOutput(outPath)
		if err != nil {
			return err
		}
		state, out = s, f
		defer out.Close()
		// Resuming: segments already written count as done, so progress and ETA
		// reflect real remaining work instead of restarting from 0/N.
		if cfg.Progress != nil {
			if n := state.NextIdx.Load(); n > 0 {
				cfg.Progress.AddDone(n)
			}
		}
	} else {
		state = &resumeState{}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if needInit {
		go func() {
			if _, _, err := init.load(ctx, cfg, st); err != nil {
				cancel()
			}
		}()
	}

	// Adaptive concurrency: start `ceiling` workers, gated by a limiter that the
	// controller resizes. With -t the ceiling is that count and the controller
	// starts right at it, backing off below it only under rate-limit pressure
	// and then climbing back. With no -t the ceiling is adaptiveMax and the
	// controller ramps up from adaptiveStart, hunting for the point where more
	// requests in flight stop helping.
	ceiling := cfg.Threads
	var ctl *controller
	if ceiling > 0 {
		ctl = newFixedController(ceiling) // user pinned -t: hold it, no ramp, no hunting
	} else {
		ceiling = adaptiveMax
		ctl = newController(ceiling) // no -t: auto-tune up to adaptiveMax
	}
	go ctl.run(ctx, cfg.Verbose)
	go func() { <-ctx.Done(); ctl.lim.unblock() }()
	workers := ceiling

	items := make(chan item, workers*2)
	results := make(chan result, workers*2)

	var wg sync.WaitGroup
	kc := &keyCache{client: cfg.Client}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker(ctx, cfg, ctl, outPath, items, results)
		}()
	}
	writerDone := make(chan error, 1)
	go func() {
		var err error
		if cfg.Sink != nil {
			err = sinkWriter(ctx, cfg, st.Live, outPath, state, kc, init, results)
		} else {
			err = writer(ctx, cfg, st.Live, out, outPath, state, kc, init, results)
		}
		if err != nil {
			// The writer is the only reader of `results`. Once it dies, the
			// workers fill the buffer and stop, the feeder stops on `items`, and
			// nothing below ever returns: the process sits on the same progress
			// line forever with no sockets open. Cancel so both unwind. The
			// caller sees the writer's error (feedErr is then Canceled).
			cancel()
		}
		writerDone <- err
	}()

	feedErr := feed(ctx, cfg, st, refresh, state, items)
	close(items)
	wg.Wait()
	close(results)
	werr := <-writerDone

	<-init.done
	if init.err != nil {
		return init.err
	}
	if feedErr != nil && !errors.Is(feedErr, context.Canceled) {
		return feedErr
	}
	if werr != nil {
		return werr
	}
	if err := ctx.Err(); err != nil && cfg.LiveLimit == 0 {
		return err
	}
	os.Remove(statePath(outPath))
	return nil
}

// initInfo is what the init segment tells the writer: the decryptor, when
// the stream is encrypted, and the track id fragments are retagged to. It is
// fetched alongside the first segments; done closes when it is known.
type initInfo struct {
	done    chan struct{}
	dec     *cencDecryptor // nil when the init shows the stream is not encrypted
	trackID uint32         // the init's sole track
	err     error
}

// wait blocks until the init is known and returns what it said.
func (in *initInfo) wait() (*cencDecryptor, uint32, error) {
	<-in.done
	return in.dec, in.trackID, in.err
}

// load fetches the init and settles what it says, once.
func (in *initInfo) load(ctx context.Context, cfg Config, st *manifest.Stream) (*cencDecryptor, uint32, error) {
	defer close(in.done)
	initSeg, err := fetchInit(ctx, cfg, st)
	// -no-decrypt builds no decryptor and demands no key. The init is still
	// fetched — the writer emits it, and its track id aligns the fragments —
	// and it is committed as received, protection boxes and all, so the output
	// stays a decryptable encrypted stream.
	if err == nil && !cfg.NoDecrypt {
		in.dec, err = newCencDecryptor(ctx, cfg, st, initSeg)
	}
	if err == nil && in.dec == nil && !cfg.NoDecrypt {
		err = sampleAESKeyKnown(cfg, st)
	}
	if err != nil {
		in.err = err
		return nil, 0, err
	}
	in.trackID = mp4.SoleTrackID(initSeg)
	return in.dec, in.trackID, nil
}

// sampleAESKeyKnown refuses a SAMPLE-AES stream whose key is neither
// fetchable nor supplied.
func sampleAESKeyKnown(cfg Config, st *manifest.Stream) error {
	if k := firstSampleAESKey(st); k != nil && !fetchableKeyURI(k.URI) && resolveKey(cfg.Keys.Map(), k.KID) == nil {
		return fmt.Errorf("stream %s uses SAMPLE-AES encryption; supply the content key with -key <hex-key>", st.ID)
	}
	return nil
}

// ---- resume state ----

// resumeState is shared by the feeder, which reads NextIdx, and the writer,
// which advances NextIdx and owns Offset. That is why NextIdx is atomic. Only
// the writer writes Offset, and it is read only by saves made from the writer
// goroutine.
type resumeState struct {
	NextIdx atomic.Int64
	Offset  int64
	mu      sync.Mutex // serializes save()
}

// resumeSnapshot is the on-disk JSON form.
type resumeSnapshot struct {
	NextIdx int64 `json:"next_idx"`
	Offset  int64 `json:"offset"`
}

func statePath(outPath string) string { return outPath + ".m314dl-state" }

// Resuming reports whether a download to outPath would carry on from an
// earlier run, so a Tee would miss what that run already wrote.
func Resuming(outPath string) bool {
	if _, err := os.Stat(statePath(outPath)); err == nil {
		return true
	}
	fi, err := os.Stat(outPath)
	return err == nil && fi.Size() > 0
}

// WholeFile reports whether DownloadStream would take st as one plain file
// rather than segment by segment, a path that bypasses the Tee.
func WholeFile(st *manifest.Stream) bool {
	return !st.Live && len(st.Segments) == 1 && st.Segments[0].Key == nil && st.Segments[0].Range == nil
}

func openOutput(outPath string) (*resumeState, *os.File, error) {
	st := &resumeState{}
	if b, err := os.ReadFile(statePath(outPath)); err == nil {
		var snap resumeSnapshot
		if json.Unmarshal(b, &snap) == nil {
			st.NextIdx.Store(snap.NextIdx)
			st.Offset = snap.Offset
		}
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, err
	}
	if fi, err := f.Stat(); err == nil && fi.Size() < st.Offset {
		st.NextIdx.Store(0) // state file lies; start over
		st.Offset = 0
	}
	if err := f.Truncate(st.Offset); err != nil {
		return nil, nil, err
	}
	if _, err := f.Seek(st.Offset, io.SeekStart); err != nil {
		return nil, nil, err
	}
	return st, f, nil
}

// save writes the resume checkpoint atomically: it writes a temp file and then
// renames it. A process killed without warning in the middle of a write can
// then never leave a half-written state file behind.
func (s *resumeState) save(outPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(resumeSnapshot{NextIdx: s.NextIdx.Load(), Offset: s.Offset})
	tmp := statePath(outPath) + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, statePath(outPath))
	}
}

// ---- feeder ----

func feed(ctx context.Context, cfg Config, st *manifest.Stream, refresh RefreshFunc, state *resumeState, items chan<- item) error {
	var idx int64
	seen := map[string]bool{}
	lastInit := ""
	deadline := time.Time{}
	if cfg.LiveLimit > 0 {
		deadline = time.Now().Add(cfg.LiveLimit)
	}

	emit := func(it item) bool {
		if it.idx < state.NextIdx.Load() {
			return true // already written in a previous run
		}
		select {
		case items <- it:
			return true
		case <-ctx.Done():
			return false
		}
	}

	push := func(cur *manifest.Stream) (int, bool) {
		// Build the whole batch first (a cheap walk in memory), publish the
		// total, then emit. Emitting blocks on the worker channel and so runs
		// at download speed. Counting there would grow the denominator over the
		// run and make the percentage slide backwards. Counting up front makes
		// the total final before the first progress tick. A live stream grows
		// at every refresh, but live shows elapsed time and a count rather
		// than a percentage, so there is no bar to run backwards.
		fresh := 0
		var batch []item
		curKeys := make(map[string]struct{}, len(cur.Segments))
		for i := range cur.Segments {
			seg := &cur.Segments[i]
			key := segKey(seg)
			curKeys[key] = struct{}{}
			if seen[key] {
				continue
			}
			seen[key] = true
			if skipAd(cfg.AdFilters, seg.URL) {
				cfg.Verbose("ad-skip: %s", seg.URL)
				continue
			}
			fresh++
			if init := segInit(seg, cur); init != nil && init.URL != lastInit {
				lastInit = init.URL
				batch = append(batch, item{idx: idx, isInit: true, url: init.URL, rng: init.Range})
				idx++
			}
			batch = append(batch, item{idx: idx, seg: seg, url: seg.URL, rng: seg.Range, key: seg.Key, seq: seg.Seq})
			idx++
		}
		if cfg.Progress != nil {
			cfg.Progress.AddTotal(int64(len(batch)))
		}
		for i := range batch {
			if !emit(batch[i]) {
				return fresh, false
			}
		}
		// Trim seen down to the segments the source still lists. Without this
		// the map grows by one URL per segment for the life of the run, with no
		// limit on a live channel that refreshes forever. A segment that has
		// left the source's window is never listed again, so forgetting it is
		// safe. A looping source that lists one again costs a single harmless
		// re-download.
		if len(seen) > len(curKeys) {
			for k := range seen {
				if _, ok := curKeys[k]; !ok {
					delete(seen, k)
				}
			}
		}
		return fresh, true
	}

	if st.Live && refresh != nil && !cfg.FromStart && state.NextIdx.Load() == 0 {
		// start at the live edge: mark the DVR backlog as seen, keep the last 3
		keep := 3
		if n := len(st.Segments); n > keep {
			for i := 0; i < n-keep; i++ {
				seen[segKey(&st.Segments[i])] = true
			}
		}
	}
	if _, ok := push(st); !ok {
		return ctx.Err()
	}
	if !st.Live || refresh == nil {
		return nil
	}

	// live loop
	interval := st.Refresh
	if interval <= 0 {
		interval = 4 * time.Second
	}
	// A live source that stops moving is worth a line on the console even
	// without -v. Either the refresh keeps failing, or it succeeds and keeps
	// listing the same segments (a manifest the server never updates, or one
	// the CDN hands back from cache). Say which, once every 30 seconds.
	lastNew, lastWarn := time.Now(), time.Time{}
	lastMediaSeq := st.MediaSeq
	stalled := func(format string, args ...any) {
		if time.Since(lastWarn) < 30*time.Second {
			cfg.Verbose(format, args...)
			return
		}
		lastWarn = time.Now()
		cfg.Warn(format, args...)
	}
	for {
		if !deadline.IsZero() && time.Now().After(deadline) {
			cfg.Verbose("live: recording limit reached")
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-cfg.Stop:
			cfg.Verbose("live: stop requested, finishing up")
			return nil
		case <-time.After(interval):
		}
		cur, err := refresh(ctx)
		if err != nil {
			stalled("live: %s: refresh failed (will keep trying): %v", st.ID, err)
			continue
		}
		// A playlist whose numbering went backwards comes from a packager that
		// started over. Its identities now name different content, so what
		// was seen under the old numbering must not hide the new segments.
		if cur.MediaSeq < lastMediaSeq {
			cfg.Verbose("live: %s: media sequence went back from %d to %d; forgetting the seen window", st.ID, lastMediaSeq, cur.MediaSeq)
			seen = map[string]bool{}
		}
		lastMediaSeq = cur.MediaSeq
		fresh, ok := push(cur)
		if !ok {
			return ctx.Err()
		}
		if fresh > 0 {
			lastNew = time.Now()
		} else if since := time.Since(lastNew); since > 30*time.Second {
			last := ""
			if n := len(cur.Segments); n > 0 {
				last = path.Base(strings.SplitN(cur.Segments[n-1].URL, "?", 2)[0])
			}
			stalled("live: %s: no new segments for %s, source still lists %d ending at %s",
				st.ID, since.Round(time.Second), len(cur.Segments), last)
		}
		if !cur.Live {
			cfg.Verbose("live: stream ended")
			return nil
		}
		if cur.Refresh > 0 {
			interval = cur.Refresh
		}
	}
}

func segInit(seg *manifest.Segment, st *manifest.Stream) *manifest.InitMap {
	if seg.Init != nil {
		return seg.Init
	}
	return st.Init
}

// segKey is how the feeder tells a segment it has already fetched from a new
// one across refreshes: the segment's Identity when the manifest gives one,
// else its URL. The URL alone would make a live channel republish its whole
// window the moment the source URL is replaced with a freshly signed one.
func segKey(seg *manifest.Segment) string {
	if seg.Identity != "" {
		return seg.Identity + rangeKey(seg.Range)
	}
	return seg.URL + rangeKey(seg.Range)
}

func rangeKey(r *manifest.ByteRange) string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("@%d-%d", r.Start, r.End)
}

func skipAd(filters []*regexp.Regexp, u string) bool {
	for _, re := range filters {
		if re.MatchString(u) {
			return true
		}
	}
	return false
}

// ---- workers ----

type result struct {
	it       item
	err      error
	pressure int
}

// worker streams each segment to its part file. It does not decrypt and does
// not keep the segment in memory; the writer decrypts and assembles in order.
//
// Restreaming keeps the part file too, even though its writer reads the whole
// thing straight back into RAM to decrypt it. Holding those bytes in memory
// instead was tried and reverted. The pipeline is 64 workers deep with a
// results channel twice that size. That depth costs nothing when it is counted
// in file handles, and 19 GB in one process when it is counted in segments.
// Point the spool at a tmpfs and the writes never reach a disk anyway, with a
// size cap the kernel enforces, which is the part an in-process buffer was
// missing.
func worker(ctx context.Context, cfg Config, ctl *controller, outPath string, items <-chan item, results chan<- result) {
	for it := range items {
		if err := ctl.lim.acquire(ctx); err != nil {
			return
		}
		if cfg.Progress != nil {
			cfg.Progress.AddConns(1)
		}
		pressure, err := downloadSegment(ctx, cfg, ctl, it, partPath(cfg.PartDir, outPath, it.idx))
		if cfg.Progress != nil {
			cfg.Progress.AddConns(-1)
		}
		ctl.lim.release()
		if pressure > 0 {
			ctl.addPressure(pressure)
		}
		if err != nil {
			ctl.addErr()
		}
		select {
		case results <- result{it: it, err: err, pressure: pressure}:
		case <-ctx.Done():
			return
		}
	}
}

// decryptSegment applies the same in-place transforms the old inline path
// did, in the same order: strip the fake image header, then CENC, then
// AES-128, then BBTS. trackID is the fMP4 init's only track (0 for TS, or for
// an init with several tracks).
//
// cfg.NoDecrypt skips every decrypt and the cleanups that strip protection
// metadata: no key is fetched, senc, saiz and saio stay in the fragments, and
// the init keeps its tenc, sinf and pssh, so what is committed is the source's
// own encrypted stream, ready to be decrypted later with any tool given the
// key. The two fixups that are not decryption still run: the fake image header
// some CDNs prepend is stripped (an AES-128 segment is exempt as before — its
// bytes are ciphertext), and fragments are aligned with their init.
func decryptSegment(ctx context.Context, cfg Config, kc *keyCache, dec *cencDecryptor, trackID uint32, it item, data []byte) ([]byte, error) {
	// AES-128 encrypts the whole segment, so before decrypting there is no TS
	// sync byte or MP4 box to find, only random-looking bytes. Ciphertext that
	// happened to start with FF D8 (JPEG) and to hold three 0x47 bytes 188
	// apart was once cut to a length that was not a multiple of the block size
	// (3isk/grzcdn seg 188). So strip after decrypting instead.
	aes128 := it.key != nil && it.key.Method == manifest.EncAES128
	if !aes128 {
		data = stripFakeImageHeader(data)
	}
	if !cfg.NoDecrypt {
		// fMP4 CENC and fMP4 SAMPLE-AES (which is cbcs) both decrypt through the
		// CENC path. The init's tenc and schm boxes already chose the scheme when
		// dec was built.
		if !it.isInit && dec != nil && it.key != nil &&
			(it.key.Method == manifest.EncCENC || it.key.Method == manifest.EncSampleAES) {
			if err := dec.decrypt(data); err != nil {
				return nil, fmt.Errorf("CENC decrypt: %w", err)
			}
			// The samples are now plaintext. Drop the senc, saiz and saio boxes so
			// nothing downstream treats the fragment as still encrypted.
			data = mp4.StripFragmentProtection(data)
		}
		// Transport-stream SAMPLE-AES (no fMP4 init): decrypt the elementary
		// streams the way Apple's spec describes and write out a clean TS.
		if !it.isInit && dec == nil && it.key != nil && it.key.Method == manifest.EncSampleAES {
			key, err := sampleAESKey(ctx, kc, cfg.Keys.Map(), it.key)
			if err != nil {
				return nil, err
			}
			iv := it.key.IV
			if iv == nil {
				iv = make([]byte, 16)
				binary.BigEndian.PutUint64(iv[8:], uint64(it.seq))
			}
			out, err := sampleaes.Decrypt(data, key, iv)
			if err != nil {
				return nil, fmt.Errorf("SAMPLE-AES decrypt: %w", err)
			}
			data = out
		}
		if aes128 {
			key, err := kc.get(ctx, it.key.URI)
			if err != nil {
				return nil, fmt.Errorf("fetch AES key: %w", err)
			}
			iv := it.key.IV
			if iv == nil {
				iv = make([]byte, 16)
				binary.BigEndian.PutUint64(iv[8:], uint64(it.seq))
			}
			data, err = decryptAES128CBC(data, key, iv)
			if err != nil {
				return nil, err
			}
			data = stripFakeImageHeader(data)
		}
		// BBTS: an iQiyi-style cipher over the whole TS segment. The key is supplied
		// separately; the IV is carried in each segment's own SDT table. Media
		// segments only, never the init.
		if len(cfg.BBTSKey) > 0 && !it.isInit {
			out, err := bbts.Decrypt(data, cfg.BBTSKey)
			if err != nil {
				return nil, fmt.Errorf("BBTS decrypt: %w", err)
			}
			data = out
		}
		// CENC init: remove its protection (rename encv to avc1, drop sinf and
		// pssh) so the muxed or raw output is not marked encrypted while its
		// samples are now plaintext.
		if it.isInit && dec != nil {
			data = mp4.SanitizeInit(data)
		}
	}
	// fMP4 media: make the fragment agree with its init. A Smooth Streaming
	// source has a synthesized init, so its PIFF fragments must be re-tagged
	// with the init's track id and given the tfdt (decode time) box they lack.
	// A packaged DASH or HLS fragment already matches and passes through
	// unchanged. This runs after the decrypt, which needs the original moof
	// offsets.
	if !it.isInit && trackID != 0 {
		data = mp4.NormalizeFragment(data, trackID)
	}
	return data, nil
}

// stripFakeImageHeader removes the fake PNG, JPEG, GIF, BMP or WebP header some
// CDNs put in front of TS segments as a crude disguise. The real TS or fMP4
// payload starts at the first 0x47 sync byte or at the first 'ftyp', 'styp' or
// 'moof' box.
func stripFakeImageHeader(b []byte) []byte {
	if len(b) < 12 {
		return b
	}
	isPNG := b[0] == 0x89 && b[1] == 'P' && b[2] == 'N' && b[3] == 'G'
	isJPG := b[0] == 0xFF && b[1] == 0xD8
	isGIF := b[0] == 'G' && b[1] == 'I' && b[2] == 'F'
	isBMP := b[0] == 'B' && b[1] == 'M'
	// some sources put a 1x1 WebP before every segment
	isWEBP := string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP"
	if !isPNG && !isJPG && !isGIF && !isBMP && !isWEBP {
		return b
	}
	// TS: scan for 3 consecutive sync bytes 188 apart
	for i := 0; i < len(b)-188*2-1; i++ {
		if b[i] == 0x47 && b[i+188] == 0x47 && b[i+376] == 0x47 {
			return b[i:]
		}
	}
	// fMP4: box header
	for i := 4; i < len(b)-8; i++ {
		tag := string(b[i : i+4])
		if tag == "ftyp" || tag == "styp" || tag == "moof" || tag == "sidx" {
			return b[i-4:]
		}
	}
	return b
}

// ---- AES-128 ----

type keyCache struct {
	client *httpx.Client
	mu     sync.Mutex
	keys   map[string][]byte
}

func (kc *keyCache) get(ctx context.Context, uri string) ([]byte, error) {
	kc.mu.Lock()
	defer kc.mu.Unlock()
	if kc.keys == nil {
		kc.keys = map[string][]byte{}
	}
	if k, ok := kc.keys[uri]; ok {
		return k, nil
	}
	var key []byte
	if strings.HasPrefix(uri, "data:") {
		i := strings.Index(uri, ",")
		if i < 0 {
			return nil, fmt.Errorf("bad data: key URI")
		}
		payload := uri[i+1:]
		if strings.Contains(uri[:i], "base64") {
			b, err := base64.StdEncoding.DecodeString(payload)
			if err != nil {
				return nil, err
			}
			key = b
		} else {
			key = []byte(payload)
		}
	} else {
		b, _, err := kc.client.FetchBytes(ctx, uri, "")
		if err != nil {
			return nil, err
		}
		key = b
	}
	if len(key) != 16 {
		return nil, fmt.Errorf("AES-128 key is %d bytes, want 16", len(key))
	}
	kc.keys[uri] = key
	return key, nil
}

func decryptAES128CBC(data, key, iv []byte) ([]byte, error) {
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("encrypted segment length %d not a multiple of 16", len(data))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
	// Remove the PKCS7 padding. Be tolerant: leave the data as it is when the
	// padding looks invalid.
	pad := int(out[len(out)-1])
	if pad >= 1 && pad <= 16 && pad <= len(out) {
		valid := true
		for _, p := range out[len(out)-pad:] {
			if int(p) != pad {
				valid = false
				break
			}
		}
		if valid {
			out = out[:len(out)-pad]
		}
	}
	return out, nil
}

// ---- ordered writer ----

// pend is a segment that has been downloaded but not yet committed: either an
// item whose part file is on disk, or a hole in a live stream (a failed
// segment that was skipped).
type pend struct {
	it   item
	hole bool
}

// commitInOrder drains results and commits segments in strict index order. It
// is the one place that handles ordering and live holes, shared by the file
// writer and the restream sink writer. The two differ only in `commit` (what
// to do with a ready segment) and `afterCommit` (bookkeeping after each
// segment; may be nil). It returns the first fatal error, or a missing-segments
// error when the stream ended with gaps that a non-live run cannot accept.
func commitInOrder(cfg Config, live bool, state *resumeState, results <-chan result,
	commit func(idx int64, p pend) error, afterCommit func(next int64)) error {
	pending := map[int64]pend{}
	var failed error
	for r := range results {
		if r.err != nil {
			if failed == nil {
				failed = fmt.Errorf("segment %d (%s): %w", r.it.idx, r.it.url, r.err)
			}
			// A stopped run cancels every fetch in flight at once. Dozens of
			// "segment failed: context canceled" lines would be noise, since
			// nothing really failed.
			if !errors.Is(r.err, context.Canceled) {
				cfg.Verbose("segment failed: %s: %v", r.it.url, r.err)
			}
			if live {
				// live: the segment is gone; a hole keeps the stream moving
				pending[r.it.idx] = pend{hole: true}
			}
			// VOD: no hole. The resume index must not move past a failed
			// segment, or a resume would silently skip it.
			continue
		}
		pending[r.it.idx] = pend{it: r.it}
		for {
			idx := state.NextIdx.Load()
			p, ok := pending[idx]
			if !ok {
				break
			}
			delete(pending, idx)
			if err := commit(idx, p); err != nil {
				return err
			}
			next := state.NextIdx.Add(1)
			if cfg.Progress != nil {
				cfg.Progress.AddDone(1)
			}
			if afterCommit != nil {
				afterCommit(next)
			}
		}
	}
	// an index still pending means that segment failed to download
	if len(pending) > 0 && failed == nil {
		failed = fmt.Errorf("%d segments missing at end of stream", len(pending))
	}
	return failed
}

// writer commits segments to a single output file with resume checkpointing.
func writer(ctx context.Context, cfg Config, live bool, out *os.File, outPath string, state *resumeState, kc *keyCache, init *initInfo, results <-chan result) error {
	// commit decrypts one segment's part file and appends it to the output.
	// ponytail: reads the whole part file into memory to decrypt it (CENC and
	// AES need the full segment); peak memory is one segment instead of one per
	// worker. A streaming copy for clear segments could cut that to one buffer
	// if a huge clear segment ever turns up as a real problem.
	commit := func(idx int64, p pend) error {
		if p.hole {
			return nil
		}
		dec, trackID, err := init.wait()
		if err != nil {
			return err
		}
		data, err := readDecrypt(ctx, cfg, kc, dec, trackID, outPath, idx, p.it)
		if err != nil {
			return err
		}
		if _, err := out.Write(data); err != nil {
			return err
		}
		if cfg.Tee != nil {
			cfg.Tee.Write(data)
		}
		state.Offset += int64(len(data))
		return nil
	}
	// Checkpoint after every commit. This process may be killed without warning
	// (a TUI in raw mode turns Ctrl-C into a keypress instead of a signal), so
	// the state file must match what is on disk before the kill happens. A
	// stale offset would make openOutput truncate committed data and download
	// it again. The uncommitted tail still resumes from its part files, so a
	// kill costs at most the segments committed since the last save, a
	// quarter of a second of them. The write is atomic and tiny, but a file
	// create and rename per segment adds up on NTFS. The output is not fsynced: the OS writes it out within seconds on
	// its own, and on Windows a flush waits for the whole disk queue, which
	// stalled the download by a third while the mux wrote next to it. A
	// power cut inside that window leaves the file short of the checkpoint,
	// which openOutput notices and starts over.
	saved := time.Now()
	afterCommit := func(int64) {
		if time.Since(saved) >= saveEvery {
			state.save(outPath)
			saved = time.Now()
		}
	}
	err := commitInOrder(cfg, live, state, results, commit, afterCommit)
	state.save(outPath)
	return err
}

// sinkWriter commits segments to a Sink (live restreaming) instead of a file:
// same ordering and hole tolerance, no output file, no resume checkpoint.
func sinkWriter(ctx context.Context, cfg Config, live bool, outPath string, state *resumeState, kc *keyCache, init *initInfo, results <-chan result) error {
	var (
		paceStart  time.Time     // wall clock when realtime pacing began
		mediaClock time.Duration // media time emitted since pacing began
		emitted    int           // segments emitted (for the prime burst)
		firstInit  []byte        // the init the stream started with
		skipping   bool          // inside a run of segments the sink cannot take
		dec        *cencDecryptor
		trackID    uint32
		ready      bool // dec and trackID are known
	)
	canChange := false
	if ic, ok := cfg.Sink.(InitChanger); ok {
		canChange = ic.InitChangeOK()
	}
	commit := func(idx int64, p pend) error {
		if p.hole {
			return nil
		}
		if !ready {
			var err error
			if dec, trackID, err = init.wait(); err != nil {
				return err
			}
			ready = true
		}
		data, err := readDecrypt(ctx, cfg, kc, dec, trackID, outPath, idx, p.it)
		if err != nil {
			return err
		}
		if p.it.isInit {
			first := firstInit == nil
			if first {
				firstInit = data
			}
			same := first || bytes.Equal(data, firstInit)
			if !same && !canChange {
				if !skipping {
					cfg.Verbose("live: the source switched to a different init (an ad break?); this output cannot follow, skipping until it switches back")
				}
				skipping = true
				return nil
			}
			skipping = false
			// Fragments are retagged to their init's track id, so follow the
			// init that is now in force.
			if id := mp4.SoleTrackID(data); id != 0 {
				trackID = id
			}
			if same && !first && !canChange {
				return nil // the sink still holds this init
			}
			return cfg.Sink.Init(data)
		}
		if skipping {
			return nil
		}
		info := SegmentInfo{Seq: p.it.seq}
		if p.it.seg != nil {
			info.Duration = p.it.seg.Duration
			info.Discontinuity = p.it.seg.Discontinuity
		}
		if err := cfg.Sink.Segment(info, data); err != nil {
			return err
		}
		// Pace a finite restream to real time: send a short burst first so
		// players can start without waiting, then hold each further segment
		// for its own duration. Because segments are emitted in order here,
		// the sleep slows the whole pipeline down to the source's natural rate.
		// The download stops racing ahead, so the live output never floods. A
		// live source is already paced; skip it.
		if cfg.PaceRealtime && info.Duration > 0 {
			emitted++
			if emitted <= pacePrimeSegments {
				return nil
			}
			if paceStart.IsZero() {
				paceStart = time.Now()
			}
			mediaClock += time.Duration(info.Duration * float64(time.Second))
			if d := time.Until(paceStart.Add(mediaClock)); d > 0 {
				timer := time.NewTimer(d)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				}
			}
		}
		return nil
	}
	return commitInOrder(cfg, live, state, results, commit, nil)
}

// pacePrimeSegments is how many segments a paced restream sends back to back
// before slowing to real time. A player that joins then fills its buffer at
// once instead of waiting one segment duration per segment before playback
// starts.
const pacePrimeSegments = 3

// saveEvery is how often the resume checkpoint is written while segments
// commit.
const saveEvery = 250 * time.Millisecond

// readDecrypt reads a committed segment's part file, decrypts it in place and
// deletes the part file. Both writers use it. The part file is deleted even
// when the decrypt fails. Otherwise a worker killed and restarted on a bad
// stream would leave its segments behind, and 1430 of those directories once
// took up 43 GB that nobody could see.
func readDecrypt(ctx context.Context, cfg Config, kc *keyCache, dec *cencDecryptor, trackID uint32, outPath string, idx int64, it item) ([]byte, error) {
	part := partPath(cfg.PartDir, outPath, idx)
	data, err := os.ReadFile(part)
	if err != nil {
		return nil, fmt.Errorf("read segment %d: %w", idx, err)
	}
	defer os.Remove(part)
	if cfg.Verbatim {
		return data, nil
	}
	return decryptSegment(ctx, cfg, kc, dec, trackID, it, data)
}

// ---- plain file ----

// DownloadFile downloads a plain file. Its stream is either one whole-object
// segment (a single connection) or consecutive byte-range chunks of the object
// (parallel and resumable, through the ordinary segment pipeline). A server
// that passed the range probe but then answers a chunk with the whole object is
// caught by the worker (ErrRangeIgnored), and the download restarts on one
// connection, resuming from whatever unbroken prefix was already committed.
func DownloadFile(ctx context.Context, cfg Config, st *manifest.Stream, outPath string) error {
	if cfg.Verbose == nil {
		cfg.Verbose = func(string, ...any) {}
	}
	cfg.Verbatim = true
	cfg.AdFilters = nil // a URL filter meant for ad segments must not blank out the file
	// Already finished: full size on disk and no checkpoint. Without this check
	// a rerun (or a playlist rerun over done titles) finds no checkpoint, so
	// openOutput truncates and the whole file downloads again.
	if r := st.Segments[len(st.Segments)-1].Range; r != nil {
		if fi, err := os.Stat(outPath); err == nil && fi.Size() == r.End+1 {
			if _, err := os.Stat(statePath(outPath)); errors.Is(err, os.ErrNotExist) {
				cfg.Verbose("%s already complete", outPath)
				if cfg.Progress != nil {
					cfg.Progress.AddTotal(1)
					cfg.Progress.AddDone(1)
				}
				return nil
			}
		}
	}
	u := st.Segments[0].URL
	if st.PlaylistURL != "" && st.PlaylistURL != u {
		cfg.fileURL = &fileURL{origin: st.PlaylistURL, cur: u}
	}
	err := DownloadStream(ctx, cfg, st, outPath, nil)
	if !errors.Is(err, ErrRangeIgnored) {
		return err
	}
	cfg.Verbose("server ignored byte ranges; downloading on one connection")
	if cfg.fileURL != nil {
		u = cfg.fileURL.get()
	}
	single := *st
	single.Segments = []manifest.Segment{{URL: u}}
	return DownloadStream(ctx, cfg, &single, outPath, nil)
}

// fileURL is a direct file's current download URL, which can be resolved again
// from the URL the user gave. IPTV panels (Xtream Codes, XUI) and hosts with
// signed redirects send us to a token URL that expires soon. A long chunked
// download outlives it, and its later chunks are refused (406, 403).
// Requesting the origin again gives a fresh token.
type fileURL struct {
	origin string
	mu     sync.Mutex
	cur    string
}

func (f *fileURL) get() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cur
}

// refresh replaces stale with a freshly resolved URL. Workers refused on the
// same stale URL share one re-resolve: the lock is held while the request
// runs, so the others wait for it and then find cur already changed.
func (f *fileURL) refresh(ctx context.Context, c *httpx.Client, stale string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cur != stale {
		return nil
	}
	resp, err := c.Open(ctx, f.origin, "bytes=0-0")
	if err != nil {
		return err
	}
	resp.Body.Close()
	f.cur = httpx.FinalURL(resp, f.origin)
	return nil
}

// ---- single big file ----

// downloadSingleFile streams one URL to disk, resuming from the bytes already
// on disk.
func downloadSingleFile(ctx context.Context, cfg Config, st *manifest.Stream, outPath string) error {
	u := st.Segments[0].URL
	var offset int64
	if fi, err := os.Stat(outPath); err == nil {
		offset = fi.Size()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return nil // already complete
	case resp.StatusCode == http.StatusOK:
		offset = 0 // server ignored Range; start over
	case resp.StatusCode == http.StatusPartialContent:
	case resp.StatusCode >= 400:
		return &httpx.StatusError{Code: resp.StatusCode, URL: u}
	}
	if cfg.Progress != nil {
		cfg.Progress.AddTotal(1)
		if resp.ContentLength > 0 {
			// One sized segment like any other. A total of its own would
			// stand in for the whole job, and a small subtitle file next to
			// a long video then showed 100% from the first second.
			cfg.Progress.AddSized(resp.ContentLength)
		}
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(offset); err != nil {
		return err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	bp := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(bp)
	buf := *bp
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			if cfg.Progress != nil {
				cfg.Progress.AddBytes(int64(n))
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read body: %w", rerr)
		}
	}
	if cfg.Progress != nil {
		cfg.Progress.AddDone(1)
	}
	return nil
}

// TempDir is the folder one download stages its files in: raw streams, part
// files and the resume checkpoint. It sits beside the output as <name>.m314dl,
// so two downloads into one directory never share it, and a rerun of the same
// command finds it again and resumes. With root set (-temp-dir) the folder
// moves under root, and a short hash of the output's absolute path keeps two
// outputs that share a name but not a directory apart.
func TempDir(outPath, root string) string {
	base := strings.TrimSuffix(filepath.Base(outPath), filepath.Ext(outPath))
	if root == "" {
		return filepath.Join(filepath.Dir(outPath), base+".m314dl")
	}
	abs, err := filepath.Abs(outPath)
	if err != nil {
		abs = outPath
	}
	h := fnv.New32a()
	h.Write([]byte(abs))
	return filepath.Join(root, fmt.Sprintf("%s-%08x.m314dl", base, h.Sum32()))
}

// TempStreamPath is the raw file one stream downloads to inside its download's
// TempDir: <type>-<id><ext>, for example video-1.mp4 or subtitles-en.rawsub.
// Stream ids repeat across manifests ("video=3000000", "1"), so the folder is
// what keeps concurrent downloads apart; the file name alone could not.
func TempStreamPath(dir string, st *manifest.Stream, ext string) string {
	return filepath.Join(dir, fmt.Sprintf("%s-%s%s", st.Type, sanitize(st.ID), ext))
}

var badChars = regexp.MustCompile(`[^\w.\-]+`)

func sanitize(s string) string {
	s = badChars.ReplaceAllString(s, "_")
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}
