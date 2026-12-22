package mux

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// A Streamer muxes while the download runs. ffmpeg starts before the first
// segment and reads every input over a loopback TCP connection as the
// segments commit, so by the time the last segment lands the output is
// written up to it and only the trailer is left. The raw stream files are
// still written as before: if ffmpeg fails on the way, the run muxes from
// them afterwards, as it always did.
type Streamer struct {
	cmd     *exec.Cmd
	ins     []*streamIn
	tmp     string // ffmpeg writes here; renamed to the output when it is whole
	final   string
	stderr  strings.Builder
	exit    chan error
	started chan struct{} // closed once Start has returned
	running bool          // Start succeeded
	ended   bool
}

type streamIn struct {
	ln     net.Listener
	q      chan []byte
	done   chan struct{} // the drain goroutine has returned
	gaveUp atomic.Bool   // ffmpeg fell so far behind that holding more would cost too much
}

const (
	// streamQueue is how many committed segments an input holds for ffmpeg
	// before the download's writer waits.
	streamQueue = 64
	// streamHoldMax bounds what an input holds in memory before ffmpeg has
	// connected to it. ffmpeg opens its inputs one after another and probes
	// each before the next, so a later input waits a moment; past this the
	// streaming mux gives up and the run muxes from the files.
	streamHoldMax = 512 << 20
)

// StartStream starts ffmpeg for inputs, each fed through the writer that
// Writer returns, muxing into outPath. files are inputs already whole on disk
// (imported subtitles); ffmpeg reads them itself, after the fed ones.
func StartStream(ffmpeg string, inputs []Input, outPath string, files ...Input) (*Streamer, error) {
	s := &Streamer{tmp: streamTempPath(outPath), final: outPath, exit: make(chan error, 1), started: make(chan struct{})}
	fed := make([]Input, len(inputs))
	for i, in := range inputs {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			s.closeListeners()
			return nil, err
		}
		si := &streamIn{ln: ln, q: make(chan []byte, streamQueue), done: make(chan struct{})}
		s.ins = append(s.ins, si)
		fed[i] = in
		fed[i].Path = "tcp://" + ln.Addr().String()
		go si.drain()
	}
	s.cmd = exec.Command(ffmpeg, muxArgs(append(fed, files...), s.tmp, false)...)
	s.cmd.Stderr = &s.stderr
	// Starting a process takes tens of milliseconds on Windows; the download
	// need not wait for it.
	go func() {
		defer close(s.started)
		if err := s.cmd.Start(); err != nil {
			s.closeListeners()
			s.exit <- err
			return
		}
		s.running = true
	}()
	go func() {
		<-s.started
		if !s.running {
			return
		}
		err := s.cmd.Wait()
		s.closeListeners() // an input ffmpeg never opened stops holding data
		s.exit <- err
	}()
	return s, nil
}

// Writer returns where the download writes input i's bytes, in order.
func (s *Streamer) Writer(i int) *StreamWriter { return &StreamWriter{in: s.ins[i]} }

// A StreamWriter hands committed segments to one ffmpeg input. Write never
// fails: a mux that goes wrong is found out by Finish, not by the download.
type StreamWriter struct{ in *streamIn }

func (w *StreamWriter) Write(p []byte) (int, error) {
	if !w.in.gaveUp.Load() {
		w.in.q <- append([]byte(nil), p...)
	}
	return len(p), nil
}

// drain feeds one input's queue to ffmpeg once it connects, holding what
// arrives before then.
func (in *streamIn) drain() {
	defer close(in.done)
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := in.ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- c
	}()
	var (
		conn net.Conn
		held [][]byte
		size int
	)
	write := func(b []byte) {
		if conn == nil {
			return
		}
		if _, err := conn.Write(b); err != nil {
			conn.Close()
			conn = nil
		}
	}
	for {
		select {
		case c, ok := <-accepted:
			accepted = nil // a nil channel never fires again
			if ok {
				conn = c
				for _, b := range held {
					write(b)
				}
			}
			held = nil
		case b, ok := <-in.q:
			if !ok {
				if conn != nil {
					conn.Close()
				}
				in.ln.Close()
				return
			}
			if accepted == nil {
				write(b)
				continue
			}
			if size += len(b); size > streamHoldMax {
				in.gaveUp.Store(true)
				in.ln.Close()
				held = nil
				continue
			}
			held = append(held, b)
		}
	}
}

// Finish tells ffmpeg the inputs are complete, waits for it to write the
// trailer, and puts the file in place. On an error the partial output is
// removed and the caller muxes from the raw files.
func (s *Streamer) Finish() error {
	s.end()
	err := <-s.exit
	for _, in := range s.ins {
		if in.gaveUp.Load() {
			err = errors.New("ffmpeg fell too far behind the download")
		}
	}
	if err != nil {
		os.Remove(s.tmp)
		msg := s.stderr.String()
		if len(msg) > 2000 {
			msg = msg[len(msg)-2000:]
		}
		return fmt.Errorf("%w\n%s", err, strings.TrimSpace(msg))
	}
	return os.Rename(s.tmp, s.final)
}

// Abort stops ffmpeg and removes the partial output, after a failed download.
func (s *Streamer) Abort() {
	<-s.started
	if s.running {
		s.cmd.Process.Kill()
	}
	s.end()
	<-s.exit
	os.Remove(s.tmp)
}

// end closes the inputs and waits for the drains, once.
func (s *Streamer) end() {
	if s.ended {
		return
	}
	s.ended = true
	for _, in := range s.ins {
		close(in.q)
	}
	for _, in := range s.ins {
		<-in.done
	}
}

func (s *Streamer) closeListeners() {
	for _, in := range s.ins {
		in.ln.Close()
	}
}

// streamTempPath keeps the output's extension, which tells ffmpeg the
// container, and marks the file as not yet whole.
func streamTempPath(outPath string) string {
	ext := filepath.Ext(outPath)
	return strings.TrimSuffix(outPath, ext) + ".muxing" + ext
}
