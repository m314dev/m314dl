package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/m314dev/m314dl/internal/httpx"
	"github.com/m314dev/m314dl/internal/source"
)

// otherDisk makes every rename between two folders fail as it does when the
// folders sit on different filesystems.
func otherDisk(t *testing.T) {
	rename = func(src, dst string) error {
		if filepath.Dir(src) != filepath.Dir(dst) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		}
		return os.Rename(src, dst)
	}
	t.Cleanup(func() { rename = os.Rename })
}

func TestMoveFileAcrossDisks(t *testing.T) {
	otherDisk(t)
	src := filepath.Join(t.TempDir(), "a.srt")
	dst := filepath.Join(t.TempDir(), "b.srt")
	os.WriteFile(src, []byte("cue"), 0o644)
	if err := moveFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "cue" {
		t.Fatalf("dst holds %q", b)
	}
	if _, err := os.Stat(src); err == nil {
		t.Error("src kept after the copy")
	}
	if _, err := os.Stat(dst + ".copying"); err == nil {
		t.Error("temp copy left beside dst")
	}
}

// A direct file with -temp-dir on another disk: nothing appears beside the
// output while it downloads, an interrupted run resumes from the temp dir, and
// the finished file arrives whole with no temp folder left behind.
func TestDownloadFileTempDirOtherDisk(t *testing.T) {
	otherDisk(t)
	body := bytes.Repeat([]byte{0, 1, 2, 3, 4, 5, 6}, (9<<20)/7) // three 4 MiB chunks, binary: a direct file
	outDir, work := t.TempDir(), t.TempDir()
	out := filepath.Join(outDir, "ep.mkv")
	var failLast atomic.Bool
	failLast.Store(true)
	var mu sync.Mutex
	var ranges []string
	var beside []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		if e, _ := os.ReadDir(outDir); len(e) > 0 {
			beside = append(beside, e[0].Name())
		}
		mu.Unlock()
		if failLast.Load() && strings.HasPrefix(r.Header.Get("Range"), "bytes=8388608-") {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}))
	defer srv.Close()
	client, _ := httpx.New(httpx.Options{Retries: 1})
	j := job{o: &options{output: out, tempDir: work}, client: client, logv: func(string, ...any) {}}
	run := func() error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m, kind, err := source.LoadManifest(ctx, client, srv.URL+"/ep.mkv", j.logv)
		if err != nil {
			t.Fatal(err)
		}
		return j.download(ctx, cancel, srv.URL+"/ep.mkv", m, kind)
	}
	if run() == nil {
		t.Fatal("first run should fail on the last chunk")
	}
	failLast.Store(false)
	mu.Lock()
	ranges = nil
	mu.Unlock()
	if err := run(); err != nil {
		t.Fatal(err)
	}
	for _, r := range ranges {
		if r == "bytes=0-4194303" {
			t.Error("resumed run fetched the first chunk again")
		}
	}
	if len(beside) > 0 {
		t.Errorf("written beside the output during the download: %v", beside)
	}
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("output: %d bytes, err %v; want %d", len(got), err, len(body))
	}
	if e, _ := os.ReadDir(outDir); len(e) != 1 {
		t.Errorf("output dir holds %d entries, want only the output", len(e))
	}
	if e, _ := os.ReadDir(work); len(e) != 0 {
		t.Errorf("temp dir not cleaned up: %s", e[0].Name())
	}
}
