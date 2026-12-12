package worker

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m314dev/m314dl/internal/tstest"
)

// dvrOrigin is a live HLS source with a long window of AES-128 TS segments:
// what an IPTV line with two hours of catch-up looks like, sped up. The edge
// moves on every 300 ms.
type dvrOrigin struct {
	key    []byte
	mu     sync.Mutex
	first  int64 // media sequence of the oldest listed segment
	served map[int64]int
}

const dvrWindow = 40

func (o *dvrOrigin) plain(n int64) []byte {
	g := tstest.Gen{GOP: 25, Base: n * tstest.Ticks}
	return g.Seconds(1)
}

func (o *dvrOrigin) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	first := o.first
	o.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/live.m3u8"):
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n", first)
		for i := int64(0); i < dvrWindow; i++ {
			fmt.Fprintf(&b, "#EXTINF:1.000,\nseg%d.ts\n", first+i)
		}
		rw.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		rw.Write([]byte(b.String()))
	case strings.HasSuffix(r.URL.Path, "/key.bin"):
		rw.Write(o.key)
	case strings.HasPrefix(r.URL.Path, "/seg"):
		var n int64
		fmt.Sscanf(r.URL.Path, "/seg%d.ts", &n)
		if n < first || n >= first+dvrWindow {
			http.NotFound(rw, r)
			return
		}
		o.mu.Lock()
		o.served[n]++
		o.mu.Unlock()
		rw.Header().Set("Content-Type", "video/mp2t")
		rw.Write(o.encrypt(n, o.plain(n)))
	default:
		http.NotFound(rw, r)
	}
}

// encrypt is AES-128 CBC with PKCS7 padding and the media sequence as IV, as
// an EXT-X-KEY with no IV attribute means.
func (o *dvrOrigin) encrypt(n int64, data []byte) []byte {
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], uint64(n))
	pad := 16 - len(data)%16
	data = append(append([]byte(nil), data...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	blk, _ := aes.NewCipher(o.key)
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(data, data)
	return data
}

func (o *dvrOrigin) count(n int64) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.served[n]
}

// A channel with "dvr" lists the source's whole window ahead of its own
// segments, with a media sequence that runs on into them. A segment of that
// window is fetched from the source and decrypted when a viewer asks for it,
// once, and the source URL stays out of what the viewer sees.
func TestWorkerDVRWindow(t *testing.T) {
	o := &dvrOrigin{key: []byte("0123456789abcdef"), first: 1000, served: map[int64]int{}}
	srv := httptest.NewServer(o)
	defer srv.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				o.mu.Lock()
				o.first++
				o.mu.Unlock()
			}
		}
	}()
	w := newWorkerServer("", 32, "", "test", 0, nil)

	rec := workerReq(t, w, "POST", "/api/channels", `{"id":"tv","url":"`+srv.URL+`/live.m3u8","format":"hls","dvr":true}`, "")
	if rec.Code != 200 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	var v channelView
	json.Unmarshal(rec.Body.Bytes(), &v)
	master := workerReq(t, w, "GET", v.Media, "", "")
	var mediaPath string
	for _, line := range strings.Split(master.Body.String(), "\n") {
		if strings.HasSuffix(line, ".m3u8") {
			mediaPath = "/tv/" + line
		}
	}
	pl := playlistUntil(t, w, mediaPath, func(s string) bool {
		return strings.Count(s, "#EXTINF:") >= dvrWindow-5
	})

	// Every segment has one name for good, whether the track holds it in
	// memory or only the source lists it, and the names run with the media
	// sequence.
	var names []string
	for _, line := range strings.Split(pl, "\n") {
		if strings.HasSuffix(line, ".ts") {
			names = append(names, line)
		}
	}
	if len(names) < 20 {
		t.Fatalf("%d segments listed:\n%s", len(names), pl)
	}
	last, _ := strconv.ParseInt(strings.TrimSuffix(names[len(names)-1], ".ts"), 10, 64)
	if ms := mediaSeq(pl); ms+int64(len(names)) != last+1 {
		t.Fatalf("media sequence %d with %d segments does not end at %d:\n%s", ms, len(names), last, pl)
	}
	for i := range names {
		if want := fmt.Sprintf("%06d.ts", mediaSeq(pl)+int64(i)); names[i] != want {
			t.Fatalf("segment %d is named %s, want %s", i, names[i], want)
		}
	}
	if strings.Contains(pl, srv.URL) {
		t.Fatalf("the source URL is in the playlist:\n%s", pl)
	}

	// Seek back into the window (not to its very edge, which the sped-up
	// source moves past every 300 ms): the segment is fetched from the source
	// and decrypted; the second viewer gets it from the cache.
	name := names[len(names)/2]
	n, _ := strconv.ParseInt(strings.TrimSuffix(name, ".ts"), 10, 64)
	before := o.count(n)
	for i := 0; i < 2; i++ {
		seg := workerReq(t, w, "GET", path.Dir(mediaPath)+"/"+name, "", "")
		if seg.Code != 200 || seg.Header().Get("Content-Type") != "video/mp2t" {
			t.Fatalf("GET %s: %d %s", name, seg.Code, seg.Body)
		}
		if !bytes.Equal(seg.Body.Bytes(), o.plain(n)) {
			t.Fatalf("GET %s: %d bytes that are not the decrypted segment", name, seg.Body.Len())
		}
	}
	if got := o.count(n) - before; got != 1 {
		t.Fatalf("the source was asked %d times for %s, want once", got, name)
	}
	if rec := workerReq(t, w, "GET", path.Dir(mediaPath)+"/000001.ts", "", ""); rec.Code != 404 {
		t.Fatalf("a segment the source does not list: %d", rec.Code)
	}

	// Without "dvr" the playlist is the live window alone.
	rec = workerReq(t, w, "POST", "/api/channels", `{"id":"plain","url":"`+srv.URL+`/live.m3u8","format":"hls"}`, "")
	if rec.Code != 200 {
		t.Fatalf("start plain: %d %s", rec.Code, rec.Body)
	}
	pl = playlistUntil(t, w, strings.Replace(mediaPath, "/tv/", "/plain/", 1), func(s string) bool { return strings.Count(s, "#EXTINF:") >= 2 })
	if strings.Count(pl, "#EXTINF:") > 6 {
		t.Fatalf("a window listed without dvr:\n%s", pl)
	}
	for _, id := range []string{"tv", "plain"} {
		if rec := workerReq(t, w, "DELETE", "/api/channels/"+id, "", ""); rec.Code != 200 {
			t.Fatalf("stop %s: %d", id, rec.Code)
		}
	}
}
