# m314dl: fast HLS and DASH downloader CLI

[![Downloads](https://img.shields.io/github/downloads/m314dev/m314dl/total)](https://github.com/m314dev/m314dl/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/m314dev/m314dl)](go.mod)
[![License: MIT](https://img.shields.io/github/license/m314dev/m314dl)](LICENSE)
[![Stars](https://img.shields.io/github/stars/m314dev/m314dl?style=flat)](https://github.com/m314dev/m314dl/stargazers)
[![Platforms](https://img.shields.io/badge/platforms-linux%20%7C%20macos%20%7C%20windows-5c7cfa)](#install)

<p align="center"><img src="docs/banner.svg" width="100%" alt="m314dl: a command-line HLS and DASH downloader that downloads, decrypts and muxes a stream in one pass. One Go binary, no mp4decrypt. HLS, DASH and Smooth Streaming; CENC and cbcs decrypted in flight; live recording; restream as HLS, TS or DASH."></p>

**A fast command-line HLS and DASH downloader in one Go binary.** m314dl is a
CLI tool that downloads `.m3u8` and `.mpd` streams, decrypts CENC and cbcs
content with keys you supply in the
same pass as the download (no `mp4decrypt`, no `shaka-packager` step), records
live streams, downloads IPTV M3U lists, and can re-serve a stream as live HLS,
MPEG-TS or DASH for other players.

```sh
m314dl -o out.mp4 https://example.com/master.m3u8            # download an HLS stream
m314dl -key KID:KEY -o out.mp4 https://example.com/video.mpd # download and decrypt a DASH stream
```

<img src="docs/demo.svg" width="100%" alt="m314dl in a terminal downloading and decrypting a DASH stream: the selected video, audio and subtitle tracks, a progress bar filling up with the percentage, segments done, size, speed, ETA and connections, then a done line with the output size, elapsed time and average speed">

If you use [N_m3u8DL-RE](https://github.com/nilaoda/N_m3u8DL-RE),
[vsd](https://github.com/clitic/vsd), `yt-dlp` or `ffmpeg` for this today,
m314dl is a single-binary alternative. It was faster than N_m3u8DL-RE and vsd in
every case of the [benchmark](#benchmarks) below.

## Contents

- [Install](#install)
- [Quick start](#quick-start)
- [What it does](#what-it-does)
- [Benchmarks](#benchmarks)
- [Responsible use](#responsible-use)
- [FAQ](#faq)
- [License](#license)
- [Documentation](docs/index.md)

## Install

Prebuilt binaries for Linux, macOS and Windows (amd64 and arm64, plus armv7 on
Linux) are on the [releases page](https://github.com/m314dev/m314dl/releases).
Or use a package manager:

```sh
# macOS and Linux (Homebrew)
brew install m314dev/tap/m314dl

# Windows (Scoop)
scoop bucket add m314dev https://github.com/m314dev/scoop-bucket
scoop install m314dl

# with a Go toolchain
go install github.com/m314dev/m314dl@latest
```

A binary you downloaded yourself updates in place with `m314dl -u`. An install
from a package manager updates through that.

m314dl needs `ffmpeg` to mux: on your PATH, next to the binary, or given with
`-ffmpeg <path>`. The Docker image already has it:

```sh
docker run --rm -v "$PWD:/data" ghcr.io/m314dev/m314dl -o out.mp4 https://example.com/master.m3u8
```

Files land in the current directory, which is what the `-v "$PWD:/data"` mount
does.

To build from source:

```sh
go build -o m314dl .
```

## Quick start

```sh
# best video, best audio per language and all subtitles into out.mp4
m314dl -o out.mp4 https://example.com/master.m3u8

# decrypt a CENC / cbcs DASH stream with a key you have (no mp4decrypt)
m314dl -key KID:KEY -o out.mp4 https://example.com/manifest.mpd

# save an encrypted stream as it is, no key needed, to decrypt later elsewhere
m314dl -no-decrypt -o out.mp4 https://example.com/manifest.mpd

# list streams
m314dl -list https://example.com/manifest.mpd

# pick streams: filters are regexes, colon-separated; for= picks from the matches
m314dl -sv 'res=1080' -sa 'lang=^en' -ss 'lang=en|de' -o out.mkv URL
m314dl -sv best -sa 'for=best2' URL

# record a live stream for 1 hour (or Ctrl-C any time; the file is still muxed)
m314dl -live-duration 1h -o show.mp4 https://example.com/live.m3u8

# scrape a page for the stream
m314dl -o video.mp4 https://example.com/watch/12345

# resume an interrupted VOD download: rerun the same command

# keep temp files on a scratch disk instead of beside the output
m314dl -temp-dir /mnt/scratch -o out.mp4 URL

# M3U playlist: number the entries, then download some of them into Movies/
m314dl -list playlist.m3u
m314dl -o Movies -group 'movies' -match 'batman' -t 1 playlist.m3u
# three titles at once, one connection each
m314dl -o Movies -pick 1-40 -titles 3 -t 1 playlist.m3u
```

Run `m314dl -h` for all flags.

## What it does

| | |
| --- | --- |
| Inputs | HLS (`.m3u8`, TS and fMP4), DASH (`.mpd`), Smooth Streaming (`.ism/Manifest`), plain files, IPTV M3U lists, web pages with a stream URL in them, copy-as-curl commands |
| Decryption | CENC, cbcs, cens and cbc1 (ISO/IEC 23001-7), HLS AES-128 and SAMPLE-AES, BBTS; all in process, per segment, while downloading. `-no-decrypt` saves the stream encrypted as received, no key needed |
| Live | records from the live edge or the whole DVR window, with a time limit, deduped across refreshes, and a clean stop on Ctrl-C |
| Output | MP4, MKV or any ffmpeg container; Dolby Vision kept (`dvh1` entry and `dvcC` box); subtitles muxed in or written as SRT/VTT sidecars |
| Resume | byte-exact resume after a clean exit or a hard kill; one temp folder per download |
| Serving | republish a stream as live HLS, MPEG-TS or DASH; a multi-channel worker and an RPC job server for running it unattended |
| Platforms | Linux, macOS, Windows (amd64, arm64, armv7 on Linux), Docker |

## Benchmarks

Wall-clock time to download, decrypt and mux a 5-minute 1080p stream (about
155 MB, 75 segments per track), served from localhost with a simulated 50 ms CDN
round trip. Best of 11 runs on a Windows Server 2022 machine (Core i9-9900K, 8
cores, 128 GB), all three tools at 16 threads, and every output was checked
with ffprobe to be the full length. Lower is better. m314dl v0.3.27, vsd 0.5.0,
N_m3u8DL-RE 0.6.0 (beta build of June 2026).

<img src="docs/bench.svg" width="100%" alt="Grouped bar chart of the five benchmark cases: m314dl takes 0.48 to 0.53 seconds, vsd 1.07 to 1.52 seconds, N_m3u8DL-RE 0.75 to 1.92 seconds, slowest on DASH CENC">

| Case | **m314dl** | vsd 0.5.0 | N_m3u8DL-RE 0.6.0 |
| --- | --- | --- | --- |
| HLS TS (VOD) | **0.50 s** | 1.07 s | 0.79 s |
| HLS fMP4 (VOD) | **0.53 s** | 1.13 s | 0.75 s |
| DASH clear (VOD) | **0.48 s** | 1.47 s | 1.08 s |
| DASH CENC (AES-CTR) | **0.50 s** | 1.51 s | 1.92 s |
| DASH cbcs (AES-CBC pattern) | **0.50 s** | 1.52 s | 1.44 s |

m314dl finishes in about half a second whatever the packaging, 0.3 s ahead
of N_m3u8DL-RE on clear content and 1 to 1.4 s ahead on encrypted DASH. The
download itself takes 0.3 s on this corpus, 75 segments at 16 in flight over
a 50 ms round trip, and that is close to the floor the latency sets. What the
rest of the time goes to is where the tools differ. m314dl muxes while it
downloads: ffmpeg starts first and takes the tracks over loopback as the
segments commit, so when the last one lands the file is written up to it and
only the trailer is left. It downloads the video and audio tracks at the same
time, decrypts each segment in memory as it arrives, and fetches the init
segment alongside the first media segments. N_m3u8DL-RE runs `mp4decrypt`
over the merged file afterwards (see
[How decryption works](docs/index.md#how-decryption-works)) and pays 0.9 s for it on CENC
and 0.4 s on cbcs.

The same three tools on a real stream over the Internet, the public Mux test
stream (Big Buck Bunny, 10 minutes, 1080p, 466 MB) on a 1 Gbit/s server line:

<img src="docs/bench-public.svg" width="100%" alt="Bar chart of one case: m314dl 4.83 seconds, vsd 6.82 seconds, N_m3u8DL-RE 5.74 seconds">

| Case | **m314dl** | vsd 0.5.0 | N_m3u8DL-RE 0.6.0 |
|---|---|---|---|
| Public HLS TS, 1080p, 10 min | **4.83 s** | 6.82 s | 5.74 s |

Here the CDN sets the pace and every tool is bound by the network for most of
its run; m314dl's output is already written when the last byte arrives. That
is the point of the local server above: on a real line the numbers mostly
measure the connection, and what the tools differ in is how well they hide
per-request latency, which the 50 ms round trip makes visible.

m314dl keeps 16 requests in flight by default and holds that, like
`--thread-count`, backing off only under real rate limiting and then climbing
straight back. `-t N` sets another count; `-t 0` lets it tune the number to
the network instead (AIMD, 4 to 64).

The corpus generator, the throttling server and the exact commands are in
[`bench/`](bench/). Run them on your own hardware rather than trusting a table
in someone's README.

Decryption alone runs at about 1.7 GB/s (CTR) and 2.0 GB/s (CBC) on one thread
(`go test -bench . ./internal/mp4/`), far above typical network bandwidth, and
every worker thread decrypts in parallel, so the network is the only bottleneck.
The parse and manifest-render benchmarks sit next to it:

```sh
go test ./internal/dash/ ./internal/hls/ ./internal/restream/ -run=^$ -bench=. -benchmem
M314_FIXTURES="$PWD/bench/fixtures" go test ./internal/mp4/ ./internal/engine/ -run=^$ -bench=.
```

## Documentation

The rest lives on the [documentation page](docs/index.md):

- [Why I built it](docs/index.md#why-i-built-it)
- [How decryption works](docs/index.md#how-decryption-works)
- [Features in detail](docs/index.md#features-in-detail)
- [Track selection](docs/index.md#track-selection)
- [Serving a live stream](docs/index.md#serving-a-live-stream) as HLS, MPEG-TS or DASH
- [Worker mode](docs/index.md#worker-mode)
- [RPC server](docs/index.md#rpc-server)

## Responsible use

m314dl decrypts only with keys you already have. Use it on streams you own or
have the right to download, and check the terms of the service and the law where
you live. Issues asking how to get keys for a particular service will be closed.

## FAQ

### How do I download an HLS (`.m3u8`) stream?

`m314dl -o out.mp4 https://host/master.m3u8`. It fetches the master playlist,
picks the best video, the best audio and all subtitles by default, downloads the
segments in parallel and muxes them to MP4 with ffmpeg.

### How do I download a DASH (`.mpd`) stream?

Same command with the MPD URL: `m314dl -o out.mp4 https://host/manifest.mpd`.
SegmentTemplate, SegmentTimeline, SegmentList, SegmentBase and multi-period
manifests all work.

### How do I decrypt a CENC-encrypted stream without mp4decrypt?

Pass the content key: `m314dl -key KID:KEY -o out.mp4 https://host/manifest.mpd`.
Decryption (`cenc` AES-CTR and the `cbcs` AES-CBC pattern) runs in process, per
fragment, while the stream downloads. There's no `mp4decrypt` or
`shaka-packager` step. m314dl doesn't do the license or CDM handshake, so the key
has to come from you.

### How do I download an encrypted stream without decrypting it?

Add `-no-decrypt`: `m314dl -no-decrypt -o out.mp4 https://host/manifest.mpd`.
No key is needed. The segments and the init are saved exactly as the source
serves them, protection boxes (`pssh`, `tenc`, `senc`) included, so the output
keeps the original encryption and can be decrypted later with any tool you
like. `-no-mux` keeps the raw stream files instead of running ffmpeg over them.

### How do I record a live stream?

`m314dl -live-duration 1h -o show.mp4 https://host/live.m3u8`. Recording starts
at the live edge. Press Ctrl-C at any point and the file is still finalized and
muxed.

### How do I resume an interrupted download?

Run the same command again. The download's temp folder, `<name>.m314dl/` next
to the output, holds the finished segments and a checkpoint, and the rerun
continues from there byte for byte. The folder is removed once the file is
muxed.

### Does m314dl need ffmpeg?

Only to mux the final file. Downloading, decrypting and converting subtitles to
SRT or VTT happen in m314dl itself. `-no-mux` keeps the raw stream files and
skips ffmpeg entirely.

### Does it work on Windows?

Yes. Releases include Windows amd64 and arm64 builds, and `scoop install m314dl`
installs it. Colored output uses the console's virtual terminal mode, which
Windows 10 and later support.

### Can it download an IPTV M3U list?

Yes. Give it the list (a URL or a local file) and each entry becomes its own
download under `<dir>/<group-title>/<title>.<ext>`. `-list` numbers the entries,
and `-pick`, `-group` and `-match` choose which to download. Live channels are
skipped; see [Features in detail](docs/index.md#formats-and-protocols).

### Is it faster than N_m3u8DL-RE or vsd?

On the benchmark above, yes, for HLS, DASH and encrypted content. The code to
run it yourself is in [`bench/`](bench/).

## License

MIT. See [LICENSE](LICENSE).
