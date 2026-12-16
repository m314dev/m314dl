package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func fakeWebP() []byte {
	return []byte("RIFF@\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x10\x00\x00\x00\x00\x00\x00\x00\x00\x00ALPH\x02\x00\x00\x00\x00\x00VP8 \x18\x00\x00\x000\x01\x00\x9d\x01*\x01\x00\x01\x00\x01@&%\xa4\x00\x03p\x00\xfe\xfd6h\x00")
}

func tsPackets(n int, fill byte) []byte {
	b := bytes.Repeat([]byte{fill}, 188*n)
	for i := 0; i < n; i++ {
		b[i*188] = 0x47
	}
	return b
}

func TestCleanFakeWebP(t *testing.T) {
	dir := t.TempDir()
	// one object built from segments that each start with the fake WebP, one
	// of them twice, and a join that straddles dropWebP's 1 MiB read
	first := tsPackets(5577, 1) // 1048476 bytes: the next header starts 28 bytes before 1 MiB
	parts := [][]byte{first, tsPackets(3, 2), tsPackets(4000, 3), tsPackets(2, 4)}
	var raw, want []byte
	for i, p := range parts {
		raw = append(raw, fakeWebP()...)
		if i == 2 {
			raw = append(raw, fakeWebP()...)
		}
		raw = append(raw, p...)
		want = append(want, p...)
	}
	in := filepath.Join(dir, "video-v1.ts")
	if err := os.WriteFile(in, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	clean, err := CleanFakeWebP(in)
	if err != nil || clean != filepath.Join(dir, "video-v1.clean.ts") {
		t.Fatalf("clean = %q, %v", clean, err)
	}
	got, _ := os.ReadFile(clean)
	if !bytes.Equal(got, want) {
		t.Fatalf("cleaned %d bytes, want %d", len(got), len(want))
	}
	if b, _ := os.ReadFile(in); !bytes.Equal(b, raw) {
		t.Fatal("the raw file changed")
	}

	// TS payload that spells RIFF....WEBP but is not followed by a sync byte stays
	odd := append(tsPackets(2, 5), fakeWebP()...)
	odd = append(odd, 0x00, 0x47)
	var w bytes.Buffer
	if err := dropWebP(bytes.NewReader(odd), &w); err != nil || !bytes.Equal(w.Bytes(), odd) {
		t.Fatalf("a WebP not followed by TS was dropped (%d of %d bytes kept)", w.Len(), len(odd))
	}

	// a file that does not start with a WebP is left alone, with no copy made
	plain := filepath.Join(dir, "plain.ts")
	os.WriteFile(plain, tsPackets(3, 6), 0o644)
	if clean, err := CleanFakeWebP(plain); err != nil || clean != "" {
		t.Fatalf("plain TS: clean = %q, %v", clean, err)
	}
}
