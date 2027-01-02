package helps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/gzip"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Large request bodies go out compressed to addresses nobody vouches for, and the address
// shows whether it takes them. What counts is an answer, not a status: a relay that cannot
// read the body may say so with 400, with 404 for a model it did not find, with 200 and an
// error inside, by closing the line, or not at all.
//
// A request that may have run is never sent twice. Its failure only decides how the next
// one goes: as it is, and if that succeeds, compression was the reason.
//
// Two mistakes are possible, and they are not equal. An answer not recognized as one costs
// the saving. An error taken for an answer would cost the chat. So only the known shapes of
// an answer count as one, and a request that went as it is is judged by its status alone.

const (
	// Below this, one round trip carries the body either way. Above it there are images, which do not shrink.
	customGzipMinBytes = 32 << 10
	customGzipMaxBytes = 32 << 20
	// A call stopped by its caller says something only after this long without an answer.
	customGzipSilence = 20 * time.Second
	// How long an address is left alone at first. The second time in a row it is until a restart.
	customGzipPause = time.Hour
	// So much of an answer is looked at: a Responses stream repeats the instructions first.
	customGzipPeek = 64 << 10
	// Addresses are few. Whoever puts something changing into the path starts again now and then.
	customGzipAddressesMax = 1000
)

type gzipMode uint8

const (
	// gzipQuiet: as it is, and nothing follows from it.
	gzipQuiet gzipMode = iota
	// gzipTry: compressed.
	gzipTry
	// gzipTest: as it is, because a compressed one failed. Its success speaks against compression.
	gzipTest
)

// gzipAddress is what one address has shown. It lives in memory: a restart asks again.
type gzipAddress struct {
	proven   bool      // It has answered a compressed request.
	trying   bool      // While it has not, one request at a time finds out. The others go as they are.
	next     gzipMode  // How the next request goes.
	unclear  int       // Unclear refusals since then.
	signs    int       // Tests that succeeded since the last compressed answer.
	closings int       // How often it was given up since then.
	until    time.Time // Given up until then.
	turn     int       // Moves with everything learned, so that what was under way before says nothing any more.
}

func (a *gzipAddress) begin(now time.Time) gzipMode {
	if a.closings > 1 || now.Before(a.until) || (!a.proven && a.trying) {
		return gzipQuiet
	}
	mode := a.next
	a.next = gzipTry
	a.trying = mode != gzipQuiet
	return mode
}

// gzipVerdict is what came of one request.
type gzipVerdict uint8

const (
	gzipSaysNothing gzipVerdict = iota
	gzipAnswered
	gzipFailed
	// gzipUnclear: about the key, the balance, the model or the pace, as it seems.
	gzipUnclear
	// gzipBothRefused: compressed and as it is, so the request was wrong. Not sent twice at every call from then on.
	gzipBothRefused
)

func (a *gzipAddress) learn(mode gzipMode, turn int, verdict gzipVerdict, now time.Time) {
	if mode == gzipQuiet {
		return
	}
	a.trying = false
	if mode == gzipTry && verdict == gzipAnswered {
		*a = gzipAddress{proven: true, next: gzipTry, turn: a.turn}
		a.turn++
		return
	}
	if a.turn != turn {
		return
	}
	switch {
	case mode == gzipTry && verdict == gzipUnclear && a.unclear < 2:
		a.unclear++
	case mode == gzipTry && (verdict == gzipFailed || verdict == gzipUnclear):
		// One of them may be what it says. Three in a row may come from a new server that reads nothing.
		a.next, a.unclear = gzipTest, 0
	case mode == gzipTry && verdict == gzipBothRefused:
		a.next = gzipQuiet
	case mode == gzipTest && verdict == gzipAnswered:
		a.turn++
		a.signs++
		// One that has taken it before may just have had an outage.
		if a.signs > 1 || !a.proven {
			a.proven, a.signs = false, 0
			a.closings++
			a.until = now.Add(customGzipPause)
		}
	}
}

type gzipAddresses struct {
	mu    sync.Mutex
	known map[string]*gzipAddress
	now   func() time.Time
}

// customGzipAddresses is shared by every client: clients are made per request.
var customGzipAddresses = &gzipAddresses{known: make(map[string]*gzipAddress), now: time.Now}

func (g *gzipAddresses) with(key string, do func(a *gzipAddress, now time.Time)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	address := g.known[key]
	if address == nil {
		if len(g.known) >= customGzipAddressesMax {
			clear(g.known)
		}
		address = &gzipAddress{next: gzipTry}
		g.known[key] = address
	}
	do(address, g.now())
}

type customAddressGzip struct {
	base      http.RoundTripper
	addresses *gzipAddresses
}

// WithCustomAddressGzip wraps client when auth is marked for it.
func WithCustomAddressGzip(client *http.Client, auth *cliproxyauth.Auth) *http.Client {
	if client == nil || auth == nil || auth.Attributes[cliproxyauth.AttributeGzipRequests] != "true" {
		return client
	}
	wrapped := *client
	wrapped.Transport = customAddressGzip{base: client.Transport, addresses: customGzipAddresses}
	return &wrapped
}

func (t customAddressGzip) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if req.Method != http.MethodPost || req.GetBody == nil ||
		req.ContentLength < customGzipMinBytes || req.ContentLength > customGzipMaxBytes || hasContentEncodingHeader(req.Header) {
		return base.RoundTrip(req)
	}
	key := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
	var mode gzipMode
	var turn int
	var proven bool
	var began time.Time
	t.addresses.with(key, func(a *gzipAddress, now time.Time) {
		mode, turn, proven, began = a.begin(now), a.turn, a.proven, now
	})
	if mode == gzipQuiet {
		return base.RoundTrip(req)
	}
	learn := func(mode gzipMode, verdict gzipVerdict) {
		t.addresses.with(key, func(a *gzipAddress, now time.Time) {
			closings := a.closings
			a.learn(mode, turn, verdict, now)
			if a.closings > closings {
				log.Infof("custom address answers only without compression: %s", req.URL.Host)
			}
		})
	}
	if mode == gzipTest {
		resp, err := base.RoundTrip(req)
		learn(gzipTest, succeeded(resp, err))
		return resp, err
	}
	compressed, release := gzipRequest(req)
	if compressed == nil {
		learn(gzipTry, gzipSaysNothing)
		return base.RoundTrip(req)
	}
	resp, err := base.RoundTrip(compressed)
	release()
	if err == nil && refusedUnread(resp.StatusCode, proven) && req.Context().Err() == nil {
		// Nothing ran, so the same request goes once more as it is.
		_ = resp.Body.Close()
		resp, err = base.RoundTrip(req)
		if succeeded(resp, err) == gzipAnswered {
			learn(gzipTest, gzipAnswered)
		} else {
			learn(gzipTry, gzipBothRefused)
		}
		return resp, err
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	// Stopped by its caller, it says something only after a long wait without an answer, and only until the address is proven.
	stopped := func() gzipVerdict {
		if !proven && t.addresses.now().Sub(began) >= customGzipSilence {
			return gzipFailed
		}
		return gzipSaysNothing
	}
	switch {
	case err != nil && (req.Context().Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		learn(gzipTry, stopped())
	case err != nil:
		learn(gzipTry, gzipFailed)
	case resp.StatusCode < http.StatusMultipleChoices:
		resp.Body = &gzipWitness{
			ReadCloser: resp.Body, encoding: resp.Header.Get("Content-Encoding"), ctx: req.Context(), stopped: stopped,
			learn: func(verdict gzipVerdict) { learn(gzipTry, verdict) },
		}
	case resp.StatusCode < http.StatusBadRequest:
		learn(gzipTry, gzipSaysNothing) // It points elsewhere, which is an address of its own.
	default:
		learn(gzipTry, failedWith(resp.StatusCode, proven))
	}
	return resp, err
}

func succeeded(resp *http.Response, err error) gzipVerdict {
	if err == nil && resp.StatusCode < http.StatusMultipleChoices {
		return gzipAnswered
	}
	return gzipFailed
}

// refusedUnread reports whether status says that the request was not understood. Once the
// address has taken a compressed one, 400 and 422 are about what the request asks for.
func refusedUnread(status int, proven bool) bool {
	return status == http.StatusUnsupportedMediaType ||
		(!proven && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity))
}

func failedWith(status int, proven bool) gzipVerdict {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusNotFound, http.StatusTooManyRequests:
		if proven {
			return gzipUnclear
		}
	}
	return gzipFailed
}

// gzipWitness looks at the beginning of a successful response as its caller reads it. It
// never waits, and it changes nothing.
type gzipWitness struct {
	io.ReadCloser
	encoding string // Kept, for a reader that decodes takes it out of the header.
	ctx      context.Context
	stopped  func() gzipVerdict
	mu       sync.Mutex
	learn    func(gzipVerdict) // nil once told.
	seen     []byte
}

func (w *gzipWitness) Read(p []byte) (int, error) {
	n, err := w.ReadCloser.Read(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.learn != nil {
		w.seen = append(w.seen, p[:min(n, customGzipPeek-len(w.seen))]...)
		w.look(err != nil || len(w.seen) == customGzipPeek)
	}
	return n, err
}

// Close is often the end: a caller that has read the last event does not wait for more.
func (w *gzipWitness) Close() error {
	w.mu.Lock()
	if w.learn != nil {
		w.look(true)
	}
	w.mu.Unlock()
	return w.ReadCloser.Close()
}

// look tells what the response shows by now. whole: no more will be looked at.
func (w *gzipWitness) look(whole bool) {
	verdict := readAnswer(w.seen, w.encoding, whole)
	if whole && verdict != gzipAnswered && w.ctx.Err() != nil {
		verdict = w.stopped()
	} else if verdict == gzipSaysNothing {
		return
	}
	w.learn(verdict)
	w.learn, w.seen = nil, nil
}

var (
	// Output of a model in the four wire formats, streamed or whole; a token count; images.
	gzipAnswerMarks = []string{
		`"type":"message_start"`, `"type":"content_block_`, `"type":"message"`, `"type":"response.output_item.`, `"output":[{`,
		`"choices":[{`, `"candidates":[{`, `"input_tokens"`, `"totalTokens"`, `"data":[{"url":`, `"data":[{"b64_json":`, `"data":[{"revised_prompt":`,
	}
	gzipErrorMarks = []string{"\nevent:error", `"type":"error"`, `"error":{"`, `"error":"`, `"type":"response.failed"`}
)

// readAnswer judges what has come of a successful response. whole: no more will be looked at.
func readAnswer(seen []byte, encoding string, whole bool) gzipVerdict {
	if !whole && encoding != "" {
		return gzipSaysNothing
	}
	if whole {
		header := http.Header{}
		if encoding != "" {
			header.Set("Content-Encoding", encoding)
		}
		// Without a name it may be compressed all the same. Cut off in the middle, as it must be, it still begins.
		if decoded, err := DecodeResponseBody(io.NopCloser(bytes.NewReader(seen)), header); err == nil {
			seen, _ = io.ReadAll(io.LimitReader(decoded, customGzipPeek))
			_ = decoded.Close()
		}
	}
	text := withoutSpace(seen)
	answer, failure := firstOf(text, gzipAnswerMarks), firstOf(text, gzipErrorMarks)
	switch {
	case answer >= 0 && (failure < 0 || answer < failure): // What an answer speaks of comes after it has begun.
		return gzipAnswered
	case failure >= 0:
		return gzipFailed
	case !whole:
		return gzipSaysNothing
	case len(seen) == customGzipPeek && strings.Contains(text[:min(len(text), 1024)], `"type":"response.created"`):
		return gzipAnswered // It is still repeating what it was told.
	}
	return gzipFailed
}

func firstOf(text string, marks []string) int {
	first := -1
	for _, mark := range marks {
		if at := strings.Index(text, mark); at >= 0 && (first < 0 || at < first) {
			first = at
		}
	}
	return first
}

// withoutSpace joins JSON written over many lines, and keeps the lines of an event stream apart.
func withoutSpace(seen []byte) string {
	var text strings.Builder
	text.Grow(len(seen) + 1)
	for line := range bytes.Lines(seen) {
		line = bytes.TrimSpace(line)
		for _, field := range []string{"event:", "data:", "id:", "retry:", ":"} {
			if bytes.HasPrefix(line, []byte(field)) {
				text.WriteByte('\n')
				break
			}
		}
		for _, b := range line {
			if b != ' ' && b != '\t' {
				text.WriteByte(b)
			}
		}
	}
	return text.String()
}

// gzipRequest returns req with a compressed body, or nil where that does not pay. release
// lets go of the body once the transport needs it for no retry any more.
func gzipRequest(req *http.Request) (*http.Request, func()) {
	reader, err := req.GetBody()
	if err != nil {
		return nil, nil
	}
	defer func() { _ = reader.Close() }()
	var buf bytes.Buffer
	writer, _ := customGzipWriters.Get().(*gzip.Writer)
	writer.Reset(&buf)
	defer func() {
		writer.Reset(io.Discard)
		customGzipWriters.Put(writer)
	}()
	var n int64
	for {
		took, errCopy := io.CopyN(writer, reader, 256<<10)
		n += took
		if errCopy == io.EOF {
			break
		}
		if errCopy != nil || n > req.ContentLength || int64(buf.Len())*10 > n*9 {
			return nil, nil
		}
	}
	if writer.Close() != nil || n != req.ContentLength || int64(buf.Len())*10 > n*9 {
		return nil, nil
	}
	out := req.Clone(req.Context())
	if out.Header == nil {
		out.Header = make(http.Header)
	}
	for name := range out.Header {
		if strings.EqualFold(name, "Content-Length") || strings.EqualFold(name, "Content-Encoding") {
			delete(out.Header, name)
		}
	}
	out.Header.Set("Content-Encoding", "gzip")
	out.ContentLength = int64(buf.Len())
	body := &gzipBody{data: buf.Bytes()}
	out.GetBody = body.open
	out.Body, _ = body.open()
	return out, body.release
}

var customGzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

// gzipBody is not held for as long as an answer streams: HTTP/2 keeps the request until its end.
type gzipBody struct {
	mu   sync.Mutex
	data []byte
}

func (b *gzipBody) open() (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.data == nil {
		return nil, errors.New("compressed request body was released")
	}
	return &gzipBodyReader{reader: bytes.NewReader(b.data)}, nil
}

func (b *gzipBody) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = nil
}

type gzipBodyReader struct {
	mu     sync.Mutex
	reader *bytes.Reader
}

func (r *gzipBodyReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reader == nil {
		return 0, io.EOF
	}
	n, err := r.reader.Read(p)
	if err == io.EOF || r.reader.Len() == 0 {
		r.reader = nil
	}
	return n, err
}

func (r *gzipBodyReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reader = nil
	return nil
}
