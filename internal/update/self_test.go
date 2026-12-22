package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func tarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

func TestApply(t *testing.T) {
	linux := tarGz(t, map[string]string{"LICENSE": "x", "m314dl": "NEW-LINUX", "README.md": "y"})
	windows := zipOf(t, map[string]string{"LICENSE": "x", "m314dl.exe": "NEW-WINDOWS"})
	archives := map[string][]byte{
		"m314dl_0.4.0_linux_amd64.tar.gz": linux,
		"m314dl_0.4.0_windows_amd64.zip":  windows,
		"m314dl_0.4.0_linux_arm64.tar.gz": tarGz(t, map[string]string{"m314dl": "TAMPERED"}),
	}
	var sums strings.Builder
	for name, b := range archives {
		sum := sha256.Sum256(b)
		if strings.Contains(name, "arm64") {
			sum = sha256.Sum256([]byte("what the release meant to publish"))
		}
		fmt.Fprintf(&sums, "%x  %s\n", sum, name)
	}
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest/download/checksums.txt" {
			w.Write([]byte(sums.String()))
			return
		}
		if b, ok := archives[strings.TrimPrefix(r.URL.Path, "/download/v0.4.0/")]; ok {
			downloads.Add(1)
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	ctx := context.Background()
	quiet := func(string, ...any) {}
	program := func(name string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte("OLD"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	holds := func(p, want string) {
		t.Helper()
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Fatalf("%s holds %q, want %q", filepath.Base(p), b, want)
		}
	}
	onlyFile := func(p string) {
		t.Helper()
		if es, _ := os.ReadDir(filepath.Dir(p)); len(es) != 1 {
			t.Fatalf("%d files beside the program, want it alone", len(es))
		}
	}

	exe := program("m314dl")
	latest, updated, err := apply(ctx, srv.URL, "0.3.30", exe, "linux", "amd64", quiet)
	if err != nil || !updated || latest != "0.4.0" {
		t.Fatalf("update: %q %v %v", latest, updated, err)
	}
	holds(exe, "NEW-LINUX")
	onlyFile(exe)
	if fi, _ := os.Stat(exe); fi.Mode().Perm()&0o100 == 0 && os.PathSeparator == '/' {
		t.Fatalf("the new program is not executable: %v", fi.Mode())
	}

	// Windows keeps the old program under another name.
	exe = program("m314dl.exe")
	if _, updated, err := apply(ctx, srv.URL, "0.3.30", exe, "windows", "amd64", quiet); err != nil || !updated {
		t.Fatalf("windows update: %v %v", updated, err)
	}
	holds(exe, "NEW-WINDOWS")
	holds(exe+".old", "OLD")

	// Already the latest: nothing is downloaded and nothing changes.
	exe, before := program("m314dl"), downloads.Load()
	if latest, updated, err := apply(ctx, srv.URL, "0.4.0", exe, "linux", "amd64", quiet); err != nil || updated || latest != "0.4.0" {
		t.Fatalf("already latest: %q %v %v", latest, updated, err)
	}
	holds(exe, "OLD")
	if downloads.Load() != before {
		t.Fatal("an archive was downloaded with nothing to update")
	}

	// An archive that does not match its checksum is never installed.
	exe = program("m314dl")
	if _, updated, err := apply(ctx, srv.URL, "0.3.30", exe, "linux", "arm64", quiet); err == nil || updated {
		t.Fatalf("a tampered archive: updated=%v err=%v, want an error", updated, err)
	}
	holds(exe, "OLD")
	onlyFile(exe)

	// A platform the release has no build for.
	if _, _, err := apply(ctx, srv.URL, "0.3.30", exe, "plan9", "amd64", quiet); err == nil {
		t.Fatal("no error for a platform without a build")
	}
}
