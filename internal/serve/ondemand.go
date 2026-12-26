package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/m314dev/m314dl/internal/restream"
)

// Starter builds one session of a channel: it loads the source again, selects
// the same streams and builds the output. ctx ends when the Starter returns,
// or after StartTimeout.
type Starter func(ctx context.Context) (Presentation, http.Handler, []Job, error)

// StartTimeout is how long a source gets to hand over its manifest and its
// playlists when a channel starts. A source that answers and then never
// finishes would otherwise hold the start for ever, with nothing to show for
// it. It is a var so tests can shorten it.
var StartTimeout = time.Minute

// OnDemand keeps a live channel's source running only while someone is
// watching. It is the HTTP handler for the channel. The first request after a
// quiet spell starts a session and waits for it; a session is stopped once no
// request has come in for the idle period and no connection is open. The
// published URLs never change, and a new session carries the HLS media
// sequence on from the one before so a player that kept polling sees one
// stream with a discontinuity, not a stream that started over.
//
// Viewers are counted by Viewers over 30 seconds or the idle period, whichever
// is shorter.
type OnDemand struct {
	idle    time.Duration
	start   Starter
	run     func(ctx context.Context, jobs []Job) error
	log     func(string, ...any)
	viewers *Viewers

	mu      sync.Mutex
	state   string        // idle | starting | running | stopping | closed
	change  chan struct{} // closed when a starting or stopping state ends
	handler http.Handler
	pres    Presentation
	cancel  context.CancelFunc
	done    chan struct{} // closed when the session's run returns
	lastErr string
	prevPub *restream.Publisher
	starts  int // sessions started so far

	// cooldown, when set, keeps a source that failed from being tried again
	// for that long: a start or a run that ends in an error closes the door,
	// and a viewer who comes in meanwhile is answered without a request to
	// the source. Zero (the default) retries on every viewer.
	cooldown  time.Duration
	coolUntil time.Time
}

// SetCooldown sets how long after a failed start or a failed run the source
// is left alone. Call it before the first request.
func (od *OnDemand) SetCooldown(d time.Duration) {
	od.mu.Lock()
	od.cooldown = d
	od.mu.Unlock()
}

// CoolingError is the answer to a viewer who arrives while the source is
// being left alone after a failure.
type CoolingError struct {
	Remaining time.Duration
	Cause     string // the failure that started the cooldown
}

func (e *CoolingError) Error() string {
	secs := int(e.Remaining/time.Second) + 1
	if e.Cause == "" {
		return fmt.Sprintf("the source failed recently, not retrying for another %ds", secs)
	}
	return fmt.Sprintf("the source failed recently (%s), not retrying for another %ds", e.Cause, secs)
}

// RetryAfter is the whole seconds a client should wait, for a Retry-After header.
func (e *CoolingError) RetryAfter() int { return int(e.Remaining/time.Second) + 1 }

// startCooldownLocked begins a cooldown after a failure. Caller holds od.mu.
func (od *OnDemand) startCooldownLocked(cause error) {
	if od.cooldown <= 0 {
		return
	}
	od.coolUntil = time.Now().Add(od.cooldown)
	od.log("on demand: not trying the source again for %s (%v)", od.cooldown, cause)
}

// coolingLocked is how long the source is still being left alone, or zero.
// Caller holds od.mu.
func (od *OnDemand) coolingLocked() time.Duration {
	if d := time.Until(od.coolUntil); d > 0 {
		return d
	}
	return 0
}

// Cooling is how long the source is still being left alone after a failure,
// or zero.
func (od *OnDemand) Cooling() time.Duration {
	od.mu.Lock()
	defer od.mu.Unlock()
	if od.state != "idle" {
		return 0
	}
	return od.coolingLocked()
}

// NewOnDemand returns a channel handler that starts the source with start and
// drives it with run while viewers are present, stopping it after idle
// without any. log receives one line per start and stop.
func NewOnDemand(idle time.Duration, start Starter, run func(context.Context, []Job) error, log func(string, ...any)) *OnDemand {
	if log == nil {
		log = func(string, ...any) {}
	}
	window := 30 * time.Second
	if idle < window {
		window = idle
	}
	return &OnDemand{idle: idle, start: start, run: run, log: log, state: "idle", viewers: NewViewers(window)}
}

func (od *OnDemand) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	od.mu.Lock()
	if od.state == "closed" {
		od.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	od.mu.Unlock()
	defer od.viewers.Enter(r)()

	h, err := od.session(r.Context())
	if err != nil {
		var cool *CoolingError
		if errors.As(err, &cool) {
			w.Header().Set("Retry-After", strconv.Itoa(cool.RetryAfter()))
		}
		http.Error(w, "stream unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	h.ServeHTTP(w, r)
}

// session returns the running session's handler, starting one when the
// channel is idle. A request that lands while a start or stop is under way
// waits for it to finish and then looks again.
func (od *OnDemand) session(ctx context.Context) (http.Handler, error) {
	for {
		od.mu.Lock()
		switch od.state {
		case "running":
			h := od.handler
			od.mu.Unlock()
			return h, nil
		case "starting", "stopping":
			wait := od.change
			od.mu.Unlock()
			select {
			case <-wait:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "closed":
			od.mu.Unlock()
			return nil, errors.New("channel closed")
		default: // idle
			if rem := od.coolingLocked(); rem > 0 {
				err := &CoolingError{Remaining: rem, Cause: od.lastErr}
				od.mu.Unlock()
				return nil, err
			}
			od.state = "starting"
			od.change = make(chan struct{})
			od.mu.Unlock()
			err := od.startSession()
			od.mu.Lock()
			close(od.change)
			od.mu.Unlock()
			if err != nil {
				return nil, err
			}
		}
	}
}

// startSession runs the Starter and, on success, installs the session and
// starts its download and its idle watcher. Called with state "starting".
func (od *OnDemand) startSession() error {
	od.log("on demand: viewer arrived, starting the source")
	ctx, cancel := context.WithCancel(context.Background())
	sctx, stop := context.WithTimeout(ctx, StartTimeout)
	pres, h, jobs, err := od.start(sctx)
	stop()
	od.mu.Lock()
	defer od.mu.Unlock()
	if err != nil {
		cancel()
		od.state, od.lastErr = "idle", err.Error()
		od.log("on demand: start failed: %v", err)
		od.startCooldownLocked(err)
		return err
	}
	if od.state == "closed" {
		cancel()
		pres.End()
		return errors.New("channel closed")
	}
	if pub, ok := pres.(*restream.Publisher); ok && od.prevPub != nil {
		pub.ContinueFrom(od.prevPub)
	}
	done := make(chan struct{})
	od.handler, od.pres, od.cancel, od.done = h, pres, cancel, done
	od.state, od.lastErr = "running", ""
	od.starts++
	od.viewers.Touch()
	go func() {
		// End the presentation on cancel too, so a remux writer stuck on a
		// stalled ffmpeg gets an error and the run can return.
		<-ctx.Done()
		pres.End()
	}()
	go func() {
		err := od.run(ctx, jobs)
		pres.End()
		od.mu.Lock()
		if od.state == "running" {
			// The source ended or failed on its own. Back to idle; the next
			// viewer starts it again.
			od.retireLocked()
			if err != nil {
				od.lastErr = err.Error()
				od.log("on demand: source failed: %v", err)
				od.startCooldownLocked(err)
			} else {
				od.log("on demand: source ended")
			}
		}
		close(done)
		od.mu.Unlock()
	}()
	go od.watch(done)
	return nil
}

// retireLocked drops the finished session and remembers its publisher so the
// next one can continue its numbering. Caller holds od.mu.
func (od *OnDemand) retireLocked() {
	if pub, ok := od.pres.(*restream.Publisher); ok {
		od.prevPub = pub
	}
	od.handler, od.pres, od.cancel, od.done = nil, nil, nil, nil
	if od.state != "closed" {
		od.state = "idle"
	}
}

// watch stops the session once nobody has asked for anything for the idle
// period and no connection is open. It returns when the session is gone.
func (od *OnDemand) watch(done chan struct{}) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		od.mu.Lock()
		quiet := od.state == "running" && od.viewers.Quiet(od.idle)
		if !quiet {
			od.mu.Unlock()
			continue
		}
		od.state = "stopping"
		od.change = make(chan struct{})
		cancel := od.cancel
		od.mu.Unlock()
		od.log("on demand: no viewers for %s, releasing the source", od.idle)
		cancel()
		<-done
		od.mu.Lock()
		od.retireLocked()
		close(od.change)
		od.mu.Unlock()
		return
	}
}

// Close stops the channel for good; later requests get 404. It implements
// Presentation.End.
func (od *OnDemand) Close() {
	od.mu.Lock()
	cancel, done := od.cancel, od.done
	od.state = "closed"
	od.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// End implements Presentation.
func (od *OnDemand) End() { od.Close() }

// State is idle, starting, running or closed.
func (od *OnDemand) State() string {
	od.mu.Lock()
	defer od.mu.Unlock()
	if od.state == "stopping" {
		return "idle"
	}
	return od.state
}

// LastError is the message of the most recent failed start or run, or "".
func (od *OnDemand) LastError() string {
	od.mu.Lock()
	defer od.mu.Unlock()
	return od.lastErr
}

// Viewers counts distinct client addresses with an open request or a request
// within the viewer window.
func (od *OnDemand) Viewers() int { return od.viewers.Count() }

// Starts is how many sessions have been started so far. Every one after the
// first is a restart of the source.
func (od *OnDemand) Starts() int {
	od.mu.Lock()
	defer od.mu.Unlock()
	return od.starts
}

// Stats implements Presentation: the running session's stats, or none.
func (od *OnDemand) Stats() []restream.Stats {
	od.mu.Lock()
	pres := od.pres
	od.mu.Unlock()
	if pres == nil {
		return nil
	}
	return pres.Stats()
}

// StatusLine implements Presentation.
func (od *OnDemand) StatusLine() string {
	od.mu.Lock()
	defer od.mu.Unlock()
	switch od.state {
	case "running":
		inner := ""
		if od.pres != nil {
			inner = " | " + od.pres.StatusLine()
		}
		return fmt.Sprintf("%d viewers%s", od.viewers.Count(), inner)
	case "starting":
		return "starting"
	case "closed":
		return "closed"
	}
	if rem := od.coolingLocked(); rem > 0 {
		return fmt.Sprintf("idle (cooling down %ds, last error: %s)", int(rem/time.Second)+1, od.lastErr)
	}
	if od.lastErr != "" {
		return "idle (last error: " + od.lastErr + ")"
	}
	return "idle (no viewers)"
}
