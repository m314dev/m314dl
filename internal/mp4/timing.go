package mp4

import "encoding/binary"

// FragmentDecodeTime returns the baseMediaDecodeTime of the first track
// fragment in frag (moof/traf/tfdt), in the track's timescale. ok is false when
// the fragment carries no tfdt.
func FragmentDecodeTime(frag []byte) (t uint64, ok bool) {
	tfdt, found := find(frag, "moof", "traf", "tfdt")
	if !found || len(tfdt.payload) < 8 {
		return 0, false
	}
	p := tfdt.payload
	if p[0] == 1 { // version 1: 64-bit
		if len(p) < 12 {
			return 0, false
		}
		return binary.BigEndian.Uint64(p[4:12]), true
	}
	return uint64(binary.BigEndian.Uint32(p[4:8])), true
}

// InitTimescale returns the media timescale of the first track in an init
// segment (moov/trak/mdia/mdhd). ok is false when there is none.
func InitTimescale(init []byte) (ts uint32, ok bool) {
	mdhd, found := find(init, "moov", "trak", "mdia", "mdhd")
	if !found || len(mdhd.payload) < 4 {
		return 0, false
	}
	p := mdhd.payload
	off := 12 // version 0: creation(4) modification(4) after version+flags
	if p[0] == 1 {
		off = 20 // version 1: creation(8) modification(8)
	}
	if len(p) < off+4 {
		return 0, false
	}
	ts = binary.BigEndian.Uint32(p[off : off+4])
	return ts, ts > 0
}
