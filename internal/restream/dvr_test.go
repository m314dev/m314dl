package restream

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/m314dev/m314dl/internal/engine"
	"github.com/m314dev/m314dl/internal/manifest"
)

// window is a source's segment list from..to, one 6 s segment each, with a
// discontinuity on the third.
func window(from, to int64) []manifest.Segment {
	var segs []manifest.Segment
	for i := from; i <= to; i++ {
		segs = append(segs, manifest.Segment{URL: fmt.Sprintf("http://src/seg%d.ts", i), Duration: 6, Seq: i, Discontinuity: i == from+2})
	}
	return segs
}

func mediaSeqOf(pl string) string {
	for _, l := range strings.Split(pl, "\n") {
		if strings.HasPrefix(l, "#EXT-X-MEDIA-SEQUENCE:") {
			return strings.TrimPrefix(l, "#EXT-X-MEDIA-SEQUENCE:")
		}
	}
	return ""
}

func names(pl string) []string {
	var out []string
	for _, l := range strings.Split(pl, "\n") {
		if strings.HasSuffix(l, ".ts") {
			out = append(out, l)
		}
	}
	return out
}

// With a DVR window the playlist lists the source's segments ahead of the
// in-memory ones, numbered so the media sequence runs on without a gap, and
// a backlog segment is fetched from the source once, then served from the
// cache. The media sequence never goes down, whatever the source lists.
func TestDVRListsTheSourceWindow(t *testing.T) {
	tr := TrackFromStream("video", &manifest.Stream{Type: manifest.Video, Live: true}, true, "")
	NewPublisher().AddTrack(tr)
	var fetched []int64
	tr.EnableDVR(func(_ context.Context, seg *manifest.Segment) ([]byte, error) {
		fetched = append(fetched, seg.Seq)
		return []byte(seg.URL), nil
	})
	tr.SetBacklog(window(100, 109))
	if pl := string(tr.mediaPlaylist()); strings.Contains(pl, ".ts") {
		t.Fatalf("a window listed before the output has a number:\n%s", pl)
	}
	for seq := int64(108); seq <= 110; seq++ {
		if err := tr.Segment(engine.SegmentInfo{Seq: seq, Duration: 6}, bytes.Repeat([]byte{0x47}, 188)); err != nil {
			t.Fatal(err)
		}
	}
	pl := string(tr.mediaPlaylist())
	want := []string{"000100.ts", "000101.ts", "000102.ts", "000103.ts", "000104.ts", "000105.ts", "000106.ts", "000107.ts", "000108.ts", "000109.ts", "000110.ts"}
	if got := names(pl); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("segments listed:\n%v\nwant\n%v", got, want)
	}
	if ms := mediaSeqOf(pl); ms != "100" {
		t.Fatalf("media sequence %s, want 100", ms)
	}
	if !strings.Contains(pl, "#EXT-X-DISCONTINUITY\n#EXTINF:6.000,\n000102.ts") {
		t.Fatalf("the source's discontinuity is not carried:\n%s", pl)
	}
	if !strings.Contains(pl, "#EXT-X-TARGETDURATION:6\n") {
		t.Fatalf("target duration does not cover the window:\n%s", pl)
	}

	ctx := context.Background()
	for i := 0; i < 2; i++ {
		data, err := tr.dvrSegment(ctx, "000105.ts")
		if err != nil || string(data) != "http://src/seg105.ts" {
			t.Fatalf("000105: %q, %v", data, err)
		}
	}
	if len(fetched) != 1 {
		t.Fatalf("the source was asked %d times for one segment, want once", len(fetched))
	}
	if _, err := tr.dvrSegment(ctx, "000050.ts"); err != errNoSegment {
		t.Fatalf("a segment the source does not list: %v", err)
	}
	if _, err := tr.dvrSegment(ctx, "x.ts"); err != errNoSegment {
		t.Fatalf("a bad name: %v", err)
	}

	// The source drops its two oldest: so does the playlist.
	tr.SetBacklog(window(102, 111))
	pl = string(tr.mediaPlaylist())
	if ms := mediaSeqOf(pl); ms != "102" || names(pl)[0] != "000102.ts" {
		t.Fatalf("after the source dropped two: media sequence %s, first %s", ms, names(pl)[0])
	}
	// The source renumbers from 10: the media sequence holds at 102.
	tr.SetBacklog(window(10, 19))
	if ms := mediaSeqOf(string(tr.mediaPlaylist())); ms != "102" {
		t.Fatalf("after the source renumbered: media sequence %s, want 102", ms)
	}
	// Segments that aged out of memory stay listed under the same names,
	// now as part of the window, and are fetched from the source.
	tr.SetBacklog(window(102, 125))
	for seq := int64(111); seq <= 121; seq++ {
		tr.Segment(engine.SegmentInfo{Seq: seq, Duration: 6}, bytes.Repeat([]byte{0x47}, 188))
	}
	pl = string(tr.mediaPlaylist())
	got := names(pl)
	if ms := mediaSeqOf(pl); ms != "102" || got[0] != "000102.ts" || got[13] != "000115.ts" || got[14] != "000116.ts" || len(got) != 20 {
		t.Fatalf("after the window rolled: media sequence %s, %d names: %v", ms, len(got), got)
	}
	if data, _, _, held := tr.segmentByName("000108.ts"); held {
		t.Fatalf("000108.ts is still in memory (%d bytes) after the window rolled past it", len(data))
	}
	if data, err := tr.dvrSegment(ctx, "000108.ts"); err != nil || string(data) != "http://src/seg108.ts" {
		t.Fatalf("000108.ts after aging out: %q, %v", data, err)
	}
}
