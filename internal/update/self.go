package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// releases is where the release files are downloaded from.
const releases = "https://github.com/m314dev/m314dl/releases"

// maxArchive bounds what an update reads into memory. A release archive is a
// few megabytes.
const maxArchive = 200 << 20

// Apply replaces the program file at exe with the latest release when that is
// newer than current. It returns the latest version, and whether exe was
// changed. logf is told each step.
//
// The archive is checked against the SHA-256 the release publishes for it
// before anything is written, and the new file takes the old one's place in
// one rename, so a failed update leaves the old program as it was.
func Apply(ctx context.Context, current, exe string, logf func(string, ...any)) (latest string, updated bool, err error) {
	return apply(ctx, releases, current, exe, runtime.GOOS, runtime.GOARCH, logf)
}

func apply(ctx context.Context, base, current, exe, goos, goarch string, logf func(string, ...any)) (string, bool, error) {
	// The checksum list of the latest release names every archive with its
	// version, so it answers both "what is the latest" and "what must the
	// download hash to" in one request, with no API limit in the way.
	sums, err := get(ctx, base+"/latest/download/checksums.txt", 1<<20)
	if err != nil {
		return "", false, err
	}
	name, latest, sum := findArchive(string(sums), goos, goarch)
	if name == "" {
		return "", false, fmt.Errorf("the latest release has no build for %s/%s", goos, goarch)
	}
	if !Newer(current, latest) {
		return latest, false, nil
	}
	logf("downloading %s", name)
	archive, err := get(ctx, base+"/download/v"+latest+"/"+name, maxArchive)
	if err != nil {
		return latest, false, err
	}
	if got := sha256.Sum256(archive); hex.EncodeToString(got[:]) != sum {
		return latest, false, fmt.Errorf("%s does not match its published checksum; nothing was changed", name)
	}
	bin, err := extract(archive, name, exeName(goos))
	if err != nil {
		return latest, false, err
	}
	if err := replace(goos, exe, bin); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return latest, false, fmt.Errorf("no permission to replace %s: run this with the rights to change that folder, or update the way it was installed", exe)
		}
		return latest, false, err
	}
	return latest, true, nil
}

func exeName(goos string) string {
	if goos == "windows" {
		return "m314dl.exe"
	}
	return "m314dl"
}

// findArchive picks this platform's archive out of a checksum list, whose
// lines read "<sha256>  m314dl_<version>_<os>_<arch>.<ext>".
func findArchive(sums, goos, goarch string) (name, version, sum string) {
	if goarch == "arm" {
		goarch = "armv7" // the one 32-bit ARM build there is
	}
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	suffix := "_" + goos + "_" + goarch + ext
	for line := range strings.SplitSeq(sums, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || len(f[0]) != sha256.Size*2 {
			continue
		}
		n := strings.TrimPrefix(f[1], "*") // sha256sum marks a binary file this way
		if v, ok := strings.CutPrefix(n, "m314dl_"); ok && strings.HasSuffix(v, suffix) {
			return n, strings.TrimSuffix(v, suffix), strings.ToLower(f[0])
		}
	}
	return "", "", ""
}

// get downloads url, refusing a body longer than limit.
func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "m314dl")
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", url, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than expected", url)
	}
	return b, nil
}

// extract returns the program file from a release archive: a zip, or a
// gzipped tar. Only the entry named bin is read, wherever it sits, and no
// path from the archive is ever written to.
func extract(archive []byte, archiveName, bin string) ([]byte, error) {
	read := func(r io.Reader) ([]byte, error) {
		b, err := io.ReadAll(io.LimitReader(r, maxArchive))
		if err == nil && len(b) == 0 {
			err = fmt.Errorf("%s in %s is empty", bin, archiveName)
		}
		return b, err
	}
	if strings.HasSuffix(archiveName, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if path.Base(f.Name) == bin && f.Mode().IsRegular() {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return read(rc)
			}
		}
		return nil, fmt.Errorf("%s holds no %s", archiveName, bin)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s holds no %s", archiveName, bin)
		}
		if err != nil {
			return nil, err
		}
		if path.Base(h.Name) == bin && h.Typeflag == tar.TypeReg {
			return read(tr)
		}
	}
}

// replace writes bin beside exe and moves it into exe's place, keeping exe's
// permissions.
func replace(goos, exe string, bin []byte) error {
	mode := os.FileMode(0o755)
	if fi, err := os.Stat(exe); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".m314dl-update-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(bin)
	if err == nil {
		err = tmp.Sync() // a power cut after the rename must not leave an empty program
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, mode)
	}
	if err == nil {
		err = swap(goos, name, exe)
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}

// swap puts newFile where exe is.
func swap(goos, newFile, exe string) error {
	if goos != "windows" {
		// One rename: there is no moment without a program at exe, and the
		// process running the old one keeps its open file.
		return os.Rename(newFile, exe)
	}
	// Windows will not overwrite a program that is running, but lets it be
	// renamed. The old file stays beside the new one until the next update,
	// since it cannot be deleted while this process runs.
	old := exe + ".old"
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(newFile, exe); err != nil {
		os.Rename(old, exe)
		return err
	}
	return nil
}
