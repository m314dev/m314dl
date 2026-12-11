package engine

import (
	"context"
	"fmt"

	"github.com/m314dev/m314dl/internal/manifest"
)

// A Fetcher brings one segment at a time, outside the ordered pipeline, for
// a viewer who seeks back into a live source's DVR window. It decrypts the
// way the pipeline does for a TS segment: AES-128, SAMPLE-AES, BBTS. An fMP4
// segment needs the decryptor built from its init, which lives with the
// stream's pipeline, so a Fetcher is for TS tracks.
type Fetcher struct {
	cfg Config
	kc  *keyCache
}

// NewFetcher fetches with the client and keys of cfg.
func NewFetcher(cfg Config) *Fetcher {
	return &Fetcher{cfg: cfg, kc: &keyCache{client: cfg.Client}}
}

// Fetch downloads seg and returns its decrypted bytes.
func (f *Fetcher) Fetch(ctx context.Context, seg *manifest.Segment) ([]byte, error) {
	rng := ""
	if r := seg.Range; r != nil {
		rng = fmt.Sprintf("bytes=%d-", r.Start)
		if r.End >= 0 {
			rng = fmt.Sprintf("bytes=%d-%d", r.Start, r.End)
		}
	}
	data, _, err := f.cfg.Client.FetchBytes(ctx, seg.URL, rng)
	if err != nil {
		return nil, err
	}
	var keys map[[16]byte][]byte
	if f.cfg.Keys != nil {
		keys = f.cfg.Keys.Map()
	}
	it := item{seg: seg, url: seg.URL, rng: seg.Range, key: seg.Key, seq: seg.Seq}
	return decryptSegment(ctx, f.kc, nil, 0, f.cfg.BBTSKey, keys, it, data)
}
