package restream

import (
	"testing"
	"time"

	"github.com/m314dev/m314dl/internal/engine"
	"github.com/m314dev/m314dl/internal/tstest"
)

// recSink keeps what the segmenter publishes.
type recSink struct {
	infos []engine.SegmentInfo
	segs  [][]byte
}

func (r *recSink) Init([]byte) error { return nil }
func (r *recSink) Segment(info engine.SegmentInfo, data []byte) error {
	r.infos = append(r.infos, info)
	r.segs = append(r.segs, append([]byte(nil), data...))
	return nil
}

// firstVideoStart returns the first video PES start in a segment and its
// offset in packets.
func firstVideoStart(seg []byte) ([]byte, int) {
	for off := 0; off+188 <= len(seg); off += 188 {
		p := seg[off : off+188]
		if pid := uint16(p[1]&0x1f)<<8 | uint16(p[2]); pid == tstest.VideoPID && p[1]&0x40 != 0 {
			return p, off / 188
		}
	}
	return nil, -1
}

// Segments are cut only where a keyframe starts, at the first one past the
// target, and every one begins with the tables.
func TestTSSegmenterCutsOnKeyframes(t *testing.T) {
	var g tstest.Gen // keyframe every 2 s
	rec := &recSink{}
	s := NewTSSegmenter(rec, 5*time.Second, nil)
	// Feed in odd-sized runs of whole packets, as the pipe does.
	stream := g.Seconds(31)
	for off := 0; off < len(stream); {
		n := min(len(stream)-off, 188*7)
		if err := s.Segment(engine.SegmentInfo{}, stream[off:off+n]); err != nil {
			t.Fatal(err)
		}
		off += n
	}
	// The stream starts at a keyframe at t=1 s and has one every 2 s. A 5 s
	// target cuts at the first keyframe 6 s on: 7, 13, 19, 25 and 31 s close
	// five segments; the last one is still open.
	if len(rec.segs) != 5 {
		t.Fatalf("published %d segments, want 5", len(rec.segs))
	}
	for i, seg := range rec.segs {
		if d := rec.infos[i].Duration; d != 6 {
			t.Errorf("segment %d: duration %v, want 6 (the first keyframe past the 5 s target)", i, d)
		}
		if rec.infos[i].Discontinuity {
			t.Errorf("segment %d: marked as a discontinuity", i)
		}
		if len(seg) < 2*188 || seg[1]&0x1f != 0 || seg[2] != 0 || uint16(seg[188+1]&0x1f)<<8|uint16(seg[188+2]) != tstest.PMTPID {
			t.Errorf("segment %d does not start with PAT then PMT", i)
		}
		p, at := firstVideoStart(seg)
		if p == nil || !tstest.Keyframe(p) {
			t.Errorf("segment %d: first video frame at packet %d is not a keyframe", i, at)
		}
		// Every video PES start inside has a known position: only the first
		// may be the cut, so no other packet starts a segment.
		for off := 0; off+188 <= len(seg); off += 188 {
			p := seg[off : off+188]
			if p[0] != 0x47 {
				t.Fatalf("segment %d: packet %d lost sync", i, off/188)
			}
		}
	}
	// Continuity counters run on across segments: the first video packet of
	// segment 1 follows the last of segment 0.
	last := lastPacketOf(rec.segs[0], tstest.VideoPID)
	first := firstPacketOf(rec.segs[1], tstest.VideoPID)
	if (last[3]+1)&0x0f != first[3]&0x0f {
		t.Errorf("video continuity counter %d then %d across the cut", last[3]&0x0f, first[3]&0x0f)
	}
}

func lastPacketOf(seg []byte, pid uint16) []byte {
	var out []byte
	for off := 0; off+188 <= len(seg); off += 188 {
		if p := seg[off : off+188]; uint16(p[1]&0x1f)<<8|uint16(p[2]) == pid {
			out = p
		}
	}
	return out
}

func firstPacketOf(seg []byte, pid uint16) []byte {
	for off := 0; off+188 <= len(seg); off += 188 {
		if p := seg[off : off+188]; uint16(p[1]&0x1f)<<8|uint16(p[2]) == pid {
			return p
		}
	}
	return nil
}

// Nothing goes out before the first keyframe, and a stream that starts mid
// GOP waits for the next one.
func TestTSSegmenterWaitsForAKeyframe(t *testing.T) {
	var g tstest.Gen
	g.Frame = 10 // mid GOP: the next keyframe is frame 50
	rec := &recSink{}
	s := NewTSSegmenter(rec, 2*time.Second, nil)
	if err := s.Segment(engine.SegmentInfo{}, g.Seconds(6)); err != nil {
		t.Fatal(err)
	}
	// frames 10..159: keyframes at 50, 100, 150; cuts close [50,100) and [100,150)
	if len(rec.segs) != 2 {
		t.Fatalf("published %d segments, want 2", len(rec.segs))
	}
	p, _ := firstVideoStart(rec.segs[0])
	if pts, _ := pesPTS(p); pts != g.PTS(50) {
		t.Fatalf("first segment starts at PTS %d, want frame 50 (%d)", pts, g.PTS(50))
	}
}

// A reconnect closes the open segment with the time it has and marks the next
// one as a discontinuity; so does a jump in the timestamps.
func TestTSSegmenterMarksGaps(t *testing.T) {
	var g tstest.Gen
	rec := &recSink{}
	s := NewTSSegmenter(rec, 4*time.Second, nil)
	if err := s.Segment(engine.SegmentInfo{}, g.Seconds(3)); err != nil { // 3 s open, no cut yet
		t.Fatal(err)
	}
	// The pipe reconnects: the source starts its clock over.
	g2 := tstest.Gen{Base: 500 * tstest.Ticks}
	if err := s.Segment(engine.SegmentInfo{Discontinuity: true}, g2.Seconds(9)); err != nil {
		t.Fatal(err)
	}
	if len(rec.segs) < 2 {
		t.Fatalf("published %d segments, want the partial one and at least one after", len(rec.segs))
	}
	if d := rec.infos[0].Duration; d < 2.9 || d > 3 {
		t.Errorf("the segment cut at the seam lasts %v, want about 3 s", d)
	}
	if rec.infos[0].Discontinuity || !rec.infos[1].Discontinuity {
		t.Errorf("discontinuity flags %v %v, want the segment after the seam marked", rec.infos[0].Discontinuity, rec.infos[1].Discontinuity)
	}
	// A PTS jump inside one connection is treated the same.
	g3 := tstest.Gen{Base: 9000 * tstest.Ticks}
	n := len(rec.segs)
	if err := s.Segment(engine.SegmentInfo{}, g3.Seconds(5)); err != nil {
		t.Fatal(err)
	}
	// The segment open at the jump goes out as it was, then the first
	// segment on the new timeline carries the flag.
	if len(rec.segs) < n+2 || rec.infos[n].Discontinuity || !rec.infos[n+1].Discontinuity {
		t.Errorf("after a timestamp jump: %d segments (had %d), flags %v", len(rec.segs), n, rec.infos[n:])
	}
}

// A stream with B-frames hands its frames over in decode order, so the PTS
// steps back on every B-frame. That is not a jump in time: nothing is cut
// there, every frame is kept, and with a 10 s GOP the segments are 10 s.
func TestTSSegmenterKeepsBFrames(t *testing.T) {
	g := tstest.Gen{BFrames: true, GOP: 250} // 10 s GOP at 25 fps
	rec := &recSink{}
	s := NewTSSegmenter(rec, 6*time.Second, nil)
	stream := g.Seconds(41)
	for off := 0; off < len(stream); {
		n := min(len(stream)-off, 188*5)
		if err := s.Segment(engine.SegmentInfo{}, stream[off:off+n]); err != nil {
			t.Fatal(err)
		}
		off += n
	}
	// keyframes at 1, 11, 21, 31 and 41 s: four closed segments of 10 s
	if len(rec.segs) != 4 {
		t.Fatalf("published %d segments, want 4", len(rec.segs))
	}
	frames := 0
	for i, seg := range rec.segs {
		if d := rec.infos[i].Duration; d != 10 {
			t.Errorf("segment %d: %v s, want 10 (one GOP)", i, d)
		}
		if rec.infos[i].Discontinuity {
			t.Errorf("segment %d: marked as a discontinuity; B-frame reordering is not a gap", i)
		}
		if p, _ := firstVideoStart(seg); p == nil || !tstest.Keyframe(p) {
			t.Errorf("segment %d does not start on a keyframe", i)
		}
		for off := 0; off+188 <= len(seg); off += 188 {
			if p := seg[off : off+188]; uint16(p[1]&0x1f)<<8|uint16(p[2]) == tstest.VideoPID && p[1]&0x40 != 0 {
				frames++
			}
		}
	}
	if frames != 4*250 {
		t.Errorf("%d video frames in four 10 s segments, want %d: frames were dropped", frames, 4*250)
	}
}

// A keyframe with no random access flag and nothing decisive in its first
// packet is still found: the judgement waits for the slice.
func TestTSSegmenterFindsKeyframeWithoutFlag(t *testing.T) {
	g := tstest.Gen{NoRAI: true, SEI: 400}
	rec := &recSink{}
	s := NewTSSegmenter(rec, 2*time.Second, nil)
	if err := s.Segment(engine.SegmentInfo{}, g.Seconds(7)); err != nil {
		t.Fatal(err)
	}
	// keyframes at 1, 3, 5, 7 s: three closed segments
	if len(rec.segs) != 3 {
		t.Fatalf("published %d segments, want 3", len(rec.segs))
	}
	// The IDR sits past the first packet here, so check by time: keyframes
	// are the frames at 1, 3, 5 s.
	for i, seg := range rec.segs {
		p, _ := firstVideoStart(seg)
		if pts, ok := pesPTS(p); p == nil || !ok || (pts-tstest.Ticks)%(2*tstest.Ticks) != 0 {
			t.Errorf("segment %d does not start on a keyframe (PTS %d)", i, pts)
		}
	}
}

// What waits for a verdict on a video frame is bounded. A frame that ends
// with no verdict is settled where the next one starts, and when the video
// stops in the middle of one, the audio that goes on does not pile up behind
// it.
func TestTSSegmenterBoundsUnsettledFrames(t *testing.T) {
	// Every frame opens with SEI, so its first packet alone settles nothing.
	g := tstest.Gen{SEI: 400, NoRAI: true}
	s := NewTSSegmenter(&recSink{}, 0, nil)
	feed := func(b []byte) {
		t.Helper()
		if err := s.Segment(engine.SegmentInfo{}, b); err != nil {
			t.Fatal(err)
		}
	}
	// cut returns a frame's packets with the video cut off after n packets.
	cut := func(frame []byte, n int) []byte {
		var out []byte
		for off := 0; off+188 <= len(frame); off += 188 {
			p := frame[off : off+188]
			if pid := uint16(p[1]&0x1f)<<8 | uint16(p[2]); pid == tstest.VideoPID {
				if n == 0 {
					continue
				}
				n--
			}
			out = append(out, p...)
		}
		return out
	}
	feed(g.Seconds(2))

	// Frames one packet long: none of them is ever settled by its bytes.
	feed(cut(g.NextFrame(), 1))
	if len(s.pending) == 0 {
		t.Fatal("the first packet settled the frame; this test needs one that does not")
	}
	for range 5000 {
		feed(cut(g.NextFrame(), 1))
	}
	if n := len(s.pending) / 188; n > 8 {
		t.Errorf("%d packets wait behind frames that have ended, want one frame's worth", n)
	}

	// The video stops; the audio goes on.
	for range 3 * tsPendingMax / 188 {
		feed(cut(g.NextFrame(), 0))
	}
	if len(s.pending) > tsPendingMax {
		t.Errorf("%d KiB wait for a video frame that stopped, want at most %d", len(s.pending)>>10, tsPendingMax>>10)
	}
}
