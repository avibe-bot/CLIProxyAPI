package helps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/klauspost/compress/gzip"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// Below this, one round trip carries the body either way.
	customGzipMinBytes = 32 << 10
	customGzipMaxBytes = 128 << 20
)

// gzipAddress is what one address has shown about compressed request bodies.
// It lives in memory: a restart asks again.
type gzipAddress struct {
	// proven: it has answered a compressed request.
	proven bool
	// against counts requests that succeeded as they are right after a compressed one had failed.
	against int
	// next is how the next request goes.
	next gzipNext
	// turn moves with everything learned, so that a failure from before says nothing any more.
	turn int
}

type gzipNext uint8

const (
	gzipCompress gzipNext = iota
	// gzipTest: as it is, and its success speaks against compression.
	gzipTest
	// gzipPause: as it is, and nothing follows from it. The last request was refused both ways.
	gzipPause
)

// plain reports whether the address is done with compression. One that has taken
// it before is given a second chance, or every outage would end the saving.
func (a *gzipAddress) plain() bool {
	return a.against >= 2 || (a.against == 1 && !a.proven)
}

// speaksAgainst counts a request that succeeded as it is where a compressed one had failed,
// unless something newer has been learned since it set out.
func (a *gzipAddress) speaksAgainst(turn int) {
	if a.turn == turn {
		a.against++
		a.turn++
	}
}

// gzipAddresses is shared by every client: clients are made per request.
type gzipAddresses struct {
	mu    sync.Mutex
	known map[string]*gzipAddress
}

var customGzipAddresses = &gzipAddresses{known: make(map[string]*gzipAddress)}

func (g *gzipAddresses) with(key string, do func(*gzipAddress)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	address := g.known[key]
	if address == nil {
		address = &gzipAddress{}
		g.known[key] = address
	}
	do(address)
}

// customAddressGzip compresses large request bodies to addresses nobody vouches for.
//
// A 400, 415 or 422 says that nothing ran, so the same request goes once more as it
// is. Any other failure is returned and only decides how the next request goes: it
// may have run, and sending it twice could cost twice.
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
	var next gzipNext
	var plain bool
	var turn int
	t.addresses.with(key, func(a *gzipAddress) {
		plain, next, turn = a.plain(), a.next, a.turn
		a.next = gzipCompress // One request tries it, not all that are under way.
	})
	if plain {
		return base.RoundTrip(req)
	}
	var compressed *http.Request
	if next == gzipCompress {
		compressed = gzipRequest(req)
	}
	if compressed == nil {
		resp, err := base.RoundTrip(req)
		if next == gzipTest && answered(resp, err) {
			t.addresses.with(key, func(a *gzipAddress) { a.speaksAgainst(turn) })
		}
		return resp, err
	}
	resp, err := base.RoundTrip(compressed)
	if err == nil && refusedUnread(resp.StatusCode) && req.Context().Err() == nil {
		_ = resp.Body.Close()
		resp, err = base.RoundTrip(req)
		t.addresses.with(key, func(a *gzipAddress) {
			if answered(resp, err) {
				a.speaksAgainst(turn)
				log.Infof("custom address answered only without compression: %s", req.URL.Host)
			} else if a.turn == turn {
				a.next = gzipPause
				a.turn++
			}
		})
		return resp, err
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	t.addresses.with(key, func(a *gzipAddress) {
		switch {
		case answered(resp, err):
			a.proven, a.against = true, 0
			a.turn++
		case a.turn == turn && doubtsCompression(req.Context(), resp, err):
			a.next = gzipTest
		}
	})
	return resp, err
}

func answered(resp *http.Response, err error) bool {
	return err == nil && resp.StatusCode < http.StatusMultipleChoices
}

// refusedUnread reports whether status says that the request was not understood, so that nothing ran.
func refusedUnread(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnsupportedMediaType || status == http.StatusUnprocessableEntity
}

// doubtsCompression reports whether a failure may come from the compression: a server that
// breaks on what it cannot read, or a guard that forbids it or closes the line.
func doubtsCompression(ctx context.Context, resp *http.Response, err error) bool {
	if err != nil {
		return ctx.Err() == nil && !errors.Is(err, context.Canceled)
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusNotFound, http.StatusTooManyRequests:
		return false // About the key, the balance, the model or the pace.
	}
	return true
}

func gzipRequest(req *http.Request) *http.Request {
	reader, err := req.GetBody()
	if err != nil {
		return nil
	}
	defer func() { _ = reader.Close() }()
	var buf bytes.Buffer
	buf.Grow(int(req.ContentLength / 3))
	writer, _ := customGzipWriters.Get().(*gzip.Writer)
	writer.Reset(&buf)
	n, errCopy := io.Copy(writer, io.LimitReader(reader, customGzipMaxBytes+1))
	errClose := writer.Close()
	writer.Reset(io.Discard)
	customGzipWriters.Put(writer)
	if errCopy != nil || errClose != nil || n != req.ContentLength || int64(buf.Len())*10 > n*9 {
		return nil
	}
	out := req.Clone(req.Context())
	for name := range out.Header {
		if strings.EqualFold(name, "Content-Length") {
			delete(out.Header, name)
		}
	}
	out.Header.Set("Content-Encoding", "gzip")
	out.ContentLength = int64(buf.Len())
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf.Bytes())), nil }
	out.Body, _ = out.GetBody()
	return out
}

var customGzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}
