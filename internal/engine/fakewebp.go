package engine

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// CleanFakeWebP handles a stream some sources serve as one object built from
// segments that each start with a fake 1x1 WebP. The segment pipeline strips
// such a header per segment (stripFakeImageHeader), but a one-segment stream is
// copied to disk whole, so the headers sit inside the file as well as in front.
// When path starts with a WebP, CleanFakeWebP writes a copy beside it with
// every WebP chunk that is followed by a TS sync byte left out, and returns the
// copy's path. Otherwise it returns "". The raw file is never changed: a resumed
// run asks the server for the bytes after the ones on disk.
func CleanFakeWebP(path string) (string, error) {
	in, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	head := make([]byte, 12)
	if _, err := io.ReadFull(in, head); err != nil || !isWebP(head) {
		return "", nil
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	ext := filepath.Ext(path)
	clean := strings.TrimSuffix(path, ext) + ".clean" + ext
	out, err := os.Create(clean)
	if err != nil {
		return "", err
	}
	if err := dropWebP(in, out); err != nil {
		out.Close()
		os.Remove(clean)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(clean)
		return "", err
	}
	return clean, nil
}

func isWebP(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP"
}

// maxFakeWebP bounds the chunk size taken as a disguise: the real ones are 72
// bytes, and a RIFF that claims more is TS payload that happens to spell it.
const maxFakeWebP = 64 << 10

// dropWebP copies r to w without the WebP chunks (RIFF, size, WEBP, payload)
// that are followed by a TS sync byte, another such chunk, or the end of the data.
func dropWebP(r io.Reader, w io.Writer) error {
	riff := []byte("RIFF")
	chunk := make([]byte, 1<<20)
	var buf []byte
	eof := false
	for !eof {
		n, err := io.ReadFull(r, chunk)
		buf = append(buf, chunk[:n]...)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			eof = true
		} else if err != nil {
			return err
		}
		for {
			i := bytes.Index(buf, riff)
			if i < 0 {
				keep := 0 // a "RIF" at the very end may be the start of the next header
				if !eof {
					keep = min(3, len(buf))
				}
				if _, err := w.Write(buf[:len(buf)-keep]); err != nil {
					return err
				}
				buf = append(buf[:0], buf[len(buf)-keep:]...)
				break
			}
			if _, err := w.Write(buf[:i]); err != nil {
				return err
			}
			buf = buf[i:]
			if len(buf) < 12 {
				if eof {
					_, err := w.Write(buf)
					return err
				}
				break // need more bytes to tell
			}
			n := binary.LittleEndian.Uint32(buf[4:8])
			size := int(n) + 8
			// test n itself: a huge one wraps negative as an int on 32-bit
			if !isWebP(buf) || n > maxFakeWebP {
				if _, err := w.Write(buf[:1]); err != nil {
					return err
				}
				buf = buf[1:]
				continue
			}
			if len(buf) < size+12 && !eof {
				break // the chunk, and what follows it, are still to come
			}
			// a disguise is followed by TS, or by another disguise (some joins carry two)
			if len(buf) > size && buf[size] != 0x47 && !isWebP(buf[size:]) {
				if _, err := w.Write(buf[:1]); err != nil {
					return err
				}
				buf = buf[1:]
				continue
			}
			buf = buf[min(size, len(buf)):]
		}
		buf = append([]byte(nil), buf...) // let the consumed prefix go
	}
	_, err := w.Write(buf)
	return err
}
