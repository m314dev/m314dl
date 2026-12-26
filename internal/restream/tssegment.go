package restream

import (
	"time"

	"github.com/m314dev/m314dl/internal/engine"
)

// TSSegmenter cuts a raw live transport stream into HLS segments. A raw TS
// source has no segments of its own: the pipe hands over a few KB at a time,
// wherever the socket read ended. The segmenter buffers that and cuts at
// video keyframes, about TSSegmentTarget apart by PTS, so each segment decodes
// on its own. Every segment starts with a copy of the latest PAT and PMT, as a
// player needs them before the first picture, and the continuity counters are
// renumbered across the whole run so a reconnect seam inside a segment does
// not read as lost packets.
//
// Nothing is published before the first keyframe. A gap in the stream, from
// the pipe reconnecting or the timestamps jumping, closes the open segment
// with the time it has and marks the next one as a discontinuity.
type TSSegmenter struct {
	out    engine.Sink
	target int64 // 90 kHz ticks between cuts
	logv   func(string, ...any)

	pat, pmt []byte // the latest tables, copied in front of every segment
	pmtPID   uint16
	video    uint16 // the video PID; 0 until the PMT says
	vtype    byte   // its PMT stream type

	cc       ccRewriter
	buf      []byte
	startPTS int64 // PTS of the open segment's first frame; -1 when none is open
	lastDTS  int64 // newest video decode time seen (its PTS when the PES has no DTS)
	lastPTS  int64 // newest video PTS seen
	disc     bool  // the next segment follows a gap
	dropped  int64 // bytes thrown away waiting for a keyframe since the last cut

	// A video PES is judged as it comes in: its first packets are held in
	// pending until a slice or a parameter set says whether it starts a
	// keyframe. Only then is it known whether the cut falls before it.
	pending  []byte
	pendPTS  int64
	pendRAI  bool
	pendSeen int // video packets of the pending PES looked at so far
}

// TSSegmentTarget is how long a segment cut from a raw TS source aims to be.
// The cut lands on the first keyframe at or past it, so with a 2 s GOP the
// segments come out at exactly this length, with a 10 s GOP at 10 s.
const TSSegmentTarget = 6 * time.Second

// tsSegmentMaxBytes bounds a segment while the stream shows no keyframe at
// all, so a source that never flags one cannot grow the buffer without limit.
// ponytail: 48 MiB is about 30 s of a 12 Mbps stream; a time cap by PTS would
// be fairer if that ever matters.
const tsSegmentMaxBytes = 48 << 20

// tsJudgePackets is how many packets of a video PES are read before a frame
// with no slice and no parameter set in them counts as not a keyframe. An
// encoder puts the SPS and PPS, or the slice itself, within the first few
// hundred bytes; a long SEI in front of them is the one thing this misses.
const tsJudgePackets = 8

// tsPendingMax is the most that is held while a video PES waits to be judged.
// The few packets that settle a frame arrive within a few KB of each other,
// so a megabyte with no verdict means the video has stopped.
const tsPendingMax = 1 << 20

// tsBackStep is how far the decode time may step back before it counts as a
// new timeline. Frames of one GOP never go back; a jump past this is a
// restart of the source's clock.
const tsBackStep = ptsHz // one second

func NewTSSegmenter(out engine.Sink, target time.Duration, logv func(string, ...any)) *TSSegmenter {
	if logv == nil {
		logv = func(string, ...any) {}
	}
	if target <= 0 {
		target = TSSegmentTarget
	}
	return &TSSegmenter{out: out, target: int64(target / time.Second * ptsHz), logv: logv,
		cc: ccRewriter{next: map[uint16]byte{}}, startPTS: -1}
}

const (
	ptsHz   = 90000
	ptsWrap = int64(1) << 33
)

// Init is never called for a TS stream.
func (s *TSSegmenter) Init([]byte) error { return nil }

// Segment takes the pipe's next run of whole packets.
func (s *TSSegmenter) Segment(info engine.SegmentInfo, data []byte) error {
	if info.Discontinuity {
		if err := s.seam("the source reconnected"); err != nil {
			return err
		}
	}
	for off := 0; off+tsPacketSize <= len(data); off += tsPacketSize {
		p := data[off : off+tsPacketSize]
		if p[0] != 0x47 {
			break // the pipe hands over whole packets; past a bad sync nothing is trusted
		}
		pid := uint16(p[1]&0x1f)<<8 | uint16(p[2])
		start := p[1]&0x40 != 0
		switch {
		case pid == 0 && start:
			if pmt, ok := patPMTPID(p); ok {
				s.pat, s.pmtPID = append(s.pat[:0], p...), pmt
			}
		case pid == s.pmtPID && s.pmtPID != 0 && start:
			if v, vt, ok := pmtVideo(p); ok {
				s.pmt, s.video, s.vtype = append(s.pmt[:0], p...), v, vt
			}
		case pid == s.video && s.video != 0 && start:
			pts, dts, ok := pesTimes(p)
			if !ok {
				break
			}
			if err := s.judge(true); err != nil { // the PES before this one ends here
				return err
			}
			if s.startPTS >= 0 || len(s.pending) > 0 {
				// Time ran backwards, or jumped far ahead: a new timeline.
				if d := ptsDiff(dts, s.lastDTS); d < -tsBackStep || d > 10*ptsHz {
					if err := s.seam("the timestamps jumped"); err != nil {
						return err
					}
				}
			}
			s.lastDTS, s.lastPTS = dts, pts
			s.pendPTS, s.pendRAI, s.pendSeen = pts, hasRAI(p), 0
		}
		if len(s.pending) > 0 || (pid == s.video && start) {
			// Inside a video PES whose kind is not settled yet.
			s.pending = append(s.pending, p...)
			if pid == s.video {
				s.pendSeen++
			}
			// The other streams' packets wait here too. If the video stops
			// before its frame is settled they would pile up for as long as
			// the audio goes on, so the size settles it as well.
			if pid == s.video || len(s.pending) >= tsPendingMax {
				if err := s.judge(s.pendSeen >= tsJudgePackets || len(s.pending) >= tsPendingMax); err != nil {
					return err
				}
			}
			continue
		}
		if err := s.take(p); err != nil {
			return err
		}
	}
	return nil
}

// judge settles the pending video PES once its bytes say whether it starts a
// keyframe, or at the latest when force is set or the PES ended, then moves
// it into the open segment, cutting first when it is a keyframe past the
// target.
func (s *TSSegmenter) judge(force bool) error {
	if len(s.pending) == 0 {
		return nil
	}
	key, known := s.pendRAI, s.pendRAI
	if !known {
		key, known = keyframeInPES(s.pending, s.video, s.vtype)
	}
	if !known && !force {
		return nil
	}
	pend := s.pending
	s.pending = nil
	if key {
		if s.startPTS >= 0 && ptsDiff(s.pendPTS, s.startPTS) >= s.target {
			if err := s.emit(s.pendPTS); err != nil {
				return err
			}
		}
		if s.startPTS < 0 {
			s.open(s.pendPTS)
		}
	}
	for off := 0; off+tsPacketSize <= len(pend); off += tsPacketSize {
		if err := s.take(pend[off : off+tsPacketSize]); err != nil {
			return err
		}
	}
	return nil
}

// take appends one settled packet to the open segment, or drops it while no
// segment is open.
func (s *TSSegmenter) take(p []byte) error {
	if s.startPTS < 0 {
		s.dropped += tsPacketSize
		return nil
	}
	s.buf = append(s.buf, p...)
	if len(s.buf) >= tsSegmentMaxBytes {
		s.logv("live ts: no keyframe in %d MiB; cutting the segment anyway", len(s.buf)>>20)
		if err := s.emit(s.lastPTS); err != nil {
			return err
		}
		s.open(s.lastPTS)
	}
	return nil
}

// open starts a segment at pts with the latest tables in front.
func (s *TSSegmenter) open(pts int64) {
	s.buf = append(s.buf[:0], s.pat...)
	s.buf = append(s.buf, s.pmt...)
	s.startPTS = pts
	if s.dropped > 0 {
		s.logv("live ts: dropped %d KiB before the first keyframe", s.dropped>>10)
		s.dropped = 0
	}
}

// emit publishes the open segment, which ends where the frame at endPTS
// begins, and leaves no segment open.
func (s *TSSegmenter) emit(endPTS int64) error {
	seg := append([]byte(nil), s.buf...)
	s.cc.rewrite(seg)
	dur := float64(ptsDiff(endPTS, s.startPTS)) / ptsHz
	s.buf, s.startPTS = s.buf[:0], -1
	disc := s.disc
	s.disc = false
	return s.out.Segment(engine.SegmentInfo{Duration: dur, Discontinuity: disc}, seg)
}

// seam closes the open segment at the gap. What it has is whole up to the
// last frame seen, so it goes out with that length; a segment with no second
// frame yet is dropped, and so is a PES still being judged. The next segment
// waits for a keyframe and is marked as a discontinuity.
func (s *TSSegmenter) seam(why string) error {
	s.logv("live ts: %s; the next segment starts a new timeline", why)
	s.pending = nil
	var err error
	switch {
	case s.startPTS < 0:
	case ptsDiff(s.lastPTS, s.startPTS) <= 0:
		s.buf, s.startPTS = s.buf[:0], -1
	default:
		err = s.emit(s.lastPTS)
	}
	s.disc = true
	return err
}

// ptsDiff is a - b on the 33-bit PTS clock: small negative values when b is
// ahead, and a wrap at 2^33 handled as the stream intends.
func ptsDiff(a, b int64) int64 {
	d := (a - b) & (ptsWrap - 1)
	if d >= ptsWrap/2 {
		d -= ptsWrap
	}
	return d
}

// ─── packet parsing ──────────────────────────────────────────────────────────

// payloadStart returns where a packet's payload begins, or 188 when it has
// none.
func payloadStart(p []byte) int {
	switch (p[3] >> 4) & 3 {
	case 1:
		return 4
	case 3:
		if off := 5 + int(p[4]); off <= tsPacketSize {
			return off
		}
	}
	return tsPacketSize
}

// patPMTPID reads the first program's PMT PID from a PAT packet.
func patPMTPID(p []byte) (uint16, bool) {
	sec, ok := section(p, 0x00)
	if !ok || len(sec) < 12 {
		return 0, false
	}
	for i := 8; i+4 <= len(sec)-4; i += 4 {
		if prog := uint16(sec[i])<<8 | uint16(sec[i+1]); prog != 0 {
			return uint16(sec[i+2]&0x1f)<<8 | uint16(sec[i+3]), true
		}
	}
	return 0, false
}

// pmtVideo reads the first video elementary stream's PID and stream type from
// a PMT packet.
func pmtVideo(p []byte) (pid uint16, stype byte, ok bool) {
	sec, ok := section(p, 0x02)
	if !ok || len(sec) < 12 {
		return 0, 0, false
	}
	pos := 12 + (int(sec[10]&0x0f)<<8 | int(sec[11]))
	for pos+5 <= len(sec)-4 {
		stype, epid := sec[pos], uint16(sec[pos+1]&0x1f)<<8|uint16(sec[pos+2])
		esLen := int(sec[pos+3]&0x0f)<<8 | int(sec[pos+4])
		switch stype {
		case 0x01, 0x02, 0x10, 0x1b, 0x24: // MPEG-1/2 video, MPEG-4 part 2, H.264, HEVC
			return epid, stype, true
		}
		pos += 5 + esLen
	}
	return 0, 0, false
}

// section returns the PSI section a packet starts, when its table id is want.
// The section is cut to its declared length, CRC included.
func section(p []byte, want byte) ([]byte, bool) {
	off := payloadStart(p)
	if off >= tsPacketSize {
		return nil, false
	}
	pl := p[off:]
	start := 1 + int(pl[0])
	if start+3 > len(pl) || pl[start] != want {
		return nil, false
	}
	sec := pl[start:]
	n := 3 + (int(sec[1]&0x0f)<<8 | int(sec[2]))
	if n > len(sec) {
		return nil, false
	}
	return sec[:n], true
}

// pesTimes reads the PTS, and the DTS when the PES carries one (else the
// PTS again), from the PES header a packet starts.
func pesTimes(p []byte) (pts, dts int64, ok bool) {
	off := payloadStart(p)
	if off+14 > tsPacketSize {
		return 0, 0, false
	}
	h := p[off:]
	if h[0] != 0 || h[1] != 0 || h[2] != 1 || h[6]&0xc0 != 0x80 || h[7]&0x80 == 0 {
		return 0, 0, false
	}
	pts = stamp(h[9:14])
	dts = pts
	if h[7]&0x40 != 0 && off+19 <= tsPacketSize {
		dts = stamp(h[14:19])
	}
	return pts, dts, true
}

// pesPTS reads the PTS from the PES header a packet starts.
func pesPTS(p []byte) (int64, bool) {
	pts, _, ok := pesTimes(p)
	return pts, ok
}

// stamp decodes a 33-bit timestamp from its five marker-laced bytes.
func stamp(b []byte) int64 {
	return int64(b[0]>>1&0x07)<<30 | int64(b[1])<<22 | int64(b[2]>>1&0x7f)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

// hasRAI reports whether a packet's adaptation field flags a random access
// point.
func hasRAI(p []byte) bool {
	return (p[3]>>4)&3 == 3 && p[4] > 0 && p[5]&0x40 != 0
}

// keyframeInPES looks at the video payload of the packets held for one PES,
// the first one's header skipped, and says whether the frame is a keyframe
// once a NAL unit or picture header decides it: known is false while only
// delimiters, SEI or filler have been seen.
func keyframeInPES(pend []byte, video uint16, stype byte) (key, known bool) {
	var es []byte
	first := true
	for off := 0; off+tsPacketSize <= len(pend); off += tsPacketSize {
		p := pend[off : off+tsPacketSize]
		if uint16(p[1]&0x1f)<<8|uint16(p[2]) != video {
			continue
		}
		start := payloadStart(p)
		if first {
			first = false
			if start+9 > tsPacketSize {
				continue
			}
			start += 9 + int(p[start+8]) // past the PES header
			if start > tsPacketSize {
				continue
			}
		}
		es = append(es, p[start:]...)
	}
	for i := 0; i+4 <= len(es); i++ {
		if es[i] != 0 || es[i+1] != 0 || es[i+2] != 1 {
			continue
		}
		b := es[i+3]
		switch stype {
		case 0x1b: // H.264
			switch t := b & 0x1f; {
			case t == 5 || t == 7 || t == 8: // IDR slice, SPS, PPS
				return true, true
			case t >= 1 && t <= 4: // any other slice
				return false, true
			}
		case 0x24: // HEVC
			switch t := (b >> 1) & 0x3f; {
			case (t >= 16 && t <= 21) || (t >= 32 && t <= 34): // IRAP, VPS, SPS, PPS
				return true, true
			case t <= 9: // other slices
				return false, true
			}
		case 0x01, 0x02, 0x10: // MPEG video: sequence header, or a picture header
			if b == 0xb3 {
				return true, true
			}
			if b == 0x00 && i+5 < len(es) {
				return (es[i+5]>>3)&7 == 1, true
			}
		}
	}
	return false, false
}
