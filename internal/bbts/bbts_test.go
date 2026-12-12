package bbts

import (
	"bytes"
	"testing"
)

// A TS with no "mdcm|" SDT never becomes "ready", so Decrypt must pass every
// packet through byte for byte. This exercises the packet loop and the PSI push
// without needing a real encrypted sample.
func TestClearStreamPassesThrough(t *testing.T) {
	// 3 sync-prefixed packets: a PAT, an SDT (no mdcm), and a video packet.
	pkt := func(pid uint16, pusi bool) []byte {
		p := make([]byte, tsPkt)
		p[0] = sync
		p[1] = byte(pid >> 8)
		if pusi {
			p[1] |= 0x40
		}
		p[2] = byte(pid & 0xFF)
		p[3] = 0x10 // AFC=1 (payload only)
		for i := 4; i < tsPkt; i++ {
			p[i] = byte(i)
		}
		return p
	}
	in := bytes.Join([][]byte{
		pkt(pidPAT, true),
		pkt(pidSDT, true),
		pkt(videoPID, true),
	}, nil)

	out, err := Decrypt(in, make([]byte, 16))
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !bytes.Equal(out, in) {
		t.Fatalf("clear stream altered: in %d bytes, out %d bytes", len(in), len(out))
	}
}

func TestBadKeyLength(t *testing.T) {
	if _, err := Decrypt(nil, make([]byte, 8)); err == nil {
		t.Fatal("expected error for 8-byte key")
	}
}

// splitPipe and hexBytes do the IV extraction; check them against the exact
// "mdcm|..." shape.
func TestHexBytesAndSplit(t *testing.T) {
	parts := splitPipe("mdcm|prov|svc|Xdeadbeefdeadbeefdeadbeefdeadbeef")
	if len(parts) != 4 || parts[0] != "mdcm" {
		t.Fatalf("splitPipe: %#v", parts)
	}
	b, err := hexBytes(parts[3][1:], 16) // drop leading marker char
	if err != nil || len(b) != 16 || b[0] != 0xde {
		t.Fatalf("hexBytes: %v %x", err, b)
	}
}

// sdtSection builds one SDT section with a single service whose service
// descriptor carries name, the way the packager's streams do.
func sdtSection(name string) []byte {
	desc := []byte{0x48, 0, 0x01, 0x00} // tag, length, service type, provider length 0
	desc = append(desc, byte(len(name)))
	desc = append(desc, name...)
	desc[1] = byte(len(desc) - 2)
	entry := []byte{0x00, 0x01, 0xfc, 0x80 | byte(len(desc)>>8), byte(len(desc))}
	entry = append(entry, desc...)
	body := append([]byte{0x00, 0x01, 0xc1, 0x00, 0x00, 0x00, 0x01, 0xff}, entry...) // ts id, version, section numbers, original network id, reserved
	body = append(body, 0, 0, 0, 0)                                                  // CRC, not checked
	return append([]byte{0x42, 0xf0 | byte(len(body)>>8), byte(len(body))}, body...)
}

// The IV is found whether the service name starts with "mdcm" or with a
// version tag ahead of it, and a name with no IV in it leaves ivec alone.
func TestSDTServiceNameShapes(t *testing.T) {
	const iv = "deadbeefdeadbeefdeadbeefdeadbeef"
	for _, name := range []string{
		"mdcm|prov|svc|X" + iv,
		"a0|mdcm|s1:9:10|e1|v" + iv + "|f71c232|gv|x",
		"a0|mdcm|s1:9:10|v" + iv, // the field moved; found by its shape
	} {
		ivec := make([]byte, 16)
		if !parseSDTAndSetIV(sdtSection(name), ivec) {
			t.Fatalf("%q: no IV found", name)
		}
		if ivec[0] != 0xde || ivec[1] != 0xad || ivec[ivCopyLen-1] != []byte{0xde, 0xad, 0xbe, 0xef}[(ivCopyLen-1)%4] {
			t.Fatalf("%q: ivec = %x", name, ivec)
		}
	}
	for _, name := range []string{"a0|mdcm|s1:9:10|e1|f71c232|gv|x", "mdcm|prov|svc", "Some Channel"} {
		ivec := make([]byte, 16)
		if parseSDTAndSetIV(sdtSection(name), ivec) || ivec[0] != 0 {
			t.Fatalf("%q: an IV was taken from a name without one", name)
		}
	}
}
