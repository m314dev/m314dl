// Package httpx is the shared HTTP layer: default headers, cookies, proxy, and
// retries with exponential backoff that also cover a failure while reading
// the body.
package httpx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const DefaultUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

type Options struct {
	Headers    map[string]string
	Proxy      string // http://, https://, socks5:// (user:pass@ supported)
	CookieFile string // Netscape cookies.txt
	Insecure   bool   // skip TLS certificate checks; only when the user asks for it
	Timeout    time.Duration
	Retries    int // extra attempts per request, after the first
}

type Client struct {
	// The transport, headers and retry count live behind one pointer so that
	// Replace can swap all three at once under requests in flight: a request
	// that has started keeps the set it started with, the next one takes the
	// new set. That is how a restream follows a source whose headers, cookies
	// or proxy change without stopping.
	s atomic.Pointer[clientState]

	// Traffic counters for the life of the Client, across any Replace.
	bytes, requests, errors atomic.Int64
}

type clientState struct {
	hc      *http.Client
	headers map[string]string
	retries int
	limits  idleLimits
	retired atomic.Bool // Replace has put another set in its place
	slow    atomic.Bool // the last live playlist took longer than limits.live
}

// idleLimits is how long a request may wait for its next byte before it is
// given up. A connection can go silent without ever failing: a proxy that died
// keeps it open, and nothing in net/http ends it.
type idleLimits struct {
	// fetch is for a document read whole: a manifest, a key, an init.
	fetch time.Duration
	// live is for a live playlist. The feeder waits for it, and past a few
	// segments of waiting the channel has nothing left to play.
	live time.Duration
	// retired is for any request still on a transport Replace has retired: a
	// silent one is most likely why it was replaced.
	retired time.Duration
	// check is how often a request in flight is looked at.
	check time.Duration
}

var defaultLimits = idleLimits{fetch: 30 * time.Second, live: 10 * time.Second, retired: 5 * time.Second, check: time.Second}

// flight is one request, and since when its caller has been waiting for bytes
// (Unix nanoseconds, 0 while it is not). Waiting is what counts, not silence:
// a caller that pauses between reads has not lost its connection.
type flight struct {
	waiting atomic.Int64
	cancel  context.CancelFunc
}

// watch gives the request up once it has waited longer than idle (0 = no
// limit), or than the retired limit on a retired transport. It ends with ctx, which
// closing the body cancels.
func (f *flight) watch(ctx context.Context, s *clientState, idle time.Duration) {
	t := time.NewTicker(s.limits.check)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		since := f.waiting.Load()
		if since == 0 {
			continue
		}
		waited := time.Since(time.Unix(0, since))
		if idle > 0 && waited > idle || waited > s.limits.retired && s.retired.Load() {
			f.cancel()
			return
		}
	}
}

// Replace makes c behave like n from now on: n's transport, headers, proxy,
// cookies and retry count. Requests already running finish on the old
// transport, whose idle connections are then closed; one that is getting no
// bytes there is given up after a few seconds, for its caller to retry on the
// new one. n itself is left as it was, so the caller may drop it.
func (c *Client) Replace(n *Client) {
	old := c.s.Swap(n.s.Load())
	if old != nil && old.hc != nil {
		old.retired.Store(true)
		old.hc.CloseIdleConnections()
	}
}

// Traffic reports what this client has moved since it was made: response body
// bytes read by callers, requests sent, and requests that failed (a transport
// error or a 4xx/5xx status).
func (c *Client) Traffic() (bytes, requests, errors int64) {
	return c.bytes.Load(), c.requests.Load(), c.errors.Load()
}

// countingBody adds every byte a caller reads from a response body to the
// client's byte counter. Counting at the read, not from Content-Length, is
// what makes a chunked live body count as well as a sized segment. It also
// tells the request's watch when the caller is waiting.
type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
	f *flight
}

func (b countingBody) Read(p []byte) (int, error) {
	b.f.waiting.Store(time.Now().UnixNano())
	n, err := b.ReadCloser.Read(p)
	b.f.waiting.Store(0)
	b.n.Add(int64(n))
	return n, err
}

func (b countingBody) Close() error {
	err := b.ReadCloser.Close()
	b.f.cancel()
	return err
}

func New(o Options) (*Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxConnsPerHost = 0
	// Keep many connections open in the idle pool, so that many parallel
	// requests reuse their TCP and TLS sessions instead of doing a new handshake
	// per segment. The pool is sized well above the usual -t so several streams
	// downloading at once (video, audio, subtitles) do not keep closing and
	// reopening connections.
	tr.MaxIdleConns = 512
	tr.MaxIdleConnsPerHost = 256
	// HTTP/2 is turned off on purpose. When a CDN offers h2, Go sends every
	// parallel segment request over ONE TCP connection (h2 multiplexes them).
	// The speed of a single TCP connection is limited by round-trip time and
	// packet loss (roughly MSS/(RTT·√loss)), so on a real CDN one connection
	// cannot fill the pipe. This is invisible on localhost, where RTT is about
	// 0, and crippling over the network. HTTP/1.1 instead opens one connection
	// per request in flight, which gives N independent TCP flows (what N_m3u8DL,
	// aria2 and yt-dlp do) and about N times the total throughput.
	//
	// Turning h2 off takes BOTH steps. An empty (non-nil) TLSNextProto stops
	// Go's automatic h2 upgrade, AND the ALPN offer must list only http/1.1.
	// Without the second step the server still picks h2 over TLS and answers
	// with HTTP/2 frames that Go then tries to parse as HTTP/1.1 ("malformed
	// HTTP response \x00\x00..").
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	tr.TLSClientConfig = &tls.Config{
		NextProtos:         []string{"http/1.1"},
		InsecureSkipVerify: o.Insecure,
	}
	if o.Proxy != "" {
		pu, err := url.Parse(o.Proxy)
		if err != nil {
			return nil, fmt.Errorf("bad proxy url: %w", err)
		}
		tr.Proxy = http.ProxyURL(pu)
	}
	// A data: URL carries its own payload inside the URL. A manifest can hold
	// an inline init segment this way (Smooth Streaming synthesizes one), and
	// the engine fetches it through this same client, retries included, with no
	// special case.
	tr.RegisterProtocol("data", dataTransport{})
	hc := &http.Client{Transport: tr, Timeout: o.Timeout, CheckRedirect: noReferer}
	if o.CookieFile != "" {
		jar, err := loadNetscapeCookies(o.CookieFile)
		if err != nil {
			return nil, err
		}
		hc.Jar = jar
	} else {
		// An in-memory cookie jar, so a Set-Cookie on the manifest response is
		// sent along with the segment requests. Disney+ hands out an `hdntl`
		// auth cookie on the manifest response and every segment answers 403
		// without it. The manifest is fetched first through this same client,
		// so the cookie is already stored by the time the segments download.
		hc.Jar, _ = cookiejar.New(nil)
	}
	headers := map[string]string{"User-Agent": DefaultUA}
	for k, v := range o.Headers {
		headers[http.CanonicalHeaderKey(k)] = v
	}
	r := o.Retries
	if r <= 0 {
		r = 5
	}
	c := &Client{}
	c.s.Store(&clientState{hc: hc, headers: headers, retries: r, limits: defaultLimits})
	return c, nil
}

// dataTransport serves data:[<mediatype>][;base64],<payload> URLs (RFC 2397)
// as a 200 response. A Range header is ignored: the payload is tiny, and the
// caller already copes with a server that answers a ranged request with the
// whole body.
type dataTransport struct{}

func (dataTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	meta, payload, ok := strings.Cut(req.URL.Opaque, ",")
	if !ok {
		return nil, fmt.Errorf("data: URL has no payload")
	}
	var body []byte
	if strings.HasSuffix(meta, ";base64") {
		b, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, fmt.Errorf("data: URL: %w", err)
		}
		body, meta = b, strings.TrimSuffix(meta, ";base64")
	} else {
		s, err := url.PathUnescape(payload)
		if err != nil {
			return nil, fmt.Errorf("data: URL: %w", err)
		}
		body = []byte(s)
	}
	if meta == "" {
		meta = "text/plain"
	}
	return &http.Response{
		Status: "200 OK", StatusCode: http.StatusOK,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:        http.Header{"Content-Type": {meta}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

// maxRedirects matches the default limit in net/http. Replacing CheckRedirect
// would otherwise silently remove that limit.
const maxRedirects = 10

// noReferer follows redirects without the Referer header that net/http adds on
// its own.
//
// Go sets `Referer: <previous url>` on every request it makes while following
// a redirect. CDN URLs that carry an access token reject a request with one:
// a live DASH manifest behind Akamai answers 200 when fetched directly and 403
// through Go's redirect, from the same address, in the same second, with
// otherwise identical headers. The failure looks nothing like its cause. The
// 403 body parses as a manifest with no PSSH, so a DRM source simply never
// finds a key, and a clear one reports the source as unavailable.
//
// A downloader has no business inventing a Referer the caller did not set, so
// Go's is always removed. A Referer the caller did set is carried through the
// redirect like any other header: some sources redirect to a host that answers
// 403 without it.
func noReferer(req *http.Request, via []*http.Request) error {
	req.Header.Del("Referer")
	if ref := via[0].Header.Get("Referer"); ref != "" {
		req.Header.Set("Referer", ref)
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// Do sends a request after filling in the default headers. The caller must
// close the response's body.
func (c *Client) Do(req *http.Request) (*http.Response, error) { return c.do(req, 0) }

// do is Do, giving the request up when it waits longer than idle for a byte.
func (c *Client) do(req *http.Request, idle time.Duration) (*http.Response, error) {
	s := c.s.Load()
	for k, v := range s.headers {
		if req.Header.Get(k) == "" {
			req.Header.Set(k, v)
		}
	}
	c.requests.Add(1)
	ctx, cancel := context.WithCancel(req.Context())
	f := &flight{cancel: cancel}
	f.waiting.Store(time.Now().UnixNano())
	go f.watch(ctx, s, idle)
	resp, err := s.hc.Do(req.WithContext(ctx))
	f.waiting.Store(0)
	if err != nil {
		cancel()
		c.errors.Add(1)
		return nil, err
	}
	if resp.StatusCode >= 400 {
		c.errors.Add(1)
	}
	resp.Body = countingBody{resp.Body, &c.bytes, f}
	return resp, nil
}

// Retries returns the configured number of retries per request.
func (c *Client) Retries() int { return c.s.Load().retries }

// Retriable reports whether a status is worth retrying. It is exported for
// streaming callers that run their own retry loop.
func Retriable(status int) bool { return retriable(status) }

// ParseRetryAfter parses a Retry-After header value (the exported form).
func ParseRetryAfter(v string) time.Duration { return parseRetryAfter(v) }

// RangeGet sends a single GET with the given Range header (default headers,
// cookies and proxy applied) and returns the response for streaming. The
// caller owns resp.Body and runs its own retry loop. Redirects and headers
// behave exactly as they do for the shared client; there is nothing extra.
func (c *Client) RangeGet(ctx context.Context, rawURL, rangeHdr string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if rangeHdr != "" {
		req.Header.Set("Range", rangeHdr)
	}
	return c.Do(req)
}

// retriable reports whether an HTTP status is worth retrying.
func retriable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusRequestTimeout,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

type StatusError struct {
	Code       int
	URL        string
	RetryAfter time.Duration // from the Retry-After header; 0 when absent
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Code, e.URL) }

// FetchBytes GETs a URL (with a Range header when rangeHdr is set) and returns
// the whole body plus the final URL after redirects.
func (c *Client) FetchBytes(ctx context.Context, rawURL, rangeHdr string) ([]byte, string, error) {
	body, finalURL, _, err := c.FetchBytesEx(ctx, rawURL, rangeHdr)
	return body, finalURL, err
}

// FetchLive is FetchBytes for the playlist or manifest of a live stream. It
// stops retrying once Replace is called: the source has most likely changed
// with the transport, and the caller has to read its new link.
//
// A first wait past the live limit is most likely a lost connection. A second
// one is a source or proxy that is only slow, and giving up on it every time
// would leave the channel with nothing: it gets the longer limit until it
// answers in time again.
func (c *Client) FetchLive(ctx context.Context, rawURL string) (body []byte, finalURL string, err error) {
	finalURL = rawURL
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	s := c.s.Load()
	patient := s.slow.Load()
	_, err = c.retry(ctx, func() error {
		idle, start := s.limits.live, time.Now()
		if patient {
			idle = s.limits.fetch
		}
		var err error
		body, finalURL, err = c.fetchOnce(ctx, rawURL, "", idle)
		if late := time.Since(start) > s.limits.live; late || err == nil {
			patient = late
			s.slow.Store(late)
		}
		if err != nil && s.retired.Load() {
			stop()
		}
		return err
	})
	return body, finalURL, err
}

// FetchBytesEx is FetchBytes plus a pressure count: how many times the server
// pushed back with a retriable status (429, 503, and so on). The concurrency
// controller uses it to slow down before those retries turn into failures.
// Retries cover connection errors, retriable statuses AND errors partway
// through reading the body. They back off exponentially with jitter and honor
// a Retry-After header when present.
func (c *Client) FetchBytesEx(ctx context.Context, rawURL, rangeHdr string) (body []byte, finalURL string, pressure int, err error) {
	finalURL = rawURL
	pressure, err = c.retry(ctx, func() error {
		var err error
		body, finalURL, err = c.fetchOnce(ctx, rawURL, rangeHdr, c.s.Load().limits.fetch)
		return err
	})
	if err != nil {
		return nil, finalURL, pressure, err
	}
	return body, finalURL, pressure, nil
}

// Open GETs a URL (with a Range header when rangeHdr is set) using the same
// retry policy as FetchBytes, and hands back the response with its body
// unread. It is for a caller that needs the headers before deciding whether to
// read the body at all. The caller owns resp.Body, and a read error partway
// through the body is the caller's to handle.
func (c *Client) Open(ctx context.Context, rawURL, rangeHdr string) (*http.Response, error) {
	var resp *http.Response
	_, err := c.retry(ctx, func() error {
		var err error
		resp, err = c.openOnce(ctx, rawURL, rangeHdr, 0)
		return err
	})
	return resp, err
}

// retry runs op until it succeeds, fails for good (a non-retriable status),
// runs out of attempts, or ctx ends. The wait between attempts doubles each
// time with some random jitter added, and a Retry-After header is honored up
// to a cap. It returns how many times the server pushed back with a retriable
// status.
func (c *Client) retry(ctx context.Context, op func() error) (pressure int, err error) {
	backoff := 500 * time.Millisecond
	for attempt := 0; ; attempt++ {
		if err = op(); err == nil {
			return pressure, nil
		}
		var se *StatusError
		isStatus := errors.As(err, &se)
		if isStatus && retriable(se.Code) {
			pressure++ // the server pushed back; count it even if we recover
		}
		permanent := isStatus && !retriable(se.Code) || errors.Is(err, ErrTooBig)
		if permanent || attempt >= c.Retries() || ctx.Err() != nil {
			return pressure, err
		}
		wait := backoff + time.Duration(rand.Int64N(int64(backoff/2)))
		if isStatus && se.RetryAfter > 0 { // honor Retry-After, capped
			wait = se.RetryAfter
			if wait > 30*time.Second {
				wait = 30 * time.Second
			}
		}
		select {
		case <-ctx.Done():
			return pressure, ctx.Err()
		case <-time.After(wait):
		}
		if backoff < 8*time.Second {
			backoff *= 2
		}
	}
}

// openOnce sends one GET. A 4xx or 5xx status becomes a StatusError, with the
// body drained and closed.
func (c *Client) openOnce(ctx context.Context, rawURL, rangeHdr string, idle time.Duration) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if rangeHdr != "" {
		req.Header.Set("Range", rangeHdr)
	}
	resp, err := c.do(req, idle)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, &StatusError{Code: resp.StatusCode, URL: rawURL, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	return resp, nil
}

// FinalURL returns the URL a response was served from, after any redirects.
func FinalURL(resp *http.Response, fallback string) string {
	if resp.Request != nil && resp.Request.URL != nil {
		return resp.Request.URL.String()
	}
	return fallback
}

// maxBody is the most a body read whole may hold. FetchBytes and FetchLive
// bring playlists, pages, keys, init segments and single media segments, and
// none of those comes near it. A body that goes past it is a stream that never
// ends or a file, and reading on would fill the memory until the process is
// killed. It is a var so tests can shorten it.
var maxBody int64 = 64 << 20

// ErrTooBig is the error for a body over the limit. It is not retried: the
// next answer would be just as long.
var ErrTooBig = errors.New("the body is too big to be read whole")

func (c *Client) fetchOnce(ctx context.Context, rawURL, rangeHdr string, idle time.Duration) ([]byte, string, error) {
	resp, err := c.openOnce(ctx, rawURL, rangeHdr, idle)
	if err != nil {
		return nil, rawURL, err
	}
	defer resp.Body.Close()
	final := FinalURL(resp, rawURL)
	tooBig := resp.ContentLength > maxBody
	var b []byte
	if !tooBig {
		if b, err = io.ReadAll(io.LimitReader(resp.Body, maxBody+1)); err != nil {
			return nil, final, fmt.Errorf("read body: %w", err)
		}
		tooBig = int64(len(b)) > maxBody
	}
	if tooBig {
		return nil, final, fmt.Errorf("%w (over %d MiB): %s", ErrTooBig, maxBody>>20, rawURL)
	}
	return b, final, nil
}

// parseRetryAfter reads a Retry-After header, which holds either a number of
// seconds or an HTTP date.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// Head sends a HEAD request. There are no retries; callers treat a failure as
// "unknown".
func (c *Client) Head(ctx context.Context, rawURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return resp, nil
}

// loadNetscapeCookies reads a Netscape cookies.txt file into a static jar.
func loadNetscapeCookies(path string) (http.CookieJar, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	jar := &staticJar{byHost: map[string][]*http.Cookie{}}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		line = strings.TrimPrefix(line, "#HttpOnly_")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 7 {
			continue
		}
		exp, _ := strconv.ParseInt(parts[4], 10, 64)
		ck := &http.Cookie{
			Domain: strings.TrimPrefix(parts[0], "."),
			Path:   parts[2],
			Secure: parts[3] == "TRUE",
			Name:   parts[5],
			Value:  parts[6],
		}
		if exp > 0 {
			ck.Expires = time.Unix(exp, 0)
		}
		jar.byHost[ck.Domain] = append(jar.byHost[ck.Domain], ck)
	}
	return jar, sc.Err()
}

// staticJar matches cookies by domain suffix. It is read-only once loaded.
// ponytail: Set-Cookie headers are not stored; swap in net/http/cookiejar
// seeded from the file if server-set cookies ever matter.
type staticJar struct {
	byHost map[string][]*http.Cookie
}

func (j *staticJar) SetCookies(*url.URL, []*http.Cookie) {}

func (j *staticJar) Cookies(u *url.URL) []*http.Cookie {
	host := u.Hostname()
	var out []*http.Cookie
	for dom, cks := range j.byHost {
		if host == dom || strings.HasSuffix(host, "."+dom) {
			for _, c := range cks {
				if c.Path == "" || strings.HasPrefix(u.Path, c.Path) {
					if c.Secure && u.Scheme != "https" {
						continue
					}
					out = append(out, c)
				}
			}
		}
	}
	return out
}
