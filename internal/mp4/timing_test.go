package mp4

import "testing"

func TestFragmentDecodeTimeAndInitTimescale(t *testing.T) {
	v1 := mkBox("moof", mkBox("traf", concat(mkFullBox("tfhd", 0, 0, u32(1)),
		mkFullBox("tfdt", 1, 0, concat(u32(0), u32(3_345_126_862))))))
	if got, ok := FragmentDecodeTime(v1); !ok || got != 3_345_126_862 {
		t.Fatalf("v1 tfdt = %d %v", got, ok)
	}
	v0 := mkBox("moof", mkBox("traf", mkFullBox("tfdt", 0, 0, u32(90_000))))
	if got, ok := FragmentDecodeTime(v0); !ok || got != 90_000 {
		t.Fatalf("v0 tfdt = %d %v", got, ok)
	}
	if _, ok := FragmentDecodeTime(mkBox("moof", mkBox("traf", nil))); ok {
		t.Fatal("a fragment with no tfdt reported one")
	}
	mdhd0 := mkFullBox("mdhd", 0, 0, concat(u32(0), u32(0), u32(48_000), u32(0)))
	init := mkBox("moov", mkBox("trak", mkBox("mdia", mdhd0)))
	if ts, ok := InitTimescale(init); !ok || ts != 48_000 {
		t.Fatalf("v0 timescale = %d %v", ts, ok)
	}
	mdhd1 := mkFullBox("mdhd", 1, 0, concat(make([]byte, 16), u32(90_000), make([]byte, 8)))
	if ts, ok := InitTimescale(mkBox("moov", mkBox("trak", mkBox("mdia", mdhd1)))); !ok || ts != 90_000 {
		t.Fatalf("v1 timescale = %d %v", ts, ok)
	}
}
