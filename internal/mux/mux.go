// Package mux runs ffmpeg to merge the downloaded raw streams into the final
// output file.
package mux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/m314dev/m314dl/internal/manifest"
)

type Input struct {
	Path     string
	Type     manifest.MediaType
	Language string
	Name     string
	Label    string // human track title; empty leaves the track with its language only
	Default  bool   // the manifest flag; the mux ignores it and makes the first track of each type default
	Codecs   string // the manifest's CODECS value for this track, if it had one
}

func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// FindFFmpeg finds the ffmpeg binary. An explicit value (from the -ffmpeg
// flag) always wins. It may be an absolute path, a relative path, or a bare
// name found on PATH. Without one, FindFFmpeg looks next to our own binary
// first, then on PATH.
func FindFFmpeg(explicit string) (string, error) {
	if explicit != "" {
		if p, err := exec.LookPath(explicit); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("ffmpeg not usable at %q", explicit)
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), exeName("ffmpeg"))
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand, nil
		}
	}
	return exec.LookPath("ffmpeg")
}

// subCodec returns the subtitle codec to use for the output container, chosen
// by file extension. An empty result means no -c:s flag is passed.
func subCodec(ext string) string {
	switch ext {
	case ".mp4", ".m4v", ".mov":
		return "mov_text"
	case ".mkv":
		return "srt"
	case ".webm":
		return "webvtt"
	}
	return ""
}

// dolbyVisionTag returns the MP4 sample entry to force for a Dolby Vision
// video track, or "" to leave ffmpeg's choice alone. A CODECS value of
// dvh1.05.06 or dvhe.05.06 means a profile whose base layer is not plain
// HEVC, and such a track has to be tagged dvh1 or no player treats it as
// Dolby Vision. ffmpeg itself always writes hev1 for HEVC, so it has to be
// told. A profile 8 track keeps its hvc1 or hev1 tag by design, since its base
// layer plays as ordinary HEVC; the dvcC box alone marks it.
func dolbyVisionTag(codecs string) string {
	c := strings.ToLower(codecs)
	if strings.HasPrefix(c, "dvh1") || strings.HasPrefix(c, "dvhe") {
		return "dvh1"
	}
	return ""
}

// Mux merges inputs into outPath. The container type comes from the file
// extension. Streams are copied as they are, with no re-encoding. On failure
// the error carries the last part of ffmpeg's stderr output.
//
// A source track now and then carries one damaged frame, from a TS packet the
// origin lost, and ffmpeg stops the whole mux on it after writing most of the
// file. A 22 minute episode with seven audio tracks was failing on a single
// AAC frame 30 seconds before the end. So when the first run fails, a second
// one drops the packets the demuxer flags as corrupt, and the returned warning
// says so; the few milliseconds lost beat a title that never muxes.
func Mux(ffmpeg string, inputs []Input, outPath string) (warning string, err error) {
	if len(inputs) == 0 {
		return "", fmt.Errorf("mux: no inputs")
	}
	// ffmpeg writes beside the output under a temp name, and the file takes
	// its real name only when whole: a half written or empty file must not
	// read as a finished download to whatever looks at the folder next.
	tmp := streamTempPath(outPath)
	defer os.Remove(tmp) // left only by a failed run
	if first := runFFmpeg(ffmpeg, muxArgs(inputs, tmp, false)); first != nil {
		if runFFmpeg(ffmpeg, muxArgs(inputs, tmp, true)) != nil {
			return "", first
		}
		warning = "a damaged frame in a source track stopped ffmpeg; muxed again with the corrupt packets dropped"
	}
	return warning, os.Rename(tmp, outPath)
}

func runFFmpeg(ffmpeg string, args []string) error {
	cmd := exec.Command(ffmpeg, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		if len(msg) > 2000 {
			msg = msg[len(msg)-2000:]
		}
		return fmt.Errorf("ffmpeg mux failed: %w\n%s", err, msg)
	}
	return nil
}

// muxArgs builds the ffmpeg command line for Mux. With dropCorrupt, every
// input discards the packets its demuxer marks corrupt (a continuity break in
// a TS) instead of handing them to the muxer.
func muxArgs(inputs []Input, outPath string, dropCorrupt bool) []string {
	ext := strings.ToLower(filepath.Ext(outPath))
	args := []string{"-hide_banner", "-loglevel", "error", "-y"}
	for _, in := range inputs {
		if dropCorrupt {
			args = append(args, "-fflags", "+discardcorrupt")
		}
		if strings.HasPrefix(in.Path, "tcp://") {
			// A streamed input is read on its own thread; a deep queue keeps a
			// track that is ahead from stalling on one that is behind.
			args = append(args, "-thread_queue_size", "4096")
		}
		args = append(args, "-i", in.Path)
	}
	haveAudioInput := false
	for _, in := range inputs {
		if in.Type == manifest.Audio {
			haveAudioInput = true
		}
	}
	for i, in := range inputs {
		switch in.Type {
		case manifest.Audio:
			args = append(args, "-map", fmt.Sprintf("%d:a", i))
		case manifest.Video:
			if haveAudioInput {
				// A separate audio stream was chosen, so take only the video
				// from this input. Any audio muxed into the video variant
				// would otherwise show up as a duplicate track.
				args = append(args, "-map", fmt.Sprintf("%d:v", i))
			} else {
				args = append(args, "-map", fmt.Sprint(i))
			}
		default:
			args = append(args, "-map", fmt.Sprint(i))
		}
	}
	// -dn drops the data tracks (metadata, emsg) that CMAF init segments often
	// carry.
	args = append(args, "-dn", "-c:v", "copy", "-c:a", "copy")
	if sc := subCodec(ext); sc != "" {
		args = append(args, "-c:s", sc)
	}
	ai, si := 0, 0
	for _, in := range inputs {
		switch in.Type {
		case manifest.Audio:
			if in.Language != "" {
				args = append(args, fmt.Sprintf("-metadata:s:a:%d", ai), "language="+lang639(in.Language))
			}
			// One default per track type: the first. ffmpeg copies the source
			// disposition, and some manifests flag every track default, so the
			// rest are cleared ("0" drops all flags) or they all stay default.
			if ai == 0 {
				args = append(args, fmt.Sprintf("-disposition:a:%d", ai), "default")
			} else {
				args = append(args, fmt.Sprintf("-disposition:a:%d", ai), "0")
			}
			ai++
		case manifest.Subtitles:
			if in.Language != "" {
				args = append(args, fmt.Sprintf("-metadata:s:s:%d", si), "language="+lang639(in.Language))
			}
			if in.Label != "" { // a human title, never the opaque Name
				args = append(args, fmt.Sprintf("-metadata:s:s:%d", si), "title="+in.Label)
			}
			// Mark the first subtitle track as default, so a player turns it on
			// without the viewer having to pick a track.
			if si == 0 {
				args = append(args, fmt.Sprintf("-disposition:s:%d", si), "default")
			} else {
				args = append(args, fmt.Sprintf("-disposition:s:%d", si), "0")
			}
			si++
		}
	}
	if ext == ".mp4" || ext == ".m4v" || ext == ".mov" {
		args = append(args, "-movflags", "+faststart")
		for _, in := range inputs {
			if in.Type == manifest.Video {
				if tag := dolbyVisionTag(in.Codecs); tag != "" {
					args = append(args, "-tag:v", tag)
				}
			}
		}
	}
	if ext == ".ts" {
		args = append(args, "-f", "mpegts")
	}
	// Without this ffmpeg silently drops the Dolby Vision configuration box
	// (dvcC/dvvC) from MP4 and Matroska output and the file plays as plain
	// HDR10 or SDR. It only loosens what the muxer is willing to write.
	args = append(args, "-strict", "unofficial")
	args = append(args, outPath)
	return args
}

// ExtractSubtitle converts a raw subtitle stream file into outPath. The input
// may be fragmented MP4 (fMP4) carrying wvtt or stpp subtitles, or anything
// else ffmpeg understands. The output format (.srt or .vtt) follows the
// extension of outPath.
func ExtractSubtitle(ffmpeg, inPath, outPath string) error {
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", inPath, outPath)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg subtitle extract failed: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
