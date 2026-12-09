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
	lastPTS  int64 // newest video PTS seen
	disc     bool  // the next segment follows a gap
	dropped  int64 // bytes thrown away waiting for a keyframe since the last cut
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
			pts, ok := pesPTS(p)
			if !ok {
				break
			}
			if s.startPTS >= 0 {
				// Time ran backwards, or jumped far ahead: a new timeline.
				if d := ptsDiff(pts, s.lastPTS); d < 0 || d > 10*ptsHz {
					if err := s.seam("the timestamps jumped"); err != nil {
						return err
					}
				}
			}
			s.lastPTS = pts
			if isKeyframe(p, s.vtype) {
				if s.startPTS >= 0 && ptsDiff(pts, s.startPTS) >= s.target {
					if err := s.emit(pts); err != nil {
						return err
					}
				}
				if s.startPTS < 0 {
					s.open(pts)
				}
			}
		}
		if s.startPTS < 0 {
			s.dropped += tsPacketSize
			continue
		}
		s.buf = append(s.buf, p...)
		if len(s.buf) >= tsSegmentMaxBytes {
			s.logv("live ts: no keyframe in %d MiB; cutting the segment anyway", len(s.buf)>>20)
			if err := s.emit(s.lastPTS); err != nil {
				return err
			}
			s.open(s.lastPTS)
		}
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
// frame yet is dropped. The next segment waits for a keyframe and is marked
// as a discontinuity.
func (s *TSSegmenter) seam(why string) error {
	s.logv("live ts: %s; the next segment starts a new timeline", why)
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

// pesPTS reads the PTS from the PES header a packet starts.
func pesPTS(p []byte) (int64, bool) {
	off := payloadStart(p)
	if off+14 > tsPacketSize {
		return 0, false
	}
	h := p[off:]
	if h[0] != 0 || h[1] != 0 || h[2] != 1 || h[6]&0xc0 != 0x80 || h[7]&0x80 == 0 {
		return 0, false
	}
	pts := int64(h[9]>>1&0x07)<<30 | int64(h[10])<<22 | int64(h[11]>>1&0x7f)<<15 | int64(h[12])<<7 | int64(h[13]>>1)
	return pts, true
}

// isKeyframe reports whether the PES a packet starts is a random access
// point: the adaptation field says so, or the first NAL units in it are the
// codec's parameter sets or an intra picture.
func isKeyframe(p []byte, stype byte) bool {
	if (p[3]>>4)&3 == 3 && p[4] > 0 && p[5]&0x40 != 0 {
		return true // random_access_indicator
	}
	off := payloadStart(p)
	if off+9 > tsPacketSize {
		return false
	}
	es := p[off+9+int(p[off+8]):]
	for i := 0; i+4 <= len(es); i++ {
		if es[i] != 0 || es[i+1] != 0 || es[i+2] != 1 {
			continue
		}
		b := es[i+3]
		switch stype {
		case 0x1b: // H.264: IDR slice, SPS, PPS
			switch b & 0x1f {
			case 5, 7, 8:
				return true
			}
		case 0x24: // HEVC: IRAP pictures, VPS, SPS, PPS
			if t := (b >> 1) & 0x3f; (t >= 16 && t <= 21) || (t >= 32 && t <= 34) {
				return true
			}
		case 0x01, 0x02: // MPEG video: sequence header, or an I picture
			if b == 0xb3 {
				return true
			}
			if b == 0x00 && i+5 < len(es) && (es[i+5]>>3)&7 == 1 {
				return true
			}
		}
	}
	return false
}
