package engine

import (
	"bufio"
	"io"
	"os"
	"time"
)

// TimeGaps scans a transport stream file and reports the forward jumps in its
// video timestamps that are longer than min: how many there are and how much
// time they skip in total. A jump means the source left part of the programme
// out, which no later step can put back. A file that is not a transport
// stream reports nothing.
// ponytail: transport streams only. fMP4 needs tfdt plus the trun durations;
// add it when a source with holes in fMP4 turns up.
func TimeGaps(path string, min time.Duration) (n int, total time.Duration, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	const pkt = 188
	limit := int64(min / time.Second * 90000)
	video, last := -1, int64(-1)
	for {
		// Resync: junk between packets (a disguise header, a bad join) must
		// not end the scan.
		p, perr := r.Peek(2*pkt + 1)
		if perr != nil {
			if perr == io.EOF {
				return n, total, nil
			}
			return n, total, perr
		}
		if p[0] != 0x47 || p[pkt] != 0x47 || p[2*pkt] != 0x47 {
			r.Discard(1)
			continue
		}
		p = p[:pkt]
		pid := int(p[1]&0x1f)<<8 | int(p[2])
		if dts, ok := videoDTS(p); ok && (video < 0 || pid == video) {
			video = pid
			// 33-bit clock: a small positive difference after the mask is a
			// forward step, a huge one is a step back (a wrap or a reset).
			if d := (dts - last) & (1<<33 - 1); last >= 0 && d > limit && d < 1<<32 {
				n++
				total += time.Duration(d) * time.Second / 90000
			}
			last = dts
		}
		r.Discard(pkt)
	}
}

// videoDTS reads the decode time (or the PTS when there is none) from a
// packet that starts a video PES.
func videoDTS(p []byte) (int64, bool) {
	if p[1]&0x40 == 0 || p[3]&0x10 == 0 {
		return 0, false
	}
	off := 4
	if p[3]&0x20 != 0 {
		off += 1 + int(p[4])
	}
	if off+19 > len(p) {
		return 0, false
	}
	h := p[off:]
	if h[0] != 0 || h[1] != 0 || h[2] != 1 || h[3]&0xf0 != 0xe0 || h[7]&0x80 == 0 {
		return 0, false
	}
	stamp := func(b []byte) int64 {
		return int64(b[0]>>1&0x07)<<30 | int64(b[1])<<22 | int64(b[2]>>1&0x7f)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
	}
	if h[7]&0x40 != 0 {
		return stamp(h[14:19]), true
	}
	return stamp(h[9:14]), true
}
