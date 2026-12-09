package tstest

import "testing"

func TestShape(t *testing.T) {
	var g Gen
	b := g.Seconds(3)
	if len(b)%PacketSize != 0 {
		t.Fatalf("not packet aligned: %d", len(b))
	}
	keys, pusis := 0, 0
	for off := 0; off < len(b); off += PacketSize {
		p := b[off : off+PacketSize]
		if p[0] != 0x47 {
			t.Fatalf("packet %d: no sync", off/PacketSize)
		}
		if afc := p[3] >> 4 & 3; afc == 3 && 5+int(p[4]) > PacketSize {
			t.Fatalf("packet %d: adaptation field too long", off/PacketSize)
		}
		if Keyframe(p) {
			keys++
		}
		if p[1]&0x40 != 0 && (uint16(p[1]&0x1f)<<8|uint16(p[2])) == VideoPID {
			pusis++
		}
	}
	if keys != 2 || pusis != 75 {
		t.Fatalf("3 s: %d keyframes, %d video PES starts; want 2 and 75", keys, pusis)
	}
}
