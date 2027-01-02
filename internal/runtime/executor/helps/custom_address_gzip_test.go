package helps

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// gzipUpstream answers by whether the body came compressed, and keeps how each one came.
type gzipUpstream struct {
	*httptest.Server
	mu     sync.Mutex
	came   []string
	answer func(came string, count int) int // 0 closes the line without an answer.
}

func newGzipUpstream(t *testing.T, want []byte, answer func(came string, count int) int) *gzipUpstream {
	t.Helper()
	u := &gzipUpstream{answer: answer}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		came := "plain"
		if r.Header.Get("Content-Encoding") == "gzip" {
			came = "gzip"
			reader, err := gzip.NewReader(bytes.NewReader(raw))
			if err == nil {
				raw, err = io.ReadAll(reader)
			}
			if err != nil {
				t.Errorf("not gzip: %v", err)
			}
		}
		if !bytes.Equal(raw, want) {
			t.Errorf("body changed: %d bytes, want %d", len(raw), len(want))
		}
		u.mu.Lock()
		u.came = append(u.came, came)
		count := len(u.came)
		u.mu.Unlock()
		status := u.answer(came, count)
		if status == 0 {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, came)
	}))
	t.Cleanup(u.Close)
	return u
}

func largeBody() []byte {
	return []byte(`{"input":"` + strings.Repeat("the same words again and again ", 4000) + `"}`)
}

func marked() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{Attributes: map[string]string{cliproxyauth.AttributeGzipRequests: "true"}}
}

// send returns the status, or 0 when the call failed.
func (u *gzipUpstream) send(ctx context.Context, auth *cliproxyauth.Auth, body []byte) int {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u.URL+"/v1/responses", bytes.NewReader(body))
	resp, err := NewProxyAwareHTTPClient(ctx, nil, auth, 0).Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func accepts(_ string, _ int) int { return http.StatusOK }

func TestCustomAddressGzipOnlyLargeBodiesOfMarkedCredentials(t *testing.T) {
	body := largeBody()
	u := newGzipUpstream(t, body, accepts)
	u.send(t.Context(), marked(), body)
	u.send(t.Context(), &cliproxyauth.Auth{}, body)
	u.send(t.Context(), nil, body)
	small := []byte(`{"input":"hello"}`)
	v := newGzipUpstream(t, small, accepts)
	v.send(t.Context(), marked(), small)
	if want := []string{"gzip", "plain", "plain"}; !reflect.DeepEqual(u.came, want) || !reflect.DeepEqual(v.came, []string{"plain"}) {
		t.Fatalf("came %v and %v", u.came, v.came)
	}
}

func TestCustomAddressGzipWhatAnAddressTeaches(t *testing.T) {
	refuses := func(status int) func(string, int) int {
		return func(came string, _ int) int {
			if came == "gzip" {
				return status
			}
			return http.StatusOK
		}
	}
	for _, test := range []struct {
		name   string
		answer func(string, int) int
		got    []int    // What the callers get, one after another.
		came   []string // What the address sees.
	}{
		{"takes it", accepts, []int{200, 200}, []string{"gzip", "gzip"}},
		// Nothing ran, so the same call is answered, and the address is not asked again.
		{"refuses with 415", refuses(415), []int{200, 200, 200}, []string{"gzip", "plain", "plain", "plain"}},
		{"refuses with a vague 400", refuses(400), []int{200, 200, 200}, []string{"gzip", "plain", "plain", "plain"}},
		{"refuses with 422", refuses(422), []int{200, 200, 200}, []string{"gzip", "plain", "plain", "plain"}},
		// It may have run: one call fails, as any does, and the next one shows why.
		{"breaks with 500", refuses(500), []int{500, 200, 200}, []string{"gzip", "plain", "plain"}},
		{"a guard forbids it", refuses(403), []int{403, 200, 200}, []string{"gzip", "plain", "plain"}},
		{"a guard closes the line", refuses(0), []int{0, 200, 200}, []string{"gzip", "plain", "plain"}},
		// The request itself was wrong. Sent twice once, not at every call, and nothing is concluded.
		{"a wrong request", func(_ string, count int) int {
			if count <= 3 {
				return 400
			}
			return 200
		}, []int{400, 400, 200, 200}, []string{"gzip", "plain", "plain", "gzip", "gzip"}},
		{"refused before and refused now", func(came string, count int) int {
			if count <= 2 || came == "gzip" {
				return 400
			}
			return 200
		}, []int{400, 200, 200, 200}, []string{"gzip", "plain", "plain", "gzip", "plain", "plain"}},
		{"key, balance, model and pace say nothing", func(_ string, count int) int {
			return []int{401, 402, 404, 429, 200}[count-1]
		}, []int{401, 402, 404, 429, 200}, []string{"gzip", "gzip", "gzip", "gzip", "gzip"}},
		// An outage of an address that has taken it does not end the saving.
		{"an outage", func(_ string, count int) int {
			if count >= 2 && count <= 5 {
				return 503
			}
			return 200
		}, []int{200, 503, 503, 503, 503, 200, 200, 200}, []string{"gzip", "gzip", "plain", "gzip", "plain", "gzip", "gzip", "gzip"}},
		{"an outage that ends with a plain one", func(_ string, count int) int {
			if count == 2 {
				return 503
			}
			return 200
		}, []int{200, 503, 200, 200, 200}, []string{"gzip", "gzip", "plain", "gzip", "gzip"}},
		// The same address behind another server from now on.
		{"takes it no longer", func(came string, count int) int {
			if count > 1 && came == "gzip" {
				return 400
			}
			return 200
		}, []int{200, 200, 200, 200}, []string{"gzip", "gzip", "plain", "gzip", "plain", "plain"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := largeBody()
			u := newGzipUpstream(t, body, test.answer)
			var got []int
			for range test.got {
				got = append(got, u.send(t.Context(), marked(), body))
			}
			if !reflect.DeepEqual(got, test.got) || !reflect.DeepEqual(u.came, test.came) {
				t.Fatalf("got %v, want %v\ncame %v\nwant %v", got, test.got, u.came, test.came)
			}
		})
	}
}

// One that failed in the same outage, and is heard only after a later one has shown that all is well.
func TestCustomAddressGzipAFailureFromBeforeSaysNothing(t *testing.T) {
	body := largeBody()
	asked, heard := make(chan struct{}), make(chan struct{})
	u := newGzipUpstream(t, body, func(_ string, count int) int {
		switch count {
		case 2:
			close(asked)
			<-heard
			return http.StatusServiceUnavailable
		case 3:
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	})
	u.send(t.Context(), marked(), body)
	late := make(chan int)
	go func() { late <- u.send(t.Context(), marked(), body) }()
	<-asked
	u.send(t.Context(), marked(), body) // Fails too.
	u.send(t.Context(), marked(), body) // As it is, and succeeds: one sign against compression.
	close(heard)
	<-late
	for range 2 {
		u.send(t.Context(), marked(), body)
	}
	if want := []string{"gzip", "gzip", "gzip", "plain", "gzip", "gzip"}; !reflect.DeepEqual(u.came, want) {
		t.Fatalf("came %v\nwant %v", u.came, want)
	}
}

// Two calls fall back to plain, a third is answered compressed meanwhile: what the two find out is older than that.
func TestCustomAddressGzipAFallbackFromBeforeSaysNothing(t *testing.T) {
	body := largeBody()
	fellBack, goOn := make(chan struct{}, 2), make(chan struct{})
	var refused atomic.Int32
	u := newGzipUpstream(t, body, func(came string, count int) int {
		if came == "gzip" && count > 1 && refused.Add(1) <= 2 {
			return http.StatusBadRequest
		}
		if came == "plain" {
			fellBack <- struct{}{}
			<-goOn
		}
		return http.StatusOK
	})
	u.send(t.Context(), marked(), body)
	var calls sync.WaitGroup
	for range 2 {
		calls.Go(func() { u.send(t.Context(), marked(), body) })
	}
	<-fellBack
	<-fellBack
	u.send(t.Context(), marked(), body)
	close(goOn)
	calls.Wait()
	before := len(u.came)
	u.send(t.Context(), marked(), body)
	if got := u.came[before:]; !reflect.DeepEqual(got, []string{"gzip"}) {
		t.Fatalf("came %v, in all %v", got, u.came)
	}
}

func TestCustomAddressGzipAStoppedCallSaysNothing(t *testing.T) {
	body := largeBody()
	asked, done := make(chan struct{}), make(chan struct{})
	u := newGzipUpstream(t, body, func(_ string, count int) int {
		if count == 1 {
			close(asked)
			<-done
		}
		return http.StatusOK
	})
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan int)
	go func() { stopped <- u.send(ctx, marked(), body) }()
	<-asked
	stop()
	if got := <-stopped; got != 0 {
		t.Fatalf("the stopped call got %d", got)
	}
	close(done)
	u.send(t.Context(), marked(), body)
	if want := []string{"gzip", "gzip"}; !reflect.DeepEqual(u.came, want) {
		t.Fatalf("came %v, want %v", u.came, want)
	}
}

func BenchmarkGzipRequest(b *testing.B) {
	body := largeBody()
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1/", bytes.NewReader(body))
	for b.Loop() {
		if gzipRequest(req) == nil {
			b.Fatal("not compressed")
		}
	}
}
