# m314dl: fast HLS and DASH downloader CLI

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/m314dl-dark.png">
    <img src="docs/m314dl.png" width="440" alt="m314dl, an HLS and DASH downloader with CENC and cbcs decryption">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/m314dev/m314dl/releases"><img src="https://img.shields.io/github/downloads/m314dev/m314dl/total?color=ec92e5" alt="Downloads"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/m314dev/m314dl?color=ec92e5" alt="Go version"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/m314dev/m314dl?color=ec92e5" alt="License: MIT"></a>
  <a href="https://github.com/m314dev/m314dl/stargazers"><img src="https://img.shields.io/github/stars/m314dev/m314dl?style=flat&amp;color=ec92e5" alt="Stars"></a>
  <a href="#install"><img src="https://img.shields.io/badge/platforms-linux%20%7C%20macos%20%7C%20windows-ec92e5" alt="Platforms"></a>
</p>

<div align="center" markdown="1">

[Install](#install) · [Quick start](#quick-start) · [Features](#what-it-does) · [Benchmarks](#benchmarks) · [FAQ](#faq) · [Documentation](docs/index.md)

</div>

**A fast command-line HLS and DASH downloader in one Go binary.** m314dl is a
CLI tool that downloads `.m3u8` and `.mpd` streams, decrypts CENC and cbcs
content with keys you supply in the
same pass as the download (no `mp4decrypt`, no `shaka-packager` step), records
live streams, downloads IPTV M3U lists, and can re-serve a stream as live HLS,
MPEG-TS or DASH for other players.

<img src="docs/demo.svg" width="100%" alt="m314dl in a terminal downloading and decrypting a DASH stream: the selected video, audio and subtitle tracks, a progress bar filling up with the percentage, segments done, size, speed, ETA and connections, then a done line with the output size, elapsed time and average speed">

If you use [N_m3u8DL-RE](https://github.com/nilaoda/N_m3u8DL-RE),
[vsd](https://github.com/clitic/vsd), `yt-dlp` or `ffmpeg` for this today,
m314dl is a single-binary alternative. It was faster than N_m3u8DL-RE and vsd in
every case of the [benchmark](#benchmarks) below.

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

# from a checkout of this repository
go build -o m314dl .
```

m314dl needs `ffmpeg` to mux: on your PATH, next to the binary, or given with
`-ffmpeg <path>`. A binary you downloaded yourself updates in place with
`m314dl -u`. An install from a package manager updates through that.

The Docker image already has ffmpeg, and files land in the current directory:

```sh
docker run --rm -v "$PWD:/data" ghcr.io/m314dev/m314dl \
  -o out.mp4 https://example.com/master.m3u8
```

## Quick start

```sh
# best video, best audio per language and all subtitles into out.mp4
m314dl -o out.mp4 https://example.com/master.m3u8

# decrypt a CENC / cbcs DASH stream with a key you have (no mp4decrypt)
m314dl -key KID:KEY -o out.mp4 https://example.com/manifest.mpd

# list streams
m314dl -list https://example.com/manifest.mpd

# pick streams: regex filters, colon-separated; for= picks from matches
m314dl -sv 'res=1080' -sa 'lang=^en' -ss 'lang=en|de' -o out.mkv URL
m314dl -sv best -sa 'for=best2' URL

# record a live stream for 1 hour; Ctrl-C any time still muxes the file
m314dl -live-duration 1h -o show.mp4 https://example.com/live.m3u8
```

Pages, resume, a scratch disk and M3U playlists:

```sh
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

- **Inputs:** HLS (`.m3u8`, TS and fMP4), DASH (`.mpd`), Smooth Streaming (`.ism/Manifest`), plain files, IPTV M3U lists, web pages with a stream URL in them, copy-as-curl commands
- **Decryption:** CENC, cbcs, cens and cbc1 (ISO/IEC 23001-7), HLS AES-128 and SAMPLE-AES, BBTS; all in process, per segment, while downloading
- **Live:** records from the live edge or the whole DVR window, with a time limit, deduped across refreshes, and a clean stop on Ctrl-C
- **Output:** MP4, MKV or any ffmpeg container; Dolby Vision kept (`dvh1` entry and `dvcC` box); subtitles muxed in or written as SRT/VTT sidecars
- **Resume:** byte-exact resume after a clean exit or a hard kill; one temp folder per download
- **Serving:** republish a stream as live HLS, MPEG-TS or DASH; a multi-channel worker and an RPC job server for running it unattended
- **Platforms:** Linux, macOS, Windows (amd64, arm64, armv7 on Linux), Docker

## Benchmarks

Time to download, decrypt and mux a 5-minute 1080p stream (155 MB), served from
localhost with a simulated 50 ms CDN round trip. Lower is better.

<img src="docs/bench.svg" width="100%" alt="Grouped bar chart of the five benchmark cases: m314dl takes 0.48 to 0.53 seconds, vsd 1.07 to 1.52 seconds, N_m3u8DL-RE 0.75 to 1.92 seconds, slowest on DASH CENC">

m314dl finishes in about half a second whatever the packaging, 0.3 s ahead of
N_m3u8DL-RE on clear content and 1 to 1.4 s ahead on encrypted DASH.

The same three tools on a real stream over the Internet, the public Mux test
stream (Big Buck Bunny, 10 minutes, 1080p, 466 MB) on a 1 Gbit/s server line:

<img src="docs/bench-public.svg" width="100%" alt="Bar chart of one case: m314dl 4.83 seconds, vsd 6.82 seconds, N_m3u8DL-RE 5.74 seconds">

The numbers as tables, the setup and where the time goes are in
[Benchmarks in detail](docs/index.md#benchmarks-in-detail). The corpus
generator, the throttling server and the exact commands are in
[`bench/`](bench/). Run them on your own hardware rather than trusting a chart
in someone's README.

## Documentation

The rest lives on the [documentation page](docs/index.md):

- [Why I built it](docs/index.md#why-i-built-it)
- [How decryption works](docs/index.md#how-decryption-works)
- [Features in detail](docs/index.md#features-in-detail)
- [Track selection](docs/index.md#track-selection)
- [Serving a live stream](docs/index.md#serving-a-live-stream) as HLS, MPEG-TS or DASH
- [Worker mode](docs/index.md#worker-mode)
- [RPC server](docs/index.md#rpc-server)
- [Benchmarks in detail](docs/index.md#benchmarks-in-detail)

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
