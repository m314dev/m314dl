// m314dl is an HLS/DASH/MSS media downloader.
//
// Usage: m314dl [flags] <URL>
// The URL may be a master or media playlist (.m3u8), a DASH manifest (.mpd), a
// Smooth Streaming manifest (.ism/Manifest), a web page (m314dl reads the page
// and finds the stream URLs in it), or a plain file (mp4, mkv, zip, iso and so
// on). A plain file is fetched in parallel byte ranges, can resume, and is
// written exactly as it came.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/term"

	"github.com/m314dev/m314dl/internal/curl"
	"github.com/m314dev/m314dl/internal/engine"
	"github.com/m314dev/m314dl/internal/hls"
	"github.com/m314dev/m314dl/internal/httpx"
	"github.com/m314dev/m314dl/internal/manifest"
	"github.com/m314dev/m314dl/internal/mp4"
	"github.com/m314dev/m314dl/internal/mux"
	"github.com/m314dev/m314dl/internal/pick"
	"github.com/m314dev/m314dl/internal/rpc"
	"github.com/m314dev/m314dl/internal/serve"
	"github.com/m314dev/m314dl/internal/source"
	"github.com/m314dev/m314dl/internal/subs"
	"github.com/m314dev/m314dl/internal/ui"
	"github.com/m314dev/m314dl/internal/update"
	"github.com/m314dev/m314dl/internal/worker"
)

// version is "dev" in a plain go build. GoReleaser sets the real one with
// -ldflags "-X main.version=...", so this value never needs a bump at a tag.
var version = "dev"

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ", ") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type helpOption struct {
	name  string
	value string
}

type options struct {
	output           string
	threads          int
	multiTracks      bool
	headers          multiFlag
	curl             string
	cookies          string
	proxy            string
	insecure         bool
	retries          int
	noUpdateCheck    bool
	selfUpdate       bool
	listOnly         bool
	sv, sa, ss       string
	adKeywords       multiFlag
	appendURLParams  bool
	liveLimit        time.Duration
	liveFromStart    bool
	noMux            bool
	strictDuration   bool
	keepTemp         bool
	tempDir          string
	noColor          bool
	subFormat        string
	subExternal      bool
	subImport        multiFlag
	ffmpegPath       string
	verbose          bool
	timeout          time.Duration
	progressInterval time.Duration
	keys             multiFlag
	bbtsKey          string
	iv               string
	rpc              string
	rpcSecret        string
	rpcMaxJobs       int
	rpcRetain        time.Duration
	serve            string
	serveFormat      string
	serveTranscode   string
	serveIdle        time.Duration
	serveDVR         bool
	workerIdle       time.Duration
	spoolDir         string
	worker           string
	workerSecret     string
	workerMediaKey   string
	workerMaxChan    int
	pick             string
	titles           int
	group            string
	match            string
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "%s %v\n", ui.Paint(ui.Red, "m314dl: error:"), err)
		os.Exit(1)
	}
}

// printUsage prints command-line help that is short enough to scan. The
// standard flag package prints one long alphabetical list, where the options
// most people need for a normal download get lost among the server-only
// settings.
func printUsage(w io.Writer) {
	fmt.Fprintf(w, "m314dl %s — HLS/DASH/MSS media downloader\n\n", version)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  m314dl [options] URL")
	fmt.Fprintln(w, "  m314dl -serve ADDRESS [options] URL")
	fmt.Fprintln(w, "  m314dl -rpc ADDRESS [server options]")
	fmt.Fprintln(w, "  m314dl -worker ADDRESS [server options]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "URL can be an HLS/DASH/Smooth playlist, a web page containing one, a normal file,")
	fmt.Fprintln(w, "or an IPTV M3U list (URL or local file) whose entries are downloaded one by one.")
	fmt.Fprintln(w, "Flags may go before or after the URL.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Examples:")
	fmt.Fprintln(w, "  m314dl URL")
	fmt.Fprintln(w, "      Download the best video, its preferred audio, and subtitles.")
	fmt.Fprintln(w, "  m314dl -o movie.mp4 -t 16 URL")
	fmt.Fprintln(w, "      Save as movie.mp4 and use up to 16 segment downloads per track.")
	fmt.Fprintln(w, "  m314dl -mt -sv best -sa 'lang=^en' URL")
	fmt.Fprintln(w, "      Download selected tracks at the same time, with English audio when available.")
	fmt.Fprintln(w, "  m314dl -list URL")
	fmt.Fprintln(w, "      Show available video, audio, and subtitle tracks without downloading.")
	fmt.Fprintln(w, "  m314dl -o Movies -group 'movies' -match 'batman' -t 1 playlist.m3u")
	fmt.Fprintln(w, "      Download the matching titles of an M3U list into Movies/<group>/<title>.")
	fmt.Fprintln(w)

	printUsageSection(w, "Basic download", []helpOption{
		{"o", "FILE"}, {"t", "N"}, {"mt", ""}, {"list", ""},
		{"no-mux", ""}, {"keep", ""}, {"temp-dir", "DIR"}, {"v", ""},
	})
	printUsageSection(w, "Choose tracks and live recording", []helpOption{
		{"sv", "SELECTOR"}, {"sa", "SELECTOR"}, {"ss", "SELECTOR"},
		{"ad-keyword", "REGEX"}, {"live-duration", "DURATION"}, {"live-from-start", ""},
	})
	printUsageSection(w, "M3U playlists (IPTV lists: one download per entry)", []helpOption{
		{"pick", "LIST"}, {"group", "REGEX"}, {"match", "REGEX"}, {"titles", "N"},
	})
	printUsageSection(w, "Input and network", []helpOption{
		{"curl", "SOURCE"}, {"H", "HEADER"}, {"cookies", "FILE"}, {"proxy", "URL"},
		{"insecure", ""}, {"retries", "N"}, {"timeout", "DURATION"}, {"progress-interval", "DURATION"},
	})
	printUsageSection(w, "Decryption and subtitles", []helpOption{
		{"key", "KID:KEY"}, {"bbts-key", "HEX_KEY"}, {"sub-format", "srt|vtt"},
		{"sub-external", ""}, {"ffmpeg", "PATH"},
	})
	printUsageSection(w, "Restream a selected presentation", []helpOption{
		{"serve", "ADDRESS"}, {"serve-format", "hls|ts|dash"}, {"serve-dvr", ""},
		{"serve-transcode", "FFMPEG_ARGS"}, {"spool-dir", "DIR"},
	})
	printUsageSection(w, "Run as a server", []helpOption{
		{"rpc", "ADDRESS"}, {"rpc-secret", "TOKEN"}, {"rpc-max-jobs", "N"}, {"rpc-retain", "DURATION"},
		{"worker", "ADDRESS"}, {"worker-secret", "TOKEN"}, {"worker-media-secret", "SECRET"}, {"worker-max-channels", "N"},
	})
	printUsageSection(w, "Other", []helpOption{{"no-color", ""}, {"no-update-check", ""}, {"u", ""}, {"version", ""}})
}

func printUsageSection(w io.Writer, title string, options []helpOption) {
	fmt.Fprintf(w, "%s:\n", title)
	for _, option := range options {
		f := flag.Lookup(option.name)
		if f == nil { // The help still works if a flag is removed later.
			continue
		}
		label := "-" + f.Name
		if option.value != "" {
			label += " " + option.value
		}
		fmt.Fprintf(w, "  %-29s %s%s\n", label, f.Usage, usageDefault(f))
	}
	fmt.Fprintln(w)
}

func usageDefault(f *flag.Flag) string {
	// An empty value, false and zero usually have a special meaning that the
	// option text already explains, so printing them as the default would only
	// add noise.
	if f.DefValue == "" || f.DefValue == "false" || f.DefValue == "0" || f.DefValue == "0s" {
		return ""
	}
	return " (default: " + f.DefValue + ")"
}

func run() error {
	var o options
	flag.StringVar(&o.output, "o", "", "output file (extension selects container; default from URL, .mp4). Direct file: used as given, default the server's/URL's filename. M3U playlist: output directory")
	flag.IntVar(&o.threads, "t", 16, "concurrent segment downloads per stream (direct file: parallel connections), held (backs off only on rate limits, then climbs back); 0 auto-tunes from 4 up to 64 instead")
	flag.BoolVar(&o.multiTracks, "mt", true, "download the selected tracks concurrently; -mt=false takes them one at a time")
	flag.Var(&o.headers, "H", "custom header 'Key: Value' (repeatable)")
	flag.StringVar(&o.curl, "curl", "", "take the URL and headers from a copy-as-curl command: a file path, '-' for stdin, or the command itself. For a browser copy-as-curl use a file or stdin — its quotes break an inline shell argument. -H overrides its headers")
	flag.BoolVar(&o.noUpdateCheck, "no-update-check", false, "don't check GitHub for a newer release (also M314DL_NO_UPDATE_CHECK=1)")
	flag.BoolVar(&o.selfUpdate, "u", false, "update m314dl itself to the latest release, then exit")
	flag.StringVar(&o.cookies, "cookies", "", "Netscape cookies.txt file")
	flag.StringVar(&o.proxy, "proxy", "", "proxy URL (http://, socks5://, user:pass@ ok)")
	flag.BoolVar(&o.insecure, "insecure", false, "skip TLS certificate verification")
	flag.IntVar(&o.retries, "retries", 5, "retries per request (covers mid-body failures)")
	flag.BoolVar(&o.listOnly, "list", false, "list streams (or M3U playlist entries) and exit")
	flag.StringVar(&o.pick, "pick", "", "M3U playlist: download only these entry numbers from -list, e.g. 3,7-12")
	flag.IntVar(&o.titles, "titles", 1, "M3U playlist: titles downloaded at the same time (each uses up to -t connections)")
	flag.StringVar(&o.group, "group", "", "M3U playlist: download only entries whose group-title matches this regex (case-insensitive)")
	flag.StringVar(&o.match, "match", "", "M3U playlist: download only entries whose title matches this regex (case-insensitive)")
	flag.StringVar(&o.sv, "sv", "best", "video select: best|worst|all|bestN|key=regex[:...] (keys: id,lang,name,codecs,res,bwmin,bwmax)")
	flag.StringVar(&o.sa, "sa", "", "audio select (default: best per language, video's group preferred)")
	flag.StringVar(&o.ss, "ss", "", "subtitle select (default: all)")
	flag.Var(&o.adKeywords, "ad-keyword", "regex; matching segment URLs are skipped as ads (repeatable, live too)")
	flag.BoolVar(&o.appendURLParams, "append-url-params", false, "carry the input/playlist URL's query string onto relative child URLs (variant playlists, segments, keys) that have none — for CDNs that sign the master with a path-scoped token and 403 the children without it")
	flag.DurationVar(&o.liveLimit, "live-duration", 0, "stop live recording after this duration (e.g. 1h30m)")
	flag.BoolVar(&o.liveFromStart, "live-from-start", false, "live: download the whole DVR window instead of starting at the live edge")
	flag.BoolVar(&o.noMux, "no-mux", false, "keep raw per-stream files, skip ffmpeg")
	flag.BoolVar(&o.strictDuration, "strict-duration", false, "fail when the downloaded video skips more than 3s of time (transport streams)")
	flag.StringVar(&o.ffmpegPath, "ffmpeg", "", "path to the ffmpeg binary (default: next to m314dl, then PATH)")
	flag.BoolVar(&o.keepTemp, "keep", false, "keep temp stream files after mux")
	flag.StringVar(&o.tempDir, "temp-dir", "", "directory for each download's temp folder (segments, part files, resume state); default: beside the output, as <name>.m314dl/")
	flag.BoolVar(&o.noColor, "no-color", false, "plain output without ANSI colors (also NO_COLOR=1); colors are only used on a terminal anyway")
	flag.Var(&o.keys, "key", "CENC content key 'KID:KEY' (hex; KID dashes optional) or bare 'KEY' (repeatable). Enables native in-process DRM decryption — no mp4decrypt needed")
	flag.StringVar(&o.bbtsKey, "bbts-key", "", "16-byte AES key (32 hex) for BBTS-encrypted MPEG-TS segments; the per-segment IV is read from the stream's SDT")
	flag.StringVar(&o.iv, "iv", "", "IV (32 hex) for HLS AES-128 and SAMPLE-AES segments, used in place of the playlist's; for a stream whose IV comes with the license")
	flag.StringVar(&o.subFormat, "sub-format", "srt", "subtitle output: srt or vtt")
	flag.BoolVar(&o.subExternal, "sub-external", false, "write subtitles as sidecar files next to the output instead of muxing them in")
	flag.Var(&o.subImport, "sub-import", "subtitle file to mux in as a track, 'PATH' or 'PATH:lang=ar' (repeatable; the first becomes the default subtitle)")
	flag.BoolVar(&o.verbose, "v", false, "verbose logging")
	flag.DurationVar(&o.timeout, "timeout", 0, "per-request timeout (default none; retries handle stalls)")
	flag.DurationVar(&o.progressInterval, "progress-interval", 0, "progress refresh interval, e.g. 500ms (default: 1s on a TTY, 5s when piped)")
	flag.StringVar(&o.rpc, "rpc", "", "run as an RPC server on this address (e.g. 127.0.0.1:8314) instead of downloading; see internal/rpc for the HTTP/JSON API")
	flag.StringVar(&o.rpcSecret, "rpc-secret", "", "bearer token for -rpc clients (required when binding a non-loopback address)")
	flag.IntVar(&o.rpcMaxJobs, "rpc-max-jobs", 64, "-rpc: max concurrent jobs; further /add requests get 503 until a slot frees (0 = unlimited)")
	flag.DurationVar(&o.rpcRetain, "rpc-retain", time.Hour, "-rpc: keep finished jobs queryable at least this long before reaping (bounds memory)")
	flag.StringVar(&o.serve, "serve", "", "restream: republish the selected streams live on this address (e.g. :8314) instead of downloading to a file")
	// Unset rather than "hls": the restream picks hls for an unset format, except
	// for a raw live MPEG-TS source, whose only output is ts.
	flag.StringVar(&o.serveFormat, "serve-format", "", "restream output: hls (/live.m3u8), ts (continuous MPEG-TS at /live.ts), or dash (/live.mpd; needs an fMP4 source) (default hls; ts for a raw MPEG-TS source)")
	flag.StringVar(&o.serveTranscode, "serve-transcode", "", "restream ts remux: ffmpeg output codec args to transcode instead of copy, e.g. '-c:v libx264 -preset veryfast -c:a aac' (implies the ffmpeg remux path)")
	flag.BoolVar(&o.serveDVR, "serve-dvr", false, "restream hls: list the source's whole DVR window so players show a seek bar; a segment outside the live window is fetched from the source when a viewer asks for it (live HLS sources with TS segments)")
	flag.DurationVar(&o.serveIdle, "serve-idle", 0, "restream: on demand; start the live source with the first viewer and release it after this long with no viewer (e.g. 30s; 0 = always on, minimum 5s)")
	flag.DurationVar(&o.workerIdle, "worker-idle", 0, "-worker: default on-demand idle period for channels that do not set \"idle\" (0 = always on)")
	flag.StringVar(&o.spoolDir, "spool-dir", "", "restream (-serve/-worker): directory for spooled segments and temp part files (default: current directory). Must be real disk — a seekable VOD spools the whole asset here, and /tmp is usually RAM-backed tmpfs on Linux")
	flag.StringVar(&o.worker, "worker", "", "run as a multi-channel restream worker on this address (e.g. :7001); drive it via POST /api/channels, serve /{id}/live.m3u8. See internal/worker")
	flag.StringVar(&o.workerSecret, "worker-secret", "", "bearer token for -worker control API (required when binding a non-loopback address)")
	flag.StringVar(&o.workerMediaKey, "worker-media-secret", os.Getenv("M314_WORKER_MEDIA_SECRET"), "-worker: require exp and sig on media URLs, sig = hex(HMAC-SHA256(secret, path+\"\\n\"+exp)); default $M314_WORKER_MEDIA_SECRET (empty = media is open)")
	flag.IntVar(&o.workerMaxChan, "worker-max-channels", 32, "-worker: max concurrent channels; further starts get 503 (0 = unlimited)")
	showVersion := flag.Bool("version", false, "print version")
	flag.Usage = func() {
		printUsage(flag.CommandLine.Output())
		noticeNow(&o)
	}
	// Flags may come before or after the URL. Go's flag package stops parsing at
	// the first argument that is not a flag, so parse in a loop: keep the
	// positional argument it stopped on and parse the rest again. Flags before,
	// after, or on both sides of the URL all work (m314dl -o out.mp4 URL -t 16 is
	// the same as m314dl URL -o out.mp4 -t 16).
	var positionals []string
	rest := os.Args[1:]
	for {
		flag.CommandLine.Parse(rest)
		rest = flag.Args()
		if len(rest) == 0 {
			break
		}
		positionals = append(positionals, rest[0])
		rest = rest[1:]
	}
	if *showVersion {
		fmt.Println("m314dl", version)
		noticeNow(&o)
		return nil
	}
	if o.selfUpdate {
		return selfUpdate()
	}
	ui.Setup(o.noColor)
	hls.AppendURLParams = o.appendURLParams
	if o.rpc != "" {
		if len(positionals) != 0 {
			return fmt.Errorf("-rpc takes no URL; submit jobs via POST /add")
		}
		return rpc.ServeRPC(o.rpc, o.rpcSecret, o.rpcMaxJobs, o.rpcRetain, version)
	}
	if o.worker != "" {
		if len(positionals) != 0 {
			return fmt.Errorf("-worker takes no URL; start channels via POST /api/channels")
		}
		logv := func(format string, args ...any) {
			if o.verbose {
				fmt.Fprintf(os.Stderr, "[v] "+format+"\n", args...)
			}
		}
		if o.workerIdle != 0 && o.workerIdle < serve.MinIdle {
			return fmt.Errorf("-worker-idle must be at least %s", serve.MinIdle)
		}
		return worker.ServeWorker(o.worker, o.workerSecret, o.workerMediaKey, o.workerMaxChan, o.ffmpegPath, o.spoolDir, version, o.workerIdle, logv)
	}
	// A fixed count of requests in flight, 16 unless -t says otherwise; -t 0
	// lets the concurrency adapt on its own.
	tPinned := o.threads > 0
	// -curl: take the URL and headers from a pasted copy-as-curl command. A URL
	// given on the command line still wins, and -H (handled below) still
	// overrides the headers from the curl command.
	var curlHeaders map[string]string
	if o.curl != "" {
		cmd, err := readCurlSource(o.curl)
		if err != nil {
			return fmt.Errorf("-curl: %w", err)
		}
		u, h, err := curl.Parse(cmd)
		if err != nil {
			return fmt.Errorf("-curl: %w", err)
		}
		curlHeaders = h
		if len(positionals) == 0 {
			positionals = []string{u}
		}
	}
	if len(positionals) != 1 {
		flag.Usage()
		return fmt.Errorf("exactly one URL required (or -curl)")
	}
	inputURL := positionals[0]

	// Tell the user when a newer release exists. The check runs in the background
	// and its notice prints when run() returns, so it never delays the download.
	defer printUpdateNotice(startUpdateCheck(&o), 300*time.Millisecond)

	logv := func(format string, args ...any) {
		if o.verbose {
			fmt.Fprintln(os.Stderr, ui.Paint(ui.Dim, fmt.Sprintf("[v] "+format, args...)))
		}
	}

	headers := map[string]string{}
	for k, v := range curlHeaders { // headers from -curl, if any
		headers[k] = v
	}
	for _, h := range o.headers { // an explicit -H wins over a header from -curl
		k, v, ok := strings.Cut(h, ":")
		if !ok {
			return fmt.Errorf("bad header %q (want 'Key: Value')", h)
		}
		headers[http.CanonicalHeaderKey(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	client, err := httpx.New(httpx.Options{
		Headers: headers, Proxy: o.proxy, CookieFile: o.cookies,
		Insecure: o.insecure, Timeout: o.timeout, Retries: o.retries,
	})
	if err != nil {
		return err
	}

	var adFilters []*regexp.Regexp
	for _, k := range o.adKeywords {
		re, err := regexp.Compile(k)
		if err != nil {
			return fmt.Errorf("bad -ad-keyword %q: %w", k, err)
		}
		adFilters = append(adFilters, re)
	}

	keys, err := source.ParseKeys(o.keys)
	if err != nil {
		return err
	}

	var bbtsKey []byte
	if o.bbtsKey != "" {
		bbtsKey, err = hex.DecodeString(strings.TrimSpace(o.bbtsKey))
		if err != nil || len(bbtsKey) != 16 {
			return fmt.Errorf("bad -bbts-key: must be 32 hex chars (16 bytes)")
		}
	}

	if o.iv != "" {
		iv, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(o.iv)), "0x"))
		if err != nil || len(iv) != 16 {
			return fmt.Errorf("bad -iv: must be 32 hex chars (16 bytes)")
		}
		hls.KeyIV = iv
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Fetch the manifest and work out its kind. A web page is searched for the
	// stream URL on the way, with no extra step for the user.
	master, kind, err := source.LoadManifest(ctx, client, inputURL, logv)
	if err != nil {
		return err
	}
	threadCeiling := 0 // 0 means auto-tune (-t 0)
	if tPinned {
		threadCeiling = o.threads
	}
	j := job{o: &o, client: client, threads: threadCeiling, adFilters: adFilters, keys: keys, bbtsKey: bbtsKey, logv: logv}
	if kind == source.PlaylistKind {
		return downloadPlaylist(ctx, cancel, j, master)
	}
	return j.download(ctx, cancel, inputURL, master, kind)
}

// job holds what a download needs besides its URL. It is set up once per run
// and shared by every entry of an M3U playlist.
type job struct {
	o         *options
	client    *httpx.Client
	threads   int // upper limit from -t; 0 means auto-tune
	adFilters []*regexp.Regexp
	keys      map[[16]byte][]byte
	bbtsKey   []byte
	logv      func(string, ...any)
	skipLive  bool             // playlist entry: a live stream is skipped (errLiveEntry) instead of recorded
	prog      *engine.Progress // playlist -titles above 1: one status line shared by the running titles
}

// say prints a status message. It goes through the shared status line when
// there is one.
func (j job) say(format string, args ...any) {
	if j.prog != nil {
		j.prog.Log(fmt.Sprintf(format, args...))
		return
	}
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

// warn prints a message after a yellow "warning:" tag.
func (j job) warn(format string, args ...any) {
	j.say("%s %s", ui.Paint(ui.Yellow, "warning:"), fmt.Sprintf(format, args...))
}

// progress returns the status line for one download. A single download gets
// its own line, drawn until stop is called. A playlist entry gets the
// playlist's shared line, which the playlist itself stops.
func (j job) progress(live bool) (prog *engine.Progress, stop func()) {
	if j.prog != nil {
		return j.prog, func() {}
	}
	prog = engine.NewProgress(live, j.o.progressInterval)
	done, rendered := make(chan struct{}), make(chan struct{})
	go func() {
		prog.Render(done)
		close(rendered)
	}()
	return prog, func() {
		close(done)
		<-rendered // the final line is printed
	}
}

// expandSelected fills in what the master manifest leaves out for the chosen
// streams: HLS media playlists are fetched, DASH SegmentBase files are split by
// their sidx, and a CENC stream without a key is refused up front. It reports
// whether any of the streams is live.
func expandSelected(ctx context.Context, client *httpx.Client, kind string, selected []*manifest.Stream, keys map[[16]byte][]byte, logv func(string, ...any)) (bool, error) {
	live := false
	for _, st := range selected {
		if kind == "hls" && !st.SegmentsFull {
			body, finalURL, err := client.FetchBytes(ctx, st.PlaylistURL, "")
			if err != nil {
				return false, fmt.Errorf("fetch media playlist for %s: %w", st.ID, err)
			}
			st.PlaylistURL = finalURL
			if err := hls.ParseMedia(body, finalURL, st); err != nil {
				return false, err
			}
		}
		if kind == "dash" {
			if err := source.ExpandIndexed(ctx, client, st, logv); err != nil {
				return false, err
			}
		}
		if st.Live {
			live = true
		}
		if len(st.Segments) == 0 {
			return false, fmt.Errorf("stream %s has no segments", st.ID)
		}
		if k := st.Segments[0].Key; k != nil && k.Method == manifest.EncCENC && len(keys) == 0 {
			return false, fmt.Errorf("stream %s is CENC/DRM-protected; supply the content key with -key KID:KEY", st.ID)
		}
	}
	return live, nil
}

// download turns one loaded input into its output. A direct file is written
// as it is, and so is a live MPEG-TS stream, which -serve restreams instead. A
// manifest goes through track selection, download and mux.
func (j job) download(ctx context.Context, cancel context.CancelFunc, inputURL string, master *manifest.Master, kind string) error {
	o, client, threadCeiling, logv := j.o, j.client, j.threads, j.logv
	keys, bbtsKey, adFilters := j.keys, j.bbtsKey, j.adFilters
	stopLive := make(chan struct{})
	if kind == source.LiveTSKind && o.serve != "" && !o.listOnly {
		return j.serveLiveTS(ctx, inputURL, master)
	}
	if kind == source.LiveTSKind && j.skipLive {
		return errLiveEntry // an M3U list's live channel: there is no end to record
	}
	if kind == source.FileKind || kind == source.LiveTSKind {
		return j.downloadFile(ctx, cancel, master.Streams[0])
	}

	ve, err := pick.ParseExpr(o.sv)
	if err != nil {
		return fmt.Errorf("-sv: %w", err)
	}
	var ae, se *pick.Expr
	if o.sa != "" {
		if ae, err = pick.ParseExpr(o.sa); err != nil {
			return fmt.Errorf("-sa: %w", err)
		}
	}
	if o.ss != "" {
		if se, err = pick.ParseExpr(o.ss); err != nil {
			return fmt.Errorf("-ss: %w", err)
		}
	}

	if o.listOnly {
		pick.Sort(master.Streams)
		for _, st := range master.Streams {
			fmt.Printf("%-4s %s\n", st.ID, st)
		}
		return nil
	}

	selected := pick.Select(master.Streams, ve, ae, se)
	if len(selected) == 0 {
		return fmt.Errorf("no streams matched the selection")
	}
	for _, st := range selected {
		j.say("selected: %-4s %s", st.ID, st)
	}

	live, err := expandSelected(ctx, client, kind, selected, keys, logv)
	if err != nil {
		return err
	}
	if live = live || master.Live; live && j.skipLive {
		return errLiveEntry
	}

	// A restart loads the manifest again and takes the same streams by ID, so
	// an interactive pick is never asked twice. An on-demand restream uses it
	// for every start; a live recording or restream uses it when the source
	// refuses a playlist link that expired.
	var ids []string
	for _, st := range selected {
		ids = append(ids, st.ID)
	}
	resolve := func(ctx context.Context) ([]*manifest.Stream, error) {
		m, k, err := source.LoadManifest(ctx, client, inputURL, logv)
		if err != nil {
			return nil, err
		}
		var sel []*manifest.Stream
		for _, id := range ids {
			found := false
			for _, st := range m.Streams {
				if st.ID == id {
					sel, found = append(sel, st), true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("stream %s is no longer in the manifest", id)
			}
		}
		if _, err := expandSelected(ctx, client, k, sel, keys, logv); err != nil {
			return nil, err
		}
		return sel, nil
	}

	// Restream mode: republish the stream over HTTP as live HLS instead of
	// downloading it to a file.
	if o.serve != "" {
		if o.serveIdle != 0 && o.serveIdle < serve.MinIdle {
			return fmt.Errorf("-serve-idle must be at least %s", serve.MinIdle)
		}
		return serve.Run(ctx, serve.Options{Addr: o.serve, Format: o.serveFormat, Transcode: o.serveTranscode, FFmpegPath: o.ffmpegPath, SpoolDir: o.spoolDir, Idle: o.serveIdle, DVR: o.serveDVR},
			client, kind, selected, resolve, keys, bbtsKey, threadCeiling, logv)
	}

	outPath := outputPath(o.output, inputURL, live)
	ffmpeg, ffErr := mux.FindFFmpeg(o.ffmpegPath)
	if !o.noMux && ffErr != nil {
		return fmt.Errorf("ffmpeg not found (needed for muxing; pass -ffmpeg <path>, or -no-mux to skip): %w", ffErr)
	}
	// Everything this download writes before the mux goes into one folder. A
	// download with 2000 segments then leaves one entry in the output directory
	// instead of a part file for every segment in flight, and after a Ctrl-C
	// there is one folder to resume from. The folder is deleted once the mux
	// succeeds.
	tempDir := engine.TempDir(outPath, o.tempDir)
	adoptOldTempFiles(outPath, tempDir)
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return err
	}

	interruptHandler(live, stopLive, cancel)

	prog, stopProg := j.progress(live)
	if j.prog == nil {
		prog.SetName(filepath.Base(outPath))
	}

	cfg := engine.Config{
		Client: client, Threads: threadCeiling, Keys: engine.NewKeyring(keys), BBTSKey: bbtsKey, AdFilters: adFilters,
		LiveLimit: o.liveLimit, Progress: prog, Verbose: logv, Stop: stopLive,
		Warn:      func(format string, args ...any) { prog.Log(fmt.Sprintf(format, args...)) },
		FromStart: o.liveFromStart,
	}

	type done struct {
		st     *manifest.Stream
		path   string
		failed bool // a subtitle whose download failed; skipped, and the run goes on
	}
	var results []done
	for _, st := range selected {
		ext := source.RawExt(st)
		path := engine.TempStreamPath(tempDir, st, ext)
		if ext == ".mp4" {
			// Older downloads key their checkpoint and part files to the .mp4 path.
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				path += ".track"
			} else if err != nil {
				return err
			}
		}
		results = append(results, done{st: st, path: path})
	}
	// How the streams are scheduled. Small segments (subtitles: thousands of tiny
	// segments, a few bytes each) are bound by latency, the time one request
	// takes to come back. Large segments (video) are bound by bandwidth. With
	// only a few streams running at once, the many tiny subtitle streams run in
	// batches, one after another, and their round trips add up after the video
	// is done: a 5 to 6 second tail on a 41 minute asset. So run many streams at
	// the same time, but cap each subtitle stream at a few workers. A handful of
	// workers hides the latency, and the cap keeps the total number of requests
	// in flight bounded (streamPar times the workers per stream) even with 25
	// subtitle tracks and a big -t.
	const subWorkerCap = 16
	streamPar := 1
	if o.multiTracks {
		streamPar = len(results)
		if streamPar < 4 {
			streamPar = 4
		} else if streamPar > 16 {
			streamPar = 16
		}
	}

	// Mux while downloading: ffmpeg starts now and takes the tracks over
	// loopback as their segments commit, so the mux is all but done when the
	// download is. It needs every track running at once, or a track that
	// waits its turn would hold ffmpeg, and the one ahead of it, until it
	// starts. Subtitles are converted after the download, a resume has
	// already written part of the output, and a live recording is open
	// ended; those keep the mux for the end.
	var streamer *mux.Streamer
	// -strict-duration looks at the finished video before anything is muxed.
	streamable := !o.noMux && !o.strictDuration && streamPar >= len(results) && !live
	for _, r := range results {
		if r.st.Type == manifest.Subtitles || engine.Resuming(r.path) || engine.WholeFile(r.st) {
			streamable = false
		}
	}
	// Subtitle files handed in with -sub-import. They are the caller's files:
	// muxed, never cleaned up.
	var imports []mux.Input
	if !o.noMux && !o.subExternal {
		imports = importedSubs(o.subImport, j.warn)
	}
	if streamable {
		var plan []mux.Input
		for _, r := range results {
			plan = append(plan, mux.Input{Path: r.path, Type: r.st.Type, Language: r.st.Language,
				Name: r.st.Name, Default: r.st.Default, Codecs: r.st.Codecs})
		}
		if s, err := mux.StartStream(ffmpeg, plan, outPath, imports...); err != nil {
			logv("mux: not streaming (%v); muxing after the download", err)
		} else {
			streamer = s
		}
	}

	in := source.NewLive(kind, client, keys, selected)
	in.Reload = resolve
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(streamPar)
	tDownload := time.Now()
	for i := range results {
		r := &results[i]
		stCfg := cfg // a copy per stream (Client and Progress pointers are shared)
		if r.st.Type == manifest.Subtitles && (stCfg.Threads == 0 || stCfg.Threads > subWorkerCap) {
			stCfg.Threads = subWorkerCap
		}
		if streamer != nil {
			stCfg.Tee = streamer.Writer(i)
		}
		g.Go(func() error {
			var refresh engine.RefreshFunc
			if r.st.Live {
				refresh = in.Refresh(r.st.ID, logv)
			}
			if err := engine.DownloadStream(gctx, stCfg, r.st, r.path, refresh); err != nil {
				// Subtitles are optional. A broken track (Disney+ ships dummy
				// placeholder subtitle tracks, and some CDNs answer 404 for a
				// language) must not ruin a finished video and audio download, so
				// skip it with a warning. A video or audio failure is still fatal,
				// because there is no output without them.
				if r.st.Type == manifest.Subtitles {
					r.failed = true
					j.warn("subtitle %s failed to download (%v); skipping it", r.st.ID, err)
					return nil
				}
				return fmt.Errorf("stream %s: %w", r.st.ID, err)
			}
			return nil
		})
	}
	err = g.Wait()
	logv("phase download: %s (%d streams)", time.Since(tDownload).Round(time.Millisecond), len(results))
	tFinalize := time.Now()
	stopProg()
	if err != nil {
		if streamer != nil {
			streamer.Abort()
		}
		return err
	}

	// Subtitles: convert the raw payloads into srt or vtt files.
	var muxInputs []mux.Input
	var sidecars []string             // -sub-external: files written next to the output
	wentExternal := map[string]bool{} // raw paths whose subtitle became a sidecar file
	subSidecars := map[string]bool{}  // sidecar paths already taken (no two tracks share a name)
	keepRaw := map[string]bool{}      // a failed conversion or move keeps its raw file for recovery
	for _, r := range results {
		if r.failed {
			continue // a subtitle that failed to download; already warned about
		}
		if r.st.Type != manifest.Subtitles {
			muxInputs = append(muxInputs, mux.Input{
				Path: r.path, Type: r.st.Type, Language: r.st.Language,
				Name: r.st.Name, Default: r.st.Default, Codecs: r.st.Codecs,
			})
			continue
		}
		subPath, err := convertSubtitle(r.path, o.subFormat, ffmpeg)
		if errors.Is(err, errBlankSubtitle) {
			j.say("subtitle %s is empty at the source; skipped", r.st.ID)
			continue
		}
		if err != nil {
			keepRaw[r.path] = true
			j.warn("subtitle %s conversion failed (%v); keeping raw file %s", r.st.ID, err, r.path)
			continue
		}
		if o.subExternal {
			sidecar := sidecarSubPath(outPath, r.st, o.subFormat, subSidecars)
			subSidecars[sidecar] = true
			if err := moveFile(subPath, sidecar); err != nil {
				keepRaw[r.path] = true
				j.warn("could not place sidecar subtitle (%v); keeping %s", err, subPath)
				continue
			}
			sidecars = append(sidecars, sidecar)
			wentExternal[r.path] = true
			if !o.keepTemp {
				os.Remove(r.path) // the sidecar replaces the raw payload
			}
			j.say("subtitle: %s", sidecar)
			continue
		}
		muxInputs = append(muxInputs, mux.Input{
			Path: subPath, Type: manifest.Subtitles, Language: r.st.Language,
			Name: r.st.Name, Label: r.st.Label, Default: r.st.Default,
		})
	}
	logv("phase subtitle-convert: %s", time.Since(tFinalize).Round(time.Millisecond))

	if o.strictDuration && !live {
		for _, r := range results {
			if r.failed || r.st.Type != manifest.Video {
				continue
			}
			n, skipped, err := engine.TimeGaps(r.path, strictGap)
			if err != nil {
				return err
			}
			// A marked discontinuity may jump on purpose (a stitched break).
			// ponytail: allowed by count, not by position; pass the offsets
			// down if a source ever has both kinds.
			marked := 0
			for _, seg := range r.st.Segments {
				if seg.Discontinuity {
					marked++
				}
			}
			if n > marked {
				return fmt.Errorf("-strict-duration: %d jumps in the video timeline, %s skipped in total; raw stream files kept in %s",
					n, skipped.Round(time.Second), tempDir)
			}
		}
	}
	if o.noMux {
		for i := range results {
			r := &results[i]
			if strings.HasSuffix(r.path, ".mp4.track") {
				final := strings.TrimSuffix(r.path, ".track")
				if err := os.Rename(r.path, final); err != nil {
					return err
				}
				r.path = final
			}
		}
		j.say("%s (raw streams kept):", ui.Paint(ui.Green, "done"))
		for _, r := range results {
			if !wentExternal[r.path] {
				j.say("  %s", r.path)
			}
		}
		for _, s := range sidecars {
			j.say("  %s", s)
		}
		return nil
	}

	// Nothing to mux (for example subtitles only with -sub-external). The
	// sidecar files are already written, so finish without running ffmpeg.
	if len(muxInputs) == 0 {
		if len(sidecars) == 0 {
			return fmt.Errorf("no streams selected to write")
		}
		if !o.keepTemp {
			cleanupTempDir(tempDir, keepRaw)
		}
		j.say("%s (subtitles only)", ui.Paint(ui.Green, "done"))
		return nil
	}

	tMux := time.Now()
	muxed := false
	if streamer != nil {
		if err := streamer.Finish(); err != nil {
			logv("mux: the streamed mux failed (%v); muxing from the raw files", err)
		} else {
			muxed = true
			logv("phase mux: %s (%d inputs, streamed)", time.Since(tMux).Round(time.Millisecond), len(muxInputs))
		}
	}
	if !muxed {
		for i := range muxInputs {
			clean, err := engine.CleanFakeWebP(muxInputs[i].Path)
			if err != nil {
				return err
			}
			if clean != "" {
				logv("mux: %s carries fake WebP headers; muxing a cleaned copy", filepath.Base(muxInputs[i].Path))
				muxInputs[i].Path = clean
			}
		}
		// Imported subtitles sit after the video and audio and ahead of the
		// manifest's own subtitles, which makes the first of them the default.
		at := len(muxInputs)
		for i, in := range muxInputs {
			if in.Type == manifest.Subtitles {
				at = i
				break
			}
		}
		withSubs := append(append(append([]mux.Input(nil), muxInputs[:at]...), imports...), muxInputs[at:]...)
		muxWarning, err := mux.Mux(ffmpeg, withSubs, outPath)
		if err != nil && len(imports) > 0 {
			// A subtitle file ffmpeg cannot read must not cost the download.
			j.warn("mux failed with the imported subtitles (%v); muxing without them", err)
			muxWarning, err = mux.Mux(ffmpeg, muxInputs, outPath)
		}
		if err != nil {
			j.warn("mux failed; raw stream files kept in %s", tempDir)
			return err
		}
		if muxWarning != "" {
			j.warn("%s", muxWarning)
		}
		logv("phase mux: %s (%d inputs)", time.Since(tMux).Round(time.Millisecond), len(muxInputs))
	}
	if !o.keepTemp {
		cleanupTempDir(tempDir, keepRaw)
	}
	j.say("%s %s%s", ui.Paint(ui.Green, "done:"), outPath, j.summary(prog, outPath))
	return nil
}

// summary returns the " (size, elapsed at speed)" suffix of a "done" line. A
// playlist's shared Progress mixes several titles, so playlist entries get no
// suffix.
func (j job) summary(prog *engine.Progress, outPath string) string {
	if j.prog != nil {
		return ""
	}
	size := int64(-1)
	if fi, err := os.Stat(outPath); err == nil {
		size = fi.Size()
	}
	return " (" + prog.Summary(size) + ")"
}

// adoptOldTempFiles moves the temp files an older m314dl left next to the
// output (movie.m314dl-video-1.mp4, its .part files and its checkpoint) into
// the download's folder, so a download started before the folder existed
// still resumes after an upgrade. An old name was the folder's name, a dash
// and today's file name, so cutting that prefix off is the whole rename.
func adoptOldTempFiles(outPath, tempDir string) {
	dir := filepath.Dir(outPath)
	prefix := strings.TrimSuffix(filepath.Base(outPath), filepath.Ext(outPath)) + ".m314dl-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) {
			continue
		}
		if os.MkdirAll(tempDir, 0o755) != nil {
			return
		}
		moveFile(filepath.Join(dir, name), filepath.Join(tempDir, strings.TrimPrefix(name, prefix)))
	}
}

// moveFile renames src to dst. A rename cannot cross filesystems (-temp-dir on
// another disk than -o), so when it fails the file is copied into dst's folder
// under a temporary name, flushed to disk, renamed into place, and only then
// is src removed. Any failure keeps src and leaves nothing at dst.
func moveFile(src, dst string) error {
	if rename(src, dst) == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	tmp := dst + ".copying"
	out, err := os.Create(tmp)
	if err != nil {
		in.Close()
		return err
	}
	_, err = io.Copy(out, in)
	in.Close()
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	os.Remove(src) // dst is whole; a leftover src only costs space
	return nil
}

// rename is os.Rename; a test swaps it to act out a rename across disks.
var rename = os.Rename

// cleanupTempDir empties a finished download's folder and removes it. The
// folder is this download's alone, so everything in it goes: the raw streams,
// and the part files and checkpoint of a subtitle that failed and was skipped.
// Only a raw subtitle whose conversion failed stays, with the folder, because
// the warning promised that file can be recovered.
func cleanupTempDir(dir string, keep map[string]bool) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if p := filepath.Join(dir, e.Name()); !keep[p] {
			os.RemoveAll(p)
		}
	}
	os.Remove(dir)
}

// interruptHandler makes the first Ctrl-C or SIGTERM stop the download
// cleanly: a live recording finishes up (stopLive is closed), and a VOD
// download cancels so the next run can resume. A second signal aborts at
// once. The handler is installed once per process: a playlist installs it for
// the whole batch, and the calls from its entries do nothing.
func interruptHandler(live bool, stopLive chan struct{}, cancel context.CancelFunc) {
	interruptOnce.Do(func() { installInterruptHandler(live, stopLive, cancel) })
}

var interruptOnce sync.Once

func installInterruptHandler(live bool, stopLive chan struct{}, cancel context.CancelFunc) {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		if live {
			// live: stop looking for new segments, finish the ones in flight, and
			// mux what we have
			fmt.Fprintln(os.Stderr, "\n"+ui.Paint(ui.Yellow, "interrupt: finishing recording (press again to abort)"))
			close(stopLive)
		} else {
			// VOD: cancel now; the saved resume state lets the next run carry on
			fmt.Fprintln(os.Stderr, "\n"+ui.Paint(ui.Yellow, "interrupt: stopping (rerun the same command to resume)"))
			cancel()
		}
		<-sigCh
		fmt.Fprintln(os.Stderr, ui.Paint(ui.Red, "aborted"))
		cancel()
		os.Exit(130)
	}()
}

// serveLiveTS restreams a live MPEG-TS source. There is nothing to select: the
// source is one muxed transport stream, and an on-demand restart only loads
// the URL again.
func (j job) serveLiveTS(ctx context.Context, inputURL string, master *manifest.Master) error {
	o := j.o
	if o.serveIdle != 0 && o.serveIdle < serve.MinIdle {
		return fmt.Errorf("-serve-idle must be at least %s", serve.MinIdle)
	}
	resolve := func(ctx context.Context) ([]*manifest.Stream, error) {
		m, kind, err := source.LoadManifest(ctx, j.client, inputURL, j.logv)
		if err != nil {
			return nil, err
		}
		if kind != source.LiveTSKind {
			return nil, fmt.Errorf("the source changed from %s to %s", source.LiveTSKind, kind)
		}
		return []*manifest.Stream{source.LiveTSTrack(m)}, nil
	}
	return serve.Run(ctx, serve.Options{Addr: o.serve, Format: o.serveFormat, Transcode: o.serveTranscode, FFmpegPath: o.ffmpegPath, SpoolDir: o.spoolDir, Idle: o.serveIdle, DVR: o.serveDVR},
		j.client, source.LiveTSKind, []*manifest.Stream{source.LiveTSTrack(master)}, resolve, nil, nil, j.threads, j.logv)
}

// downloadFile writes a direct file straight to its output path. There is no
// stream selection, no temp file and no mux, because the bytes themselves are
// the result. -o is used as given (no container extension is forced). Without
// -o the name comes from the server or the URL, extension included.
func (j job) downloadFile(ctx context.Context, cancel context.CancelFunc, st *manifest.Stream) error {
	o := j.o
	outPath := o.output
	if outPath == "" {
		outPath = st.Name
	}
	size := "size unknown"
	if n := source.FileSize(st); n >= 0 {
		size = fmt.Sprintf("%d bytes", n)
	}
	if o.listOnly {
		fmt.Printf("file %s (%s)\n", st.Name, size)
		return nil
	}
	j.say("file: %s (%s)", outPath, size)
	interruptHandler(false, nil, cancel)
	// The output file is written in place, so only the chunks still in flight
	// need somewhere to live. They go in the same kind of folder a stream
	// download uses, and the folder is removed once the file is complete.
	tempDir := engine.TempDir(outPath, o.tempDir)
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return err
	}
	prog, stopProg := j.progress(false)
	if j.prog == nil {
		prog.SetName(filepath.Base(outPath))
	}
	// An MP4 grows under a .track name and takes its real name only once it is
	// whole, so nothing watching the folder picks up a half written file. The
	// checkpoint is keyed to the path being written, so a download that
	// started as .mp4 under an older build keeps that name to resume.
	writePath := outPath
	if filepath.Ext(outPath) == ".mp4" {
		if _, err := os.Stat(outPath); errors.Is(err, os.ErrNotExist) {
			writePath += ".track"
		} else if err != nil {
			return err
		}
	}
	// With -temp-dir the file grows in that folder beside its checkpoint, which
	// is rewritten four times a second, and moves to the output once whole. A
	// busy output disk then sees one file arrive. A download already under way
	// in place, or a finished file, stays where it is.
	if o.tempDir != "" && !engine.Resuming(writePath) {
		writePath = filepath.Join(tempDir, filepath.Base(writePath))
	}
	err := engine.DownloadFile(ctx, engine.Config{Client: j.client, Threads: j.threads, Progress: prog, Verbose: j.logv, PartDir: tempDir}, st, writePath)
	stopProg()
	if err != nil {
		return err
	}
	if writePath != outPath {
		if err := moveFile(writePath, outPath); err != nil {
			return err
		}
	}
	os.Remove(tempDir)
	j.say("%s %s%s", ui.Paint(ui.Green, "done:"), outPath, j.summary(prog, outPath))
	return nil
}

// sidecarSubPath builds "<output-basename>.<lang>.<fmt>" next to the output.
// When a language appears twice, the stream name or ID is added to tell the
// files apart.
func sidecarSubPath(outPath string, st *manifest.Stream, format string, used map[string]bool) string {
	base := strings.TrimSuffix(outPath, filepath.Ext(outPath))
	tag := st.Language
	if tag == "" {
		tag = "sub"
	}
	cand := fmt.Sprintf("%s.%s.%s", base, tag, format)
	if used[cand] {
		extra := st.Name
		if extra == "" {
			extra = st.ID
		}
		cand = fmt.Sprintf("%s.%s.%s.%s", base, tag, source.SanitizeTag(extra), format)
	}
	return cand
}

// startUpdateCheck starts a GitHub version check in the background, unless the
// check is disabled. It returns a channel that delivers the newer tag, or ""
// when there is none. When the check is off it returns nil.
func startUpdateCheck(o *options) <-chan string {
	if o.noUpdateCheck || os.Getenv("M314DL_NO_UPDATE_CHECK") != "" || version == "dev" {
		return nil // a source build has no version to compare, so every release would look newer
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	ch := make(chan string, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ch <- update.Check(ctx, version, dir)
	}()
	return ch
}

// selfUpdate is -u: replace this program's own file with the latest release.
func selfUpdate() error {
	if version == "dev" {
		return fmt.Errorf("-u: this is a source build with no release version to compare; update it from the source")
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe) // replace the real file, not a link to it
	}
	if err != nil {
		return fmt.Errorf("-u: cannot find this program's own file: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	latest, updated, err := update.Apply(ctx, version, exe, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	})
	if err != nil {
		return fmt.Errorf("-u: %w", err)
	}
	if !updated {
		fmt.Printf("m314dl %s is already the latest version\n", version)
		return nil
	}
	fmt.Printf("updated m314dl %s to %s (%s)\n", version, latest, exe)
	return nil
}

// noticeNow is the update notice for a run that ends at once: -version, or the
// usage text. A download hides the check behind its own work, and these have
// nothing to hide it behind, so they wait for it a little longer. That wait
// and the extra line are only for a person at a terminal. A script that asks
// for the version gets neither.
func noticeNow(o *options) {
	if term.IsTerminal(int(os.Stderr.Fd())) {
		printUpdateNotice(startUpdateCheck(o), time.Second)
	}
}

// printUpdateNotice prints the "new version" line if the check found one. It
// waits no longer than wait, so a slow network never holds up the exit. A
// check that has not finished in time reports on a later run instead.
func printUpdateNotice(ch <-chan string, wait time.Duration) {
	if ch == nil {
		return
	}
	select {
	case tag := <-ch:
		if tag != "" {
			fmt.Fprintf(os.Stderr, "\nA newer version %s is available (you have %s). Run \"m314dl -u\" to update, or get it from %s\n", tag, version, update.Page)
		}
	case <-time.After(wait):
	}
}

// readCurlSource reads the -curl value. "-" reads stdin, a path to an existing
// file reads that file, and anything else is taken as the curl command itself.
// So a shell heredoc, a saved file, or a string on the command line all work.
func readCurlSource(v string) (string, error) {
	if v == "-" {
		b, err := io.ReadAll(os.Stdin)
		return string(b), err
	}
	if b, err := os.ReadFile(v); err == nil {
		return string(b), nil
	}
	return v, nil
}

func outputPath(out, inputURL string, live bool) string {
	if out != "" {
		if filepath.Ext(out) == "" {
			out += ".mp4"
		}
		return out
	}
	name := "m314dl-output"
	if u, err := url.Parse(inputURL); err == nil {
		base := filepath.Base(u.Path)
		base = strings.TrimSuffix(base, filepath.Ext(base))
		if base != "" && base != "/" && base != "." {
			name = base
		}
	}
	if len(name) > 120 {
		name = name[:120]
	}
	if live {
		name += "-" + time.Now().Format("20060102-150405")
	}
	return name + ".mp4"
}

// convertSubtitle converts a raw subtitle stream file to srt or vtt.
func convertSubtitle(rawPath, format, ffmpeg string) (string, error) {
	b, err := os.ReadFile(rawPath)
	if err != nil {
		return "", err
	}
	outPath := strings.TrimSuffix(rawPath, ".rawsub") + "." + format
	kind := subs.Sniff(b)
	var cues []subs.Cue
	if kind == subs.KindFMP4 {
		cues, err = subs.ParseWVTT(b)
		if err == nil {
			if len(cues) == 0 {
				return "", errBlankSubtitle // only empty samples
			}
			return writeSubtitle(outPath, format, cues)
		}
		if !errors.Is(err, mp4.ErrTrackNotFound) {
			return "", fmt.Errorf("wvtt extraction: %w", err)
		}
		// stpp: the TTML documents sit inside the mdat box (the part of the
		// MP4 that holds the media data). Extract them here, because ffmpeg
		// has no TTML decoder.
		if mdat := subs.ExtractMdat(b); subs.IsTTMLPayload(mdat) {
			b = mdat
			kind = subs.KindTTML
		}
	}
	if kind == subs.KindFMP4 {
		if ffmpeg == "" {
			return "", errors.New("fMP4 subtitles need ffmpeg")
		}
		// The code above handles wvtt and TTML itself. Other subtitle codecs are
		// left to ffmpeg, which probes the content. Never rename the raw file
		// away, so it stays recoverable.
		if err := mux.ExtractSubtitle(ffmpeg, rawPath, outPath); err != nil {
			return "", err
		}
		return outPath, nil
	}
	cues, err = subs.Parse(b, kind)
	if err != nil {
		return "", err
	}
	if len(cues) == 0 && subs.Blank(b) {
		return "", errBlankSubtitle
	}
	return writeSubtitle(outPath, format, cues)
}

// errBlankSubtitle is a track the source sends with no cue in it at all, a
// placeholder: there is nothing to convert, and nothing to keep for recovery.
var errBlankSubtitle = errors.New("no cues at the source")

func writeSubtitle(outPath, format string, cues []subs.Cue) (string, error) {
	if len(cues) == 0 {
		return "", errors.New("no cues found")
	}
	cues = subs.Rebase(cues)
	if format == "vtt" {
		return outPath, subs.WriteVTT(outPath, cues)
	}
	return outPath, subs.WriteSRT(outPath, cues)
}

// strictGap is the longest forward step in the video's timestamps that
// -strict-duration lets pass.
const strictGap = 3 * time.Second

// importedSubs turns the -sub-import values into mux inputs. A file that is
// missing, empty or unreadable is skipped with a warning: a subtitle fetch
// that came back with nothing must not fail the download.
func importedSubs(vals []string, warn func(string, ...any)) []mux.Input {
	var ins []mux.Input
	for _, v := range vals {
		path, lang := v, ""
		// The last ":lang=", so a Windows drive letter stays in the path.
		if i := strings.LastIndex(v, ":lang="); i >= 0 {
			path, lang = v[:i], v[i+len(":lang="):]
		}
		fi, err := os.Stat(path)
		switch {
		case err != nil:
			warn("-sub-import %s: %v; skipping it", path, err)
			continue
		case fi.IsDir() || fi.Size() == 0:
			warn("-sub-import %s: not a file with content; skipping it", path)
			continue
		}
		if f, err := os.Open(path); err != nil {
			warn("-sub-import %s: %v; skipping it", path, err)
			continue
		} else {
			f.Close()
		}
		ins = append(ins, mux.Input{Path: path, Type: manifest.Subtitles, Language: lang})
	}
	return ins
}
