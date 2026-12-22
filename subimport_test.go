package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestImportedSubs(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "a.srt")
	os.WriteFile(good, []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), 0o644)
	empty := filepath.Join(dir, "empty.srt")
	os.WriteFile(empty, nil, 0o644)
	warned := 0
	ins := importedSubs([]string{good + ":lang=ar", empty + ":lang=fr", filepath.Join(dir, "missing.srt"), good},
		func(string, ...any) { warned++ })
	if len(ins) != 2 || warned != 2 {
		t.Fatalf("got %d inputs and %d warnings, want 2 and 2", len(ins), warned)
	}
	if ins[0].Path != good || ins[0].Language != "ar" || ins[1].Path != good || ins[1].Language != "" {
		t.Fatalf("unexpected inputs: %+v", ins)
	}
}
