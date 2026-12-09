// Package tstest makes a small synthetic MPEG-TS stream for tests: one H.264
// video elementary stream and one AAC audio stream, with a PAT and PMT, PES
// headers that carry a PTS, and a keyframe every GOP frames. Nothing in it
// decodes; it has the shape a transport stream parser looks at, which is all
// a segmenter or a pipe needs.
package tstest

import (
	"encoding/binary"
)

const (
	PacketSize = 188
	PMTPID     = 0x1000
	VideoPID   = 0x100
	AudioPID   = 0x101
	// Ticks is the 90 kHz PTS clock.
	Ticks = 90000
)

// Gen writes the stream frame by frame. Zero value: 25 fps, a keyframe every
// 50 frames (2 s), PTS starting at one second, no B-frames.
type Gen struct {
	FPS int
	GOP int
	// BFrames puts two B-frames after every P-frame, as a broadcast encoder
	// does. Frames then come in decode order, with a DTS in every PES and a
	// PTS that steps back on each B-frame.
	BFrames bool
	// NoRAI leaves the random access flag off keyframes, as some encoders
	// do, and SEI puts that many bytes of SEI in front of every frame's
	// parameter sets and slice, so the first packet alone cannot say what
	// the frame is.
	NoRAI bool
	SEI   int
	// Frame is the next frame's index in decode order; the timestamps
	// follow from it.
	Frame int
	// Base is the PTS of frame 0.
	Base int64
	cc   map[uint16]byte
}

func (g *Gen) fps() int { return nz(g.FPS, 25) }
func (g *Gen) gop() int { return nz(g.GOP, 50) }
func nz(v, d int) int {
	if v == 0 {
		return d
	}
	return v
}

// PTS returns the presentation time of frame n (decode order) in 90 kHz
// ticks. With B-frames, decode order I P B B P B B ... shows as I B B P B B
// P: the P-frame is displayed after the two B-frames decoded after it.
func (g *Gen) PTS(n int) int64 {
	return g.tick(g.display(n))
}

// DTS returns the decode time of frame n: one frame before its slot, so a
// B-frame's PTS is never before its DTS.
func (g *Gen) DTS(n int) int64 {
	if !g.BFrames {
		return g.PTS(n)
	}
	return g.tick(n) - Ticks/int64(g.fps())
}

func (g *Gen) tick(slot int) int64 {
	base := g.Base
	if base == 0 {
		base = Ticks
	}
	return base + int64(slot)*Ticks/int64(g.fps())
}

// display maps a decode index to its display slot.
func (g *Gen) display(n int) int {
	if !g.BFrames || g.IsKey(n) {
		return n
	}
	switch (n - 1) % 3 { // within a GOP after the keyframe: P, B, B, P, B, B ...
	case 0: // P: shown after the two B-frames that follow it
		return n + 2
	default: // B: shown before that P
		return n - 1
	}
}

// Tables returns a PAT packet followed by a PMT packet.
func (g *Gen) Tables() []byte {
	pat := []byte{0x00, 0xb0, 0x0d, 0x00, 0x01, 0xc1, 0x00, 0x00, 0x00, 0x01, 0xe0 | byte(PMTPID>>8), byte(PMTPID & 0xff)}
	pat = appendCRC(pat)
	pmt := []byte{0x02, 0xb0, 0x00, 0x00, 0x01, 0xc1, 0x00, 0x00, 0xe0 | byte(VideoPID>>8), byte(VideoPID & 0xff), 0xf0, 0x00,
		0x1b, 0xe0 | byte(VideoPID>>8), byte(VideoPID & 0xff), 0xf0, 0x00, // H.264
		0x0f, 0xe0 | byte(AudioPID>>8), byte(AudioPID & 0xff), 0xf0, 0x00} // AAC
	pmt[2] = byte(len(pmt) - 3 + 4)
	pmt = appendCRC(pmt)
	return append(g.section(0, pat), g.section(PMTPID, pmt)...)
}

// IsKey reports whether frame n is a keyframe.
func (g *Gen) IsKey(n int) bool { return n%g.gop() == 0 }

// NextFrame returns the packets of the next video frame and its audio, and
// advances. A keyframe carries SPS, PPS and an IDR slice; the rest a non-IDR
// slice. The first packet of a keyframe also sets the random access flag.
func (g *Gen) NextFrame() []byte {
	n := g.Frame
	g.Frame++
	pts, dts := g.PTS(n), g.DTS(n)
	var es []byte
	es = append(es, 0, 0, 0, 1, 0x09, 0xf0) // access unit delimiter
	if g.SEI > 0 {
		es = append(es, 0, 0, 0, 1, 0x06) // SEI
		es = append(es, filler(g.SEI, byte(n)+2)...)
	}
	key := g.IsKey(n)
	if key {
		es = append(es, 0, 0, 0, 1, 0x67, 0x42, 0xc0, 0x1e, 0xff) // SPS
		es = append(es, 0, 0, 0, 1, 0x68, 0xce, 0x38, 0x80)       // PPS
		es = append(es, 0, 0, 0, 1, 0x65)                         // IDR slice
		es = append(es, filler(1800, byte(n))...)
	} else {
		es = append(es, 0, 0, 0, 1, 0x41) // non-IDR slice
		es = append(es, filler(600, byte(n))...)
	}
	out := g.pes(VideoPID, 0xe0, pts, dts, es, key && !g.NoRAI)
	out = append(out, g.pes(AudioPID, 0xc0, pts, pts, filler(200, byte(n)+1), false)...)
	return out
}

// Seconds returns about d seconds of stream: tables every second, then frames.
func (g *Gen) Seconds(d float64) []byte {
	var out []byte
	frames := int(d * float64(g.fps()))
	for i := 0; i < frames; i++ {
		if g.Frame%g.fps() == 0 {
			out = append(out, g.Tables()...)
		}
		out = append(out, g.NextFrame()...)
	}
	return out
}

// Keyframe reports whether a TS packet starts a keyframe of this generator's
// video: a PES start on the video PID whose payload holds an IDR slice.
func Keyframe(p []byte) bool {
	if len(p) != PacketSize || p[0] != 0x47 || p[1]&0x40 == 0 {
		return false
	}
	if pid := uint16(p[1]&0x1f)<<8 | uint16(p[2]); pid != VideoPID {
		return false
	}
	for i := 4; i+4 < len(p); i++ {
		if p[i] == 0 && p[i+1] == 0 && p[i+2] == 1 && p[i+3]&0x1f == 5 {
			return true
		}
	}
	return false
}

func filler(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = 0x80 | (seed+byte(i))&0x3f // never a start code
	}
	return b
}

// pes packetizes one PES with a PTS, and a DTS too when it differs. rai sets
// the random access indicator on the first packet, as an encoder does on a
// keyframe.
func (g *Gen) pes(pid uint16, streamID byte, pts, dts int64, payload []byte, rai bool) []byte {
	hdr := []byte{0, 0, 1, streamID, 0, 0, 0x80, 0x80, 5}
	hdr = append(hdr, stamp(0x20, pts)...)
	if dts != pts {
		hdr[7], hdr[8] = 0xc0, 10
		hdr[9] |= 0x10 // '0011' prefix on the PTS when a DTS follows
		hdr = append(hdr, stamp(0x10, dts)...)
	}
	data := append(hdr, payload...)
	var out []byte
	first := true
	for len(data) > 0 {
		p := make([]byte, PacketSize)
		p[0], p[1], p[2] = 0x47, byte(pid>>8), byte(pid)
		if first {
			p[1] |= 0x40
		}
		// The adaptation field: present on the first packet when rai, and on
		// the last packet to pad the payload out to the end of the packet.
		flags := byte(0)
		if first && rai {
			flags = 0x40
		}
		af := 0 // bytes the adaptation field takes, length byte included
		if flags != 0 {
			af = 2
		}
		if room := PacketSize - 4 - af; len(data) < room {
			af = PacketSize - 4 - len(data) // pad: at least 1 (a zero-length field)
		}
		body := 4
		if af > 0 {
			p[3] = 0x30 | g.next(pid)
			p[4] = byte(af - 1)
			if af > 1 {
				p[5] = flags
				for i := 6; i < 4+af; i++ {
					p[i] = 0xff
				}
			}
			body += af
		} else {
			p[3] = 0x10 | g.next(pid)
		}
		n := copy(p[body:], data)
		data = data[n:]
		out = append(out, p...)
		first = false
	}
	return out
}

// stamp encodes a 33-bit timestamp in the five marker-laced bytes of a PES
// header, with prefix in the top nibble of the first.
func stamp(prefix byte, t int64) []byte {
	return []byte{prefix | byte((t>>29)&0x0e) | 1, byte(t >> 22), byte((t>>14)&0xfe) | 1, byte(t >> 7), byte((t<<1)&0xfe) | 1}
}

// section wraps one PSI section in a packet with a pointer field.
func (g *Gen) section(pid uint16, sec []byte) []byte {
	p := make([]byte, PacketSize)
	p[0], p[1], p[2], p[3] = 0x47, 0x40|byte(pid>>8), byte(pid), 0x10|g.next(pid)
	p[4] = 0 // pointer
	copy(p[5:], sec)
	for i := 5 + len(sec); i < PacketSize; i++ {
		p[i] = 0xff
	}
	return p
}

func (g *Gen) next(pid uint16) byte {
	if g.cc == nil {
		g.cc = map[uint16]byte{}
	}
	c := g.cc[pid]
	g.cc[pid] = (c + 1) & 0x0f
	return c
}

func appendCRC(sec []byte) []byte {
	var crc uint32 = 0xffffffff
	for _, b := range sec {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return binary.BigEndian.AppendUint32(sec, crc)
}
