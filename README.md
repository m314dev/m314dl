# m314dl: fast HLS and DASH downloader CLI

<p align="center"><img src="docs/banner.svg" width="100%" alt="m314dl: a command-line HLS and DASH downloader that downloads, decrypts and muxes a stream in one pass. One Go binary, no mp4decrypt. HLS, DASH and Smooth Streaming; CENC and cbcs decrypted in flight; live recording; restream as HLS, TS or DASH."></p>

**A fast command-line HLS and DASH downloader in one Go binary.** m314dl is a
CLI tool that downloads `.m3u8` and `.mpd` streams, decrypts CENC and cbcs
content with keys you supply in the
same pass as the download (no `mp4decrypt`, no `shaka-packager` step), records
live streams, downloads IPTV M3U lists, and can re-serve a stream as live HLS,
MPEG-TS or DASH for other players.

[![Latest release](https://img.shields.io/github/v/release/m314dev/m314dl?label=release)](https://github.com/m314dev/m314dl/releases)
[![Downloads](https://img.shields.io/github/downloads/m314dev/m314dl/total)](https://github.com/m314dev/m314dl/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/m314dev/m314dl)](go.mod)
[![License: MIT](https://img.shields.io/github/license/m314dev/m314dl)](LICENSE)
[![Stars](https://img.shields.io/github/stars/m314dev/m314dl?style=flat)](https://github.com/m314dev/m314dl/stargazers)
[![Platforms](https://img.shields.io/badge/platforms-linux%20%7C%20macos%20%7C%20windows-5c7cfa)](#install)
[![Homebrew](https://img.shields.io/badge/brew-m314dev%2Ftap-f9a03f?logo=homebrew&logoColor=white)](#install)
[![Scoop](https://img.shields.io/badge/scoop-m314dev%2Fbucket-4f9bd9)](#install)
[![Docker](https://img.shields.io/badge/docker-ghcr.io%2Fm314dev%2Fm314dl-2496ed?logo=docker&logoColor=white)](#install)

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
- [Why I built it](#why-i-built-it)
- [Benchmarks](#benchmarks)
- [How decryption works](#how-decryption-works)
- [Responsible use](#responsible-use)
- [Features in detail](#features-in-detail)
- [Usage](#usage)
- [Track selection](#track-selection)
- [Serving a live stream](#serving-a-live-stream)
- [Worker mode](#worker-mode)
- [RPC server](#rpc-server)
- [FAQ](#faq)
- [Tests](#tests)
- [License](#license)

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
# download an HLS or DASH stream (best video, best audio per language, all subs)
m314dl -o out.mp4 https://example.com/master.m3u8
m314dl -o out.mp4 https://example.com/manifest.mpd

# decrypt a CENC / cbcs DASH stream with a key you have (no mp4decrypt)
m314dl -key KID:KEY -o out.mp4 https://example.com/manifest.mpd

# list the streams in a manifest
m314dl -list https://example.com/manifest.mpd

# record a live stream for an hour (Ctrl-C any time and the file is still muxed)
m314dl -live-duration 1h -o show.mp4 https://example.com/live.m3u8

# serve what you download as a live HLS, TS or DASH endpoint
m314dl -serve :8314 https://example.com/master.m3u8
```

Run `m314dl -h` for the full flag list.

## What it does

| | |
|---|---|
| Inputs | HLS (`.m3u8`, TS and fMP4), DASH (`.mpd`), Smooth Streaming (`.ism/Manifest`), plain files, IPTV M3U lists, web pages with a stream URL in them, copy-as-curl commands |
| Decryption | CENC, cbcs, cens and cbc1 (ISO/IEC 23001-7), HLS AES-128 and SAMPLE-AES, BBTS; all in process, per segment, while downloading |
| Live | records from the live edge or the whole DVR window, with a time limit, deduped across refreshes, and a clean stop on Ctrl-C |
| Output | MP4, MKV or any ffmpeg container; Dolby Vision kept (`dvh1` entry and `dvcC` box); subtitles muxed in or written as SRT/VTT sidecars |
| Resume | byte-exact resume after a clean exit or a hard kill; one temp folder per download |
| Serving | republish a stream as live HLS, MPEG-TS or DASH; a multi-channel worker and an RPC job server for running it unattended |
| Platforms | Linux, macOS, Windows (amd64, arm64, armv7 on Linux), Docker |

## Why I built it

For about a year my go-to tool was
[N_m3u8DL-RE](https://github.com/nilaoda/N_m3u8DL-RE). It's excellent, and it's
what got me far enough into this space to write my own downloader, so credit
where it's due.

I started m314dl because none of the tools I tried did everything I needed at
once: download and decrypt in one pass, run as a server, and re-serve a live
stream, all from one static binary. If your needs are simpler, N_m3u8DL-RE is
still a great pick.

## Benchmarks

Wall-clock time to download, decrypt and mux a 5-minute 1080p stream (about
155 MB, 75 segments per track), served from localhost with a simulated 50 ms CDN
round trip. Best of 11 runs on a Windows Server 2022 machine (Core i9-9900K, 8
cores, 128 GB), all three tools at 16 threads, and every output was checked
with ffprobe to be the full length. Lower is better. m314dl v0.3.27, vsd 0.5.0,
N_m3u8DL-RE 0.6.0 (beta build of June 2026).

<img src="docs/bench.svg" width="100%" alt="Grouped bar chart of the five benchmark cases: m314dl takes 0.48 to 0.53 seconds, vsd 1.07 to 1.52 seconds, N_m3u8DL-RE 0.75 to 1.92 seconds, slowest on DASH CENC">

| Case | **m314dl** | vsd 0.5.0 | N_m3u8DL-RE 0.6.0 |
|---|---|---|---|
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
[How decryption works](#how-decryption-works)) and pays 0.9 s for it on CENC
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

## How decryption works

Most tools decrypt after the fact: they download the whole encrypted file, then
run `mp4decrypt` or `shaka-packager` over it. m314dl decrypts each fragment in
the download worker, in RAM, as soon as it arrives, in the same place it handles
AES-128. There is no encrypted temp file, no second pass over the data and no
subprocess per segment. Decryption runs on every thread at once and overlaps
with network I/O, which is why the encrypted rows in the benchmark are flat.

The schemes are `cenc` (AES-CTR), `cbcs` (AES-CBC with the crypt/skip pattern
and a constant IV), `cens` and `cbc1`, implemented from the ISO/IEC 23001-7
boxes (`tenc`, `senc`, `saiz`/`saio`, `trun`). The output is checked byte for
byte against `mp4decrypt`, and by hermetic round-trip tests.

You supply the content key. m314dl has no Widevine or PlayReady CDM and does no
license handshake; the default download paths of vsd and N_m3u8DL-RE don't
either.

```sh
# KID:KEY in hex (dashes in the KID are optional); repeat -key for multi-key manifests
m314dl -key 00112233445566778899aabbccddeeff:0123456789abcdef0123456789abcdef \
       -o out.mp4 https://example.com/manifest.mpd
```

TLS verification is on by default. Only an explicit `-insecure` turns it off.

## Responsible use

m314dl decrypts only with keys you already have. Use it on streams you own or
have the right to download, and check the terms of the service and the law where
you live. Issues asking how to get keys for a particular service will be closed.

## Features in detail

### Formats and protocols

- HLS, TS and fMP4: master and media playlists, rendition groups (`AUDIO=` and
  `SUBTITLES=` are honored, so the best audio is the one that belongs to the
  chosen variant), byte ranges, `EXT-X-MAP` changes mid-stream, AES-128 decrypted
  in process (`data:` key URIs work), and audio-only variant detection.
- DASH: SegmentTemplate (`$Number$` and `$Time$`, with `%0Nd`), SegmentTimeline
  (including negative `@r`), SegmentList, SegmentBase (split into subsegments by
  their `sidx`, so a whole on-demand file never sits in RAM), multi-period
  manifests merged with discontinuity markers, namespace-agnostic lenient XML,
  and `cenc:default_KID`.
- Smooth Streaming (MSS): `.ism/Manifest` for VOD and live, `{bitrate}` and
  `{start time}` URL templates, `<c t d r>` timelines, H.264 and AAC. The
  presentation ships no init segments, so m314dl builds them from
  `CodecPrivateData`. PIFF fragments are normalized for players, and the
  PlayReady KID is read from the `ProtectionHeader` so `-key` can decrypt it.
- Plain files: point it at a direct file URL (`.mp4`, `.mkv`, `.zip`, anything)
  and it downloads over many byte-range connections at once, like aria2c, with
  the same resume and retry. It falls back to one connection when the server
  doesn't do ranges.
- M3U playlists, from a URL or a local file: each `#EXTINF` entry downloads as
  its own title to `<-o dir>/<group-title>/<title>.<ext>`, one after another.
  Choose entries with `-list`, `-pick 3,7-12`, `-group REGEX` or `-match REGEX`.
  Live channels are skipped, and so are titles that already finished when you
  rerun. `-titles N` downloads N titles at once under one combined progress
  line.

### Decryption

`cenc`, `cbcs`, `cens` and `cbc1` are decrypted natively, per fragment and in
memory, with output identical to the reference tools. HLS SAMPLE-AES (AAC and
H.264) works too when you supply the key.

### Download engine

- VOD and live share one pipeline: a feeder, a worker pool and an ordered
  writer. Segments stream to disk (one part file per in-flight segment, decrypted
  and appended in order), so peak memory is about one segment rather than one
  per thread, even when segments are huge.
- Each download stages its files in one folder beside the output,
  `<name>.m314dl/`: the raw stream files, one part file per in-flight segment
  and the resume checkpoint. The folder goes away once the mux succeeds and
  stays when the download is interrupted, so a rerun resumes from it and the
  output directory never fills with part files. `-temp-dir DIR` puts the folder
  under DIR instead (a scratch disk, say); its name then carries a hash of the
  output path, so same-named outputs in different directories don't share one.
- 16 requests in flight by default, backing off on 429 and 5xx and honoring
  `Retry-After`. `-t N` pins another count; `-t 0` tunes the number to the
  network instead (AIMD, 4 to 64).
- The selected tracks download at the same time, each with its own requests
  in flight; `-mt=false` takes them one after the other.
- The mux runs while the download does. ffmpeg starts first and takes each
  track over a loopback connection as its segments commit, so the output is
  written up to the last segment the moment it lands and only the trailer is
  left. The raw stream files are still written beside it: if ffmpeg fails on
  the way, the run muxes from them afterwards. Subtitles are converted after
  the download, so a run that muxes them in keeps the mux for the end, as does
  a resumed download.
- Every request in flight gets its own TCP connection over HTTP/1.1. If a CDN
  offers HTTP/2, Go multiplexes all concurrent segments onto one connection,
  and a single flow can't fill a real network's pipe because RTT and packet loss
  cap it. N_m3u8DL-RE, aria2 and yt-dlp open many connections for the same
  reason.
- Resume works after a hard kill as well as a clean exit. Segments stream to
  part files with HTTP byte-range resume and the checkpoint is written every
  quarter second, so an interrupted VOD download continues byte-exact and loses
  at most the segments of that moment. A failed segment is never silently
  skipped.
- Retries use exponential backoff with jitter and also cover failures halfway
  through a response body. They look at the status: 404 fails fast, 5xx and 429
  retry.
- A source track with one damaged frame (a TS packet the origin lost) makes
  ffmpeg stop the mux after writing most of the file. When that happens the
  mux runs once more with the corrupt packets dropped, and a warning says so;
  a few milliseconds of audio go missing instead of the whole title.

### Live

- Recording works for HLS and DASH. It starts at the live edge
  (`-live-from-start` takes the whole DVR window), retries failed refreshes
  forever, and dedupes segments across refreshes with a bounded set, so a 24/7
  channel doesn't grow without limit. `-live-duration` sets a limit, and Ctrl-C
  stops the recording cleanly and muxes what you have.
- A signed link that expires is renewed. IPTV panels and signed CDNs answer
  the input URL with a redirect to a link that lives for seconds or minutes;
  when a refresh is refused (401, 403, 404, 410), m314dl asks the input URL
  for a new link and reads it in the same tick, so the recording or restream
  carries on. A provider that refuses the new link as well is left alone for
  a growing pause, 5 seconds up to a minute, before the next ask.
- `-ad-keyword` skips ad segments by regex, on live refreshes too.

### Subtitles

WebVTT (deduped across concatenated segments, with each HLS segment's
`X-TIMESTAMP-MAP` applied so cues line up with the video even when its clock
does not start at zero), TTML to SRT (a lenient regex parser that copes with
non-compliant XML), and native fMP4 `wvtt` and `stpp` extraction. `wvtt` timing comes from the MP4 sample metadata, including empty
gaps and cues split across samples. SRT and VTT conversion doesn't need FFmpeg.
Subtitles are muxed with ISO 639-2 language tags, or written as separate files
with `-sub-external`. If a conversion fails, the raw subtitle file is kept so you
can recover it, even after the video and audio muxed fine and without
`-keep-temp`.

### Input and scraping

- Input can be an HTTP(S) URL, as the first or the last argument; a local
  `.m3u8` or `.mpd` file or `file://` path, for manifests that are signed per
  request and never published; or a web page to scrape.
- Given a web page, it looks for `.m3u8` and `.mpd` URLs, including ones in
  inline JSON and one level of iframe.
- `-curl` takes a browser's "Copy as cURL" and pulls out the URL and all the
  headers, so you don't type each `-H` by hand. Pass it as a file or on stdin,
  because the shell mangles the quotes in a browser's curl command when it's
  inline:
  ```sh
  m314dl -curl - -o out.mp4 <<'CURL'
  curl 'https://host/master.m3u8' -H 'referer: https://site/' -H 'user-agent: …'
  CURL
  ```

### Terminal output, networking and operations

- On a terminal the status line shows a progress bar, segments done, size so
  far with the projected total, speed, ETA, connections in flight and the file
  name, in color: progress cyan, speed green, ETA and warnings yellow, errors
  red. A final line gives the output size, elapsed time and average speed.
  `-no-color` or `NO_COLOR=1` keeps it plain.
- Plays well with scripts: plain progress lines when stderr isn't a terminal (no
  ANSI codes in your logs), real exit codes, and quiet, machine-readable output.
- Custom headers (sent verbatim), Netscape `cookies.txt`, and HTTP or SOCKS
  proxies with auth.
- Once a day it checks GitHub for a newer release and prints a one-line notice
  if you're behind. The check never blocks a download. `-no-update-check` or
  `M314DL_NO_UPDATE_CHECK=1` turns it off.

## Usage

```sh
# best video, best audio per language and all subtitles into out.mp4
m314dl -o out.mp4 https://example.com/master.m3u8

# decrypt a CENC / cbcs DASH stream with a key you have (no mp4decrypt)
m314dl -key KID:KEY -o out.mp4 https://example.com/manifest.mpd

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

## Track selection

`-sv`, `-sa` and `-ss` accept:

| Value | Meaning |
|---|---|
| `best`, `worst`, `all`, `best3` | position in the sorted list |
| `key=regex[:key=regex...]` | filter; keeps every match |
| `key!=regex` | keep streams that don't match (RE2 has no negative lookahead, so this is how you write a deny-list) |
| `...:for=bestN` | take the N best of the filtered set |
| `none` | drop this type |

Regex keys: `id`, `lang`, `name`, `codecs`, `res`, `range`, `channel`.
Numeric keys: `bwmin`/`bwmax` (kbps), `hmin`/`hmax`/`wmin`/`wmax` (pixels),
`segsmin`/`segsmax` (segment count), `plistdurmin`/`plistdurmax` (seconds, or
`20m`).

A numeric filter lets a stream through when the value is unknown. That way
`segsmin` and `plistdurmin` drop short ad and bumper periods in DASH without
touching HLS tracks whose length isn't known yet. If a height or width bound
excludes every rendition, m314dl falls back to the nearest one, so a quality
preference never takes a channel off the air. Video sorts by height, then
bandwidth; audio by the default flag, then channels, then bandwidth.

```sh
# drop 1-segment SSAI bumpers, keep 720p-or-better AVC content
m314dl -sv 'segsmin=2:plistdurmin=20m:res=x720$:codecs=avc1|avc3:for=best' URL
# drop two mislabeled subtitle tracks by id (a deny-list through negation)
m314dl -ss 'id!=^(a|b)$:for=all' URL
```

## Serving a live stream

Instead of writing a file, m314dl can publish what it downloads as a live stream
over HTTP. You can pull one feed and serve it to many viewers, or make a live
recording watchable while it records. Given a key, the served copy is decrypted.

```bash
# pull a stream and serve it as live HLS
m314dl -serve :8314 https://example.com/master.m3u8
# → http://localhost:8314/live.m3u8

# decrypt with your key and serve the clear copy
m314dl -serve :8314 -key KID:KEY https://example.com/manifest.mpd

# serve one continuous MPEG-TS instead (VLC, set-top boxes)
m314dl -serve :8314 -serve-format ts https://example.com/live.m3u8
# → http://localhost:8314/live.ts

# a raw live MPEG-TS URL (no playlist) is piped straight through as TS
m314dl -serve :8314 http://example.com/channel.ts
# or cut into HLS segments at its keyframes (about 6 s each)
m314dl -serve :8314 -serve-format hls http://example.com/channel.ts

# serve live DASH (dash.js, Shaka, ExoPlayer)
m314dl -serve :8314 -serve-format dash https://example.com/manifest.mpd
# → http://localhost:8314/live.mpd

# show the source's catch-up window too, so players get a seek bar
m314dl -serve :8314 -serve-dvr https://example.com/live.m3u8
```

Open `http://<host>:8314/live.m3u8` (HLS), `/live.ts` (MPEG-TS) or `/live.mpd`
(DASH) in VLC, mpv, hls.js, dash.js or any other player.

An FFmpeg-based restreamer works differently. Here the segments come out of the
normal download engine already decrypted and in playback order, and the
packager sits after selection, download and decryption. The source is fetched
once, no subprocess runs on the copy path, and the output segments are
byte-identical to the source. A single copy is kept in a shared window and
served to every viewer with Range and ETag support, rather than buffered per
connection.

### HLS output

- `GET /live.m3u8`: the multivariant (master) playlist
- `GET /{track}/index.m3u8`: a track's media playlist (`video`, `audio-en`, …)
- `GET /{track}/init.mp4`: the fMP4 init segment (the `EXT-X-MAP` target)
- `GET /{track}/000123.ts`: a media segment

A live source rolls a bounded in-memory window, with the right `EXT-X-VERSION`
for fMP4 or TS, `EXT-X-MAP` for fMP4, and measured `BANDWIDTH`, `CODECS` and
`RESOLUTION` in the master playlist. A finite (VOD) source is served as a
growing VOD you can seek in: segments spool to disk so RAM stays flat, the whole
timeline is scrubbable, and `EXT-X-ENDLIST` appears when it completes.

#### The source's DVR window

A live source often lists far more than its live edge: an IPTV channel may
offer two hours of catch-up. By default the restream shows the live window
alone, so players show no seek bar. With `-serve-dvr` (worker: `"dvr": true`)
the media playlist lists the source's whole window ahead of the segments held
in memory, every segment named by the source's sequence number for good, and
the media sequence runs on from the source's numbering into m314dl's own.
Players then show a seek bar as long as the source's window and let the viewer
pause and rewind.

Nothing of that window is stored. RAM holds the segment list, not the media:
a segment outside the live window is fetched from the source and decrypted
when a viewer asks for it, and the last few fetched are kept for the next
viewer. One such fetch runs at a time per track, so a viewer scrubbing
through the window cannot flood a throttled source. The source URLs come from
the latest playlist refresh, so signed links stay fresh. This is for live HLS
sources with TS segments: an fMP4 track would need its decryptor for every
old segment, and a raw TS pipe has no window to show. Other tracks of the
same channel carry on without a window, with a line in the log.

### MPEG-TS output

`GET /live.ts` is one endless transport stream sent to every viewer. Sending
never blocks: a viewer that falls a full buffer behind is dropped, and no other
viewer waits for it. (A naive broadcaster stalls everyone on the slowest
client.)

- A TS source needs no FFmpeg. The segments are already MPEG-TS, so they
  concatenate into a valid continuous stream without a remux. A viewer joins
  on a segment boundary, which gives a clean, decodable start (PAT/PMT and a
  keyframe), and continuity counters are renumbered into one unbroken sequence
  per PID across boundaries. The raw TS pipe and the FFmpeg remux publish a
  few KB at a time instead, so a viewer joining there starts at whatever packet
  is current and the player waits for the next PAT/PMT and keyframe before it
  shows a picture.
- A raw live MPEG-TS URL, one endless body with no playlist, is the only input
  that skips the segment engine. Its packets are piped in as they arrive and
  the connection is reopened, with backoff, when the source drops it.
  `-serve-format` defaults to `ts` for it: the packets go straight out to the
  viewers. With `hls` the stream is cut into segments at its video keyframes,
  the first one at or past 6 seconds, each starting with a copy of the PAT and
  PMT, with every audio track kept as the source muxed it; a reconnect or a
  jump in the timestamps closes the open segment and marks the next one as a
  discontinuity. DASH is refused, it needs fMP4. Without `-serve` such a URL
  is recorded like any direct file; in an M3U list it is skipped like other
  live entries.
- An fMP4 source, or separate video and audio, goes through one FFmpeg remux.
  m314dl runs a single long-lived FFmpeg that copies the decrypted tracks into
  TS and muxes in separate audio. It's one process for the whole stream, not one
  per segment, and there's no `-re` pacing because segment arrival paces it.
  Since m314dl decrypts upstream, FFmpeg only ever sees a clear copy, so the
  memory leak that FFmpeg restreamers hit with encrypted input doesn't apply.
  Pass `-serve-transcode '<ffmpeg args>'` to re-encode instead of copying, for
  example `-c:v libx264 -preset veryfast -c:a aac`.

A live DASH source with several periods (programme breaks, server side ads) is
followed across all of them. Content periods that continue the same encoding
join seamlessly. An ad break with its own encoding is spliced into the HLS
output with a discontinuity and its own init, so viewers see the ad rather
than a frozen picture; the TS and DASH outputs cannot switch init mid-stream
and skip the break instead.

### DASH output

`GET /live.mpd` serves a SegmentTemplate + SegmentTimeline manifest and the same
fMP4 segments, with one AdaptationSet per track. Live segments stay in memory
and VOD segments go to disk. A live source produces a `dynamic` MPD with
`minimumUpdatePeriod`.

VOD is presented like a live broadcast for now. The MPD stays `dynamic` until
the download has finished and the full published duration has passed since the
publisher started; only then does it turn `static` and fully seekable. This is
on purpose, for player compatibility: downloading a two-hour film in five
minutes doesn't make its MPD static after five minutes. While it is dynamic,
the timeline lists only the segments a live channel would have published by
now, however far ahead the download is. Players that pick their start from the
end of the timeline (VLC) and players that use the clock (dash.js, Shaka) then
land in the same place; a timeline listing the whole film sent VLC to the
closing credits. DASH output needs an
fMP4 source; a TS source has to be remuxed first, which isn't built yet.

The first MPD request waits briefly for every track's first segment. If a track
is still missing, the server returns HTTP 503 with `Retry-After: 1` rather than
an MPD with an empty timeline. Retry once the source is ready.

Audio codecs, EAC3 (`ec-3`) included, pass through rather than being converted
to AAC, so the player has to support the codec you selected. With `-v`, the
logs list the selected video and audio tracks, in `-serve` and in worker mode.

HLS and DASH output only copy (same container family, no FFmpeg). MPEG-TS
output copies a TS source in pure Go and remuxes an fMP4 or separate-audio
source through one FFmpeg, with optional transcoding. TS to fMP4 for DASH and
HLS-fMP4 output isn't wired up yet.

Subtitles selected with `-ss` pass through as they come: WebVTT or TTML
segments become a SUBTITLES rendition of the HLS output, fMP4 text tracks
(wvtt, stpp) go into an HLS rendition or a DASH text adaptation set. A TS
output has nowhere to carry them and a DASH timeline cannot list bare WebVTT
files, so those combinations drop the track with a note in the log.

## Worker mode

`-serve` runs one presentation. `-worker` runs a multi-channel agent that a
controller drives over HTTP, starting and stopping channels on the fly, each
served at `/{id}/…`. One process holds all of them. The media is already in RAM
in the packager, so there's no subprocess to babysit and no reverse proxy to a
child's port.

```bash
# on the streaming server (a secret is required on non-loopback binds)
m314dl -worker :7001 -worker-secret mytoken -worker-max-channels 32

# start a channel (source to live HLS at /news/live.m3u8)
curl -H 'Authorization: Bearer mytoken' -X POST http://server:7001/api/channels \
  -d '{"id":"news","url":"https://…/manifest.mpd","format":"hls","keys":["KID:KEY"],
       "headers":{"Referer":"https://…"},"idle":"30s"}'

# ts / dash channels the same way (format: "ts" | "dash")
# add "dvr":true to list the source's whole catch-up window (hls output, TS segments)
# list / inspect / stop
curl -H 'Authorization: Bearer mytoken' http://server:7001/api/channels
curl -H 'Authorization: Bearer mytoken' http://server:7001/api/channels/news
curl -H 'Authorization: Bearer mytoken' -X DELETE http://server:7001/api/channels/news
curl -H 'Authorization: Bearer mytoken' http://server:7001/api/health

# what would a channel see? the tracks of a source, grouped, nothing started
curl -H 'Authorization: Bearer mytoken' -X POST http://server:7001/api/probe \
  -d '{"url":"https://…/master.m3u8","headers":{"Referer":"https://…"}}'

# the source URL expired? hand the channel a fresh one; viewers notice nothing
curl -H 'Authorization: Bearer mytoken' -X PATCH http://server:7001/api/channels/news \
  -d '{"url":"https://…/manifest.mpd?token=NEW","keys":["KID:KEY"]}'

# the channel's own log, last 500 lines
curl -H 'Authorization: Bearer mytoken' http://server:7001/api/channels/news/log

# viewers play the media URL (open, like any origin, unless -worker-media-secret is set)
mpv http://server:7001/news/live.m3u8
```

`/api/health` reports the worker (`status`, `channels`, `max`, `version`) and
the machine it runs on, so a fleet manager can see how loaded a node is:
`cpu_percent`, `ram_percent`, `ram_used_mb`, `ram_total_mb`, `disk_used_gb`,
`disk_total_gb` (the filesystem holding the spool), `net_in_mbps`,
`net_out_mbps`, `link_speed_mbps` (0 when unknown) and `rss_mb` for the worker
process itself. MB and GB are binary. Linux only; elsewhere the fields are zero.

`/api/probe` reads the source the way a start would and returns `kind`, `url`,
`live` and three lists, `video`, `audio` and `subtitles`, best first, each
track with its `id` (what `sv`, `sa` and `ss` match with `id=…`), plus
`width`, `height`, `bandwidth`, `codecs`, `fps` for video; `language`,
`name`, `codecs`, `channels`, `default` for audio; `language`, `name`,
`format` (`webvtt`, `ttml`, or the fMP4 codec) for subtitles. Only the master
is fetched. A source that cannot be read is a 502.

#### Signed media URLs

Media faces the players and the control API never does. With
`-worker-media-secret SECRET` (or `M314_WORKER_MEDIA_SECRET`) every media
request must carry `exp` (Unix seconds) and `sig` in its query:

```
sig = hex(HMAC-SHA256(secret, path + "\n" + exp))      # path as requested, e.g. /news/live.m3u8
http://server:7001/news/live.m3u8?exp=1790000000&sig=9f2c…
```

Expired, unsigned or mismatched requests get a 403. The controller signs only
the entry URL it hands a player; the worker signs every URI inside the
playlists it serves (variants, init, segments, DASH templates) with the same
`exp` and a signature over the channel prefix `/news/`, which any request under
the channel may present. A leaked link is therefore worth one channel until its
expiry and nothing more.

Each channel uses the whole engine: selection, native decryption, live refresh
and the HLS, TS and DASH packagers above. A channel is exactly a `-serve` stream
under an id. The control plane has a bearer secret, an admission cap
(`-worker-max-channels`, which returns 503 past the limit) and a graceful
shutdown that stops every channel. State lives in memory on purpose: the worker
is stateless, and the controller's own reconciliation restarts channels after a
restart.

### Replacing a channel's source

Providers sign manifest URLs with a short expiry and rotate content keys on a
timer. Stopping the channel and starting another one at the same id would
publish a new presentation from media sequence zero, and every player would see
its numbering jump back and stall. `PATCH /api/channels/{id}` changes the input
and nothing else: `url`, `keys`, `headers`, `proxy`, `insecure`, each optional,
an omitted one keeps its value. The worker loads the new source first, selects
by the channel's own rules and checks that every track that is playing is still
there with the same codec and picture size (409 otherwise, with the reason).
Then the download loops are pointed at it and pick it up on their next refresh.
The packager, its media sequence and the viewers' URLs are untouched.

What makes that seamless is how segments are told apart. A refresh of a signed
source lists the same segments under new URLs, so going by URL alone would
download and publish the whole window again. The engine keys them by what the
format says identifies a segment instead: the HLS media sequence, the DASH
number or presentation time within its period, and only falls back to the URL
where a format gives nothing (MSS, SegmentList). A raw MPEG-TS pipe takes the
new URL at its next reconnect, so a connection that is still working is left
alone. Output settings (`format`, `transcode`, `sv`/`sa`/`ss`, `idle`) cannot
be patched: they are the presentation viewers are playing, and a different one
is a new channel. A channel that has failed or stopped answers 409; an idle
on-demand channel takes the new input for its next start.

### What a channel reports

`GET /api/channels/{id}` (and each element of `GET /api/channels`) carries the
numbers a controller needs, so it never has to parse a playlist or the `status`
line, which is for people:

```json
{"id":"news","url":"…","format":"hls","state":"running","health":"ok",
 "media":"/news/live.m3u8","started":"…","uptime_s":8412,
 "source":{"kind":"dash","live":true,"swaps":2,"restarts":0,"last_error":"",
           "bytes":1234567890,"bps":6100000,"errors_per_min":0},
 "output":{"publishing":true,"bytes":9876543210,"bps":48000000,"viewers":8,
           "last_segment_age_ms":1187},
 "tracks":[{"id":"video","type":"video","bitrate":6000000,"width":1920,"height":1080,
            "seq":1204,"published":1204,"window":6,"realtime":1.0,"last_segment_age_ms":1187},
           {"id":"audio","type":"audio","bitrate":128000,"seq":1204,"published":1204,
            "window":6,"realtime":1.0,"last_segment_age_ms":1190}]}
```

`source` is the input side: bytes pulled and the rate over the last ten
seconds, requests that failed or came back 4xx/5xx over the last minute, how
many times the input was replaced (`swaps`) and how many times the source had
to be reopened (`restarts`: on-demand starts after the first, raw TS
reconnects, and new links asked for after a signed one expired). `output` is
what viewers get: bytes and rate, distinct client
addresses active in the last 30 seconds, and how old the newest published
segment is, the stall signal. Each track reports its output media sequence
(`seq`, monotonic for the channel's life and unaffected by a swap, which is how
a controller tells "still producing" from "restarted"), `realtime` (media
seconds published per wall second: 1.0 keeps pace, under 1.0 falls behind),
`discontinuities` (segments that followed a gap in the source: a reconnect, or
a jump in its timestamps) and its own segment age.

`health` folds that into one word: `ok`; `stalled` when the newest segment is
older than three target durations (15 s for a raw TS fan-out); `degraded` when it
is still moving but realtime is under 0.9 or fetch errors exceed 10 a minute;
`down` when nothing has come out for a minute while the source keeps failing,
or a channel never published in its first minute, or it has failed or stopped;
`idle` for an on-demand channel with nobody watching.

### On-demand channels

A channel can fetch from its source only while someone is watching. Pass
`-serve-idle 30s` to `-serve`, or `"idle":"30s"` per channel in the worker
API (`-worker-idle` sets the default for channels that don't say). Nothing is
fetched until the first viewer asks for the playlist or the TS; that request
waits for the first segment, up to 8 seconds, like any live join. Once no
request has arrived for the idle period and no connection is open, the source
is released. The URLs stay the same, and the next viewer starts it again: the
manifest is loaded afresh, the same tracks are selected, the HLS media
sequence carries on from where it stopped and the first new segment is marked
as a discontinuity. Live sources only; a finite source spools once and is
served complete regardless.

A viewer is any request under the channel's path (playlists, manifest, init,
segments) or an open `/live.ts` connection. The worker reports an on-demand
channel's `state` as `idle`, `starting` or `running`, with `output.viewers`
(distinct client addresses in the last 30 seconds) and `source.last_error`
(why the last start or run ended; a failed start answers 503 and is retried by
the next viewer). The idle period must be at least 5 seconds.

## RPC server

Run m314dl on a server and submit ordinary download jobs over HTTP/JSON. Each
job is a child m314dl process, so every flag, resume and graceful stop behaves
exactly as it does locally.

```bash
# on the server (a secret is required on non-loopback binds)
m314dl -rpc 0.0.0.0:8314 -rpc-secret mytoken -rpc-max-jobs 64

# submit a job (args are normal CLI flags)
curl -H 'Authorization: Bearer mytoken' -X POST http://server:8314/add \
  -d '{"url":"https://example.com/master.m3u8","args":["-o","movie.mp4","-key","KID:KEY"]}'
# → {"id":1}   (or HTTP 503 if -rpc-max-jobs are already running)

# watch: state, latest progress line, error if any
curl -H 'Authorization: Bearer mytoken' http://server:8314/jobs
curl -H 'Authorization: Bearer mytoken' http://server:8314/jobs/1   # + full log
curl -H 'Authorization: Bearer mytoken' http://server:8314/health   # {"running":3,"total":57,"max":64}

# stop gracefully (live: mux what's recorded; VOD: save resume state);
# call it twice to abort, same as pressing Ctrl-C twice
curl -H 'Authorization: Bearer mytoken' -X POST http://server:8314/jobs/1/stop
```

Output files land in the server's working directory unless `-o` gives a path.
An authenticated client has the full power of the CLI on that server, so treat
the secret like an SSH key.

It's meant to run unattended for weeks:

- Finished jobs are reaped after `-rpc-retain` (default 1h, with a hard
  ceiling) and each job's captured log is capped, so memory stays bounded.
- `-rpc-max-jobs` (default 64, `0` for unlimited) caps concurrent jobs. Past
  it, `/add` returns 503 instead of fork-bombing the host.
- Each job's output is buffered under its own lock, so hundreds of chatty jobs
  don't queue up behind a shared one.
- Job ids only go up. A reaped id is never reused, so a stale client can't reach
  a recycled job.
- On SIGINT or SIGTERM the server stops accepting, tells every running job to
  finish, then exits. On Linux, jobs die with the server even after a hard crash
  (`Pdeathsig`), so a crash never leaves orphaned downloads.
- Request bodies are size-limited, reading headers has a timeout, and the secret
  is compared in constant time.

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
skipped; see [Features in detail](#formats-and-protocols).

### Is it faster than N_m3u8DL-RE or vsd?

On the benchmark above, yes, for HLS, DASH and encrypted content. The code to
run it yourself is in [`bench/`](bench/).

## Tests

```sh
go test ./...                      # unit + integration
go test -bench . ./internal/mp4/   # decryption throughput
```

The CENC tests check decryption two independent ways. Parity tests compare the
output byte for byte with `mp4decrypt` on real shaka-packaged fixtures (they skip
when the fixtures or `mp4decrypt` aren't present). Hermetic round-trip tests
build fragments in code and recover the plaintext with no external tools.

## License

MIT. See [LICENSE](LICENSE).
