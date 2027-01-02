package helps

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const answerText = `{"type":"message","content":[{"type":"text","text":"ok"}]}`

// say is what the address does with one request. Status 0 closes the line, -1 never answers.
type say struct {
	status int
	body   string
}

var (
	answers  = say{200, answerText}
	errorsIn = say{200, `{"error": {"message": "invalid character '\x1f'", "code": 400}}`}
)

func refuses(status int) say { return say{status, `{"error":{"message":"no"}}`} }

// gzipUpstream keeps how each request came and checks that it came whole.
type gzipUpstream struct {
	*httptest.Server
	mu     sync.Mutex
	came   []string
	clock  time.Time
	client *http.Client
}

func newGzipUpstream(t *testing.T, want []byte, does func(came string, count int) say) *gzipUpstream {
	t.Helper()
	u := &gzipUpstream{clock: time.Unix(1_800_000_000, 0)}
	gone := make(chan struct{})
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
		do := does(came, count)
		switch do.status {
		case 0:
			panic(http.ErrAbortHandler)
		case -1:
			select {
			case <-r.Context().Done():
			case <-gone:
			}
			return
		}
		w.WriteHeader(do.status)
		_, _ = io.WriteString(w, do.body)
	}))
	t.Cleanup(func() { close(gone); u.Close() })
	u.client = &http.Client{Transport: customAddressGzip{addresses: &gzipAddresses{known: make(map[string]*gzipAddress), now: u.now}}}
	return u
}

func (u *gzipUpstream) now() time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.clock
}

func (u *gzipUpstream) advance(by time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clock = u.clock.Add(by)
}

func (u *gzipUpstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.came...)
}

// send returns the status, or 0 when the call failed.
func (u *gzipUpstream) send(ctx context.Context, client *http.Client, body []byte) int {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u.URL+"/v1/responses", bytes.NewReader(body))
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func largeBody() []byte {
	return []byte(`{"input":"` + strings.Repeat("the same words again and again ", 4000) + `"}`)
}

func marked() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{Attributes: map[string]string{cliproxyauth.AttributeGzipRequests: "true"}}
}

func always(do say) func(string, int) say { return func(string, int) say { return do } }

func TestCustomAddressGzipOnlyLargeBodiesOfMarkedCredentials(t *testing.T) {
	noise := make([]byte, 96<<10)
	for i, random := 0, rand.New(rand.NewPCG(1, 2)); i < len(noise); i++ {
		noise[i] = byte(random.Uint32())
	}
	for _, test := range []struct {
		name string
		auth *cliproxyauth.Auth
		body []byte
		came string
	}{
		{"marked", marked(), largeBody(), "gzip"},
		{"not marked", &cliproxyauth.Auth{}, largeBody(), "plain"},
		{"nobody", nil, largeBody(), "plain"},
		{"small", marked(), []byte(`{"input":"hello"}`), "plain"},
		{"does not shrink", marked(), noise, "plain"},
	} {
		t.Run(test.name, func(t *testing.T) {
			u := newGzipUpstream(t, test.body, always(answers))
			for _, client := range []*http.Client{
				NewProxyAwareHTTPClient(t.Context(), nil, test.auth, 0), NewUtlsHTTPClient(t.Context(), nil, test.auth, 0),
			} {
				if got := u.send(t.Context(), client, test.body); got != 200 {
					t.Fatalf("got %d", got)
				}
			}
			if want := []string{test.came, test.came}; !reflect.DeepEqual(u.seen(), want) {
				t.Fatalf("came %v, want %v", u.seen(), want)
			}
		})
	}
}

func TestCustomAddressGzipWhatAnAddressTeaches(t *testing.T) {
	takesNone := func(how say) func(string, int) say {
		return func(came string, _ int) say {
			if came == "gzip" {
				return how
			}
			return answers
		}
	}
	nth := func(does map[int]say) func(string, int) say {
		return func(_ string, count int) say {
			if do, ok := does[count]; ok {
				return do
			}
			return answers
		}
	}
	down := refuses(503)
	for _, test := range []struct {
		name string
		does func(string, int) say
		got  []int  // What the callers get, one after another.
		came string // What the address sees: g for compressed, p for plain.
	}{
		{"takes it", always(answers), []int{200, 200, 200}, "ggg"},
		{"takes it, streamed", always(say{200, "event: message_start\ndata: {\"type\": \"message_start\"}\n\n"}), []int{200, 200}, "gg"},

		// Nothing ran, so the same call is answered, and the address is not asked again.
		{"415", takesNone(refuses(415)), []int{200, 200, 200}, "gppp"},
		{"a vague 400", takesNone(refuses(400)), []int{200, 200, 200}, "gppp"},
		{"422", takesNone(refuses(422)), []int{200, 200, 200}, "gppp"},

		// It may have run: one call fails, as any does, and the next one shows why.
		{"500", takesNone(refuses(500)), []int{500, 200, 200}, "gpp"},
		{"a guard forbids it", takesNone(refuses(403)), []int{403, 200, 200}, "gpp"},
		{"a guard closes the line", takesNone(say{}), []int{0, 200, 200}, "gpp"},
		{"finds no model in it", takesNone(refuses(404)), []int{404, 200, 200}, "gpp"},
		{"finds no key in it", takesNone(refuses(401)), []int{401, 200, 200}, "gpp"},
		{"200 with an error inside", takesNone(errorsIn), []int{200, 200, 200}, "gpp"},
		{"200 with an error in the stream", takesNone(say{200, "event: error\ndata: {\"type\":\"error\"}\n\n"}), []int{200, 200, 200}, "gpp"},
		{"200 and a failed response", takesNone(say{200, "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.failed\"}\n\n"}), []int{200, 200, 200}, "gpp"},
		{"200 and garbage", takesNone(say{200, "\x1f\x8b\x08 what it got"}), []int{200, 200, 200}, "gpp"},
		{"200 and a page", takesNone(say{200, "<!doctype html>" + strings.Repeat("<p>welcome</p>", 2000)}), []int{200, 200, 200}, "gpp"},
		{"200 and nothing", takesNone(say{200, ""}), []int{200, 200, 200}, "gpp"},

		// The request itself was wrong. Sent twice once, not at every call, and nothing is concluded.
		{"a wrong request", nth(map[int]say{1: refuses(400), 2: refuses(400), 3: refuses(400)}), []int{400, 400, 200, 200}, "gppgg"},
		{"a wrong one first, and it takes none", func(came string, count int) say {
			if count <= 2 || came == "gzip" {
				return refuses(400)
			}
			return answers
		}, []int{400, 200, 200, 200}, "gppgpp"},

		// Once it has taken one, a refusal is about the request, and an outage is an outage.
		{"key, balance, model and pace", nth(map[int]say{2: refuses(401), 3: refuses(402), 4: refuses(404), 5: refuses(429)}),
			[]int{200, 401, 402, 404, 429, 200, 200}, "ggggpgg"},
		{"a new server that finds no model in it", func(came string, count int) say {
			if count > 1 && came == "gzip" {
				return refuses(404)
			}
			return answers
		}, []int{200, 404, 404, 404, 200, 404, 404, 404, 200, 200, 200}, "ggggpgggppp"},
		{"a wrong request later", nth(map[int]say{2: refuses(400)}), []int{200, 400, 200, 200, 200}, "ggpgg"},
		{"an outage", nth(map[int]say{2: down, 3: down, 4: down, 5: down}), []int{200, 503, 503, 503, 503, 200, 200}, "ggpgpgg"},
		{"an outage that ends with a plain one", nth(map[int]say{2: down}), []int{200, 503, 200, 200, 200}, "ggpgg"},
		{"takes it no longer", func(came string, count int) say {
			if count > 1 && came == "gzip" {
				return refuses(400)
			}
			return answers
		}, []int{200, 400, 200, 400, 200, 200, 200}, "ggpgppp"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := largeBody()
			u := newGzipUpstream(t, body, test.does)
			var got []int
			for range test.got {
				got = append(got, u.send(t.Context(), u.client, body))
			}
			var came strings.Builder
			for _, one := range u.seen() {
				came.WriteByte(one[0])
			}
			if !reflect.DeepEqual(got, test.got) || came.String() != test.came {
				t.Fatalf("got %v, want %v; came %s, want %s", got, test.got, came.String(), test.came)
			}
		})
	}
}

// An address is given up for an hour, the second time in a row for good, and one answer wipes that out.
func TestCustomAddressGzipGivingUpIsNotForEverAtOnce(t *testing.T) {
	body := largeBody()
	takes := false
	u := newGzipUpstream(t, body, func(came string, _ int) say {
		if came == "gzip" && !takes {
			return refuses(500)
		}
		return answers
	})
	course := func(want string, calls int) {
		t.Helper()
		before := len(u.seen())
		for range calls {
			u.send(t.Context(), u.client, body)
		}
		var came strings.Builder
		for _, one := range u.seen()[before:] {
			came.WriteByte(one[0])
		}
		if came.String() != want {
			t.Fatalf("came %s, want %s", came.String(), want)
		}
	}
	course("gppp", 4)
	u.advance(59 * time.Minute)
	course("p", 1)
	u.advance(2 * time.Minute)
	takes = true
	course("ggg", 3)
	takes = false
	course("gpgppp", 6) // It had taken them: two signs, then an hour.
	u.advance(61 * time.Minute)
	course("gpp", 3)
	u.advance(1000 * time.Hour)
	course("pp", 2)
}

// Until it has shown that it takes them, one request at a time finds out.
func TestCustomAddressGzipOneAtATimeFindsOut(t *testing.T) {
	body := largeBody()
	asked, goOn := make(chan struct{}), make(chan struct{})
	u := newGzipUpstream(t, body, func(came string, count int) say {
		if came == "gzip" && count == 1 {
			close(asked)
			<-goOn
		}
		return answers
	})
	first := make(chan int)
	go func() { first <- u.send(t.Context(), u.client, body) }()
	<-asked
	var calls sync.WaitGroup
	for range 5 {
		calls.Go(func() { u.send(t.Context(), u.client, body) })
	}
	calls.Wait()
	close(goOn)
	<-first
	for range 5 {
		calls.Go(func() { u.send(t.Context(), u.client, body) })
	}
	calls.Wait()
	want := []string{"gzip", "plain", "plain", "plain", "plain", "plain", "gzip", "gzip", "gzip", "gzip", "gzip"}
	if got := u.seen(); !reflect.DeepEqual(got, want) {
		t.Fatalf("came %v\nwant %v", got, want)
	}
}

// An address that never answers a compressed one: who stops it after a long silence has shown that.
func TestCustomAddressGzipSilence(t *testing.T) {
	for _, test := range []struct {
		name   string
		waited time.Duration
		then   string
	}{{"stopped at once", time.Second, "gzip"}, {"stopped after a long silence", 21 * time.Second, "plain"}} {
		t.Run(test.name, func(t *testing.T) {
			body := largeBody()
			asked := make(chan struct{}, 1)
			u := newGzipUpstream(t, body, func(came string, count int) say {
				if count == 1 {
					asked <- struct{}{}
					return say{status: -1}
				}
				return answers
			})
			ctx, stop := context.WithCancel(t.Context())
			stopped := make(chan int)
			go func() { stopped <- u.send(ctx, u.client, body) }()
			<-asked
			u.advance(test.waited)
			stop()
			if got := <-stopped; got != 0 {
				t.Fatalf("the stopped call got %d", got)
			}
			u.send(t.Context(), u.client, body)
			if got := u.seen(); got[1] != test.then {
				t.Fatalf("came %v, want %s second", got, test.then)
			}
		})
	}
}

// What was under way before something newer became known says nothing any more.
func TestCustomAddressGzipAFailureFromBeforeSaysNothing(t *testing.T) {
	body := largeBody()
	asked, heard := make(chan struct{}), make(chan struct{})
	u := newGzipUpstream(t, body, func(_ string, count int) say {
		switch count {
		case 2:
			close(asked)
			<-heard
			return refuses(503)
		case 3:
			return refuses(503)
		}
		return answers
	})
	u.send(t.Context(), u.client, body)
	late := make(chan int)
	go func() { late <- u.send(t.Context(), u.client, body) }()
	<-asked
	u.send(t.Context(), u.client, body) // Fails too.
	u.send(t.Context(), u.client, body) // As it is, and answered: one sign against compression.
	close(heard)
	<-late
	for range 2 {
		u.send(t.Context(), u.client, body)
	}
	if want := []string{"gzip", "gzip", "gzip", "plain", "gzip", "gzip"}; !reflect.DeepEqual(u.seen(), want) {
		t.Fatalf("came %v\nwant %v", u.seen(), want)
	}
}

// Nobody waits for the witness: what has come is handed on at once, and the answer stays as it was.
func TestCustomAddressGzipHandsOnEveryEventAtOnce(t *testing.T) {
	body := largeBody()
	next := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		for range 3 {
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
			w.(http.Flusher).Flush()
			<-next
		}
	}))
	defer server.Close()
	resp, err := NewProxyAwareHTTPClient(t.Context(), nil, marked(), 0).Post(server.URL, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	event := make([]byte, len("data: {\"type\":\"response.created\"}\n\n"))
	for range 3 {
		if _, err = io.ReadFull(resp.Body, event); err != nil || !strings.Contains(string(event), "response.created") {
			t.Fatalf("%q, %v", event, err)
		}
		next <- struct{}{}
	}
}

// The real executors take the encoding out of the header before they read, and close once they have the last event.
func TestCustomAddressGzipACallerThatDecodesAndStopsEarly(t *testing.T) {
	good := "event: message_start\ndata: {\"type\":\"message_start\"}\n\ndata: {\"type\":\"message_stop\"}\n\n"
	bad := "event: error\ndata: {\"error\": {\"message\": \"no\"}}\n\n"
	for _, encoding := range []string{"", "gzip", "br", "zstd"} {
		for _, test := range []struct{ name, text, then string }{{"answers", good, "gzip"}, {"says an error", bad, "plain"}} {
			t.Run(encoding+" "+test.name, func(t *testing.T) {
				body := largeBody()
				var came []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					came = append(came, map[bool]string{true: "gzip", false: "plain"}[r.Header.Get("Content-Encoding") == "gzip"])
					if encoding != "" {
						w.Header().Set("Content-Encoding", encoding)
					}
					_, _ = w.Write(packed(t, encoding, test.text, false))
					w.(http.Flusher).Flush()
					<-r.Context().Done() // The line stays open until the caller closes it.
				}))
				defer server.Close()
				client := &http.Client{Transport: customAddressGzip{addresses: &gzipAddresses{known: make(map[string]*gzipAddress), now: time.Now}}}
				for range 2 {
					req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, bytes.NewReader(body))
					req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					decoded, err := DecodeResponseBody(resp.Body, resp.Header)
					if err != nil {
						t.Fatal(err)
					}
					resp.Header.Del("Content-Encoding")
					text := make([]byte, len(test.text))
					if _, err = io.ReadFull(decoded, text); err != nil || string(text) != test.text {
						t.Fatalf("%q, %v", text, err)
					}
					_ = decoded.Close()
				}
				if want := []string{"gzip", test.then}; !reflect.DeepEqual(came, want) {
					t.Fatalf("came %v, want %v", came, want)
				}
			})
		}
	}
}

// Headers at once, then a model that thinks: who stops it says nothing about compression, unless it took very long.
func TestCustomAddressGzipStoppedWhileItThinks(t *testing.T) {
	for waited, then := range map[time.Duration]string{time.Second: "gzip", customGzipSilence: ""} {
		t.Run(waited.String(), func(t *testing.T) { stoppedWhileItThinks(t, waited, then) })
	}
}

func stoppedWhileItThinks(t *testing.T, waited time.Duration, then string) {
	body := largeBody()
	clock := time.Unix(1_800_000_000, 0)
	var came []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		came = append(came, r.Header.Get("Content-Encoding"))
		_, _ = io.WriteString(w, ": here\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	client := &http.Client{Transport: customAddressGzip{addresses: &gzipAddresses{known: make(map[string]*gzipAddress), now: func() time.Time { return clock }}}}
	for range 2 {
		ctx, stop := context.WithCancel(t.Context())
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, bytes.NewReader(body))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadFull(resp.Body, make([]byte, 8))
		clock = clock.Add(waited)
		stop()
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if want := []string{"gzip", then}; !reflect.DeepEqual(came, want) {
		t.Fatalf("came %v, want %v", came, want)
	}
}

// packed compresses text. Not ended, it is what a stream has sent so far.
func packed(t *testing.T, encoding, text string, ended bool) []byte {
	t.Helper()
	var out bytes.Buffer
	var writer interface {
		io.WriteCloser
		Flush() error
	}
	switch encoding {
	case "":
		return []byte(text)
	case "gzip":
		writer = gzip.NewWriter(&out)
	case "br":
		writer = brotli.NewWriter(&out)
	case "zstd":
		writer, _ = zstd.NewWriter(&out)
	}
	_, err := io.WriteString(writer, text)
	if err == nil && ended {
		err = writer.Close()
	} else if err == nil {
		err = writer.Flush()
	}
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestReadAnswer(t *testing.T) {
	long := strings.Repeat("words of the instructions, some new ones each time. ", 1000)
	said := `{"type":"message","content":[{"type":"text","text":"` + long + `"}]}`
	var noise strings.Builder
	for noise.Len() < 120<<10 {
		noise.WriteString(strconv.FormatUint(rand.Uint64(), 36))
	}
	for _, test := range []struct {
		name, text, encoding string
		whole                bool
		want                 gzipVerdict
	}{
		{"chat", `{"object":"chat.completion","choices": [ {"index":0}]}`, "", false, gzipAnswered},
		{"over many lines", "{\n  \"object\": \"chat.completion\",\r\n  \"choices\": [\n    {\n", "", false, gzipAnswered},
		{"gemini", "[{\n  \"candidates\": [\n    {\n      \"content\": {}", "", false, gzipAnswered},
		{"gemini counts", "{\n  \"totalTokens\": 12345\n}", "", true, gzipAnswered},
		{"an image", `{"created":1,"data":[{"url":"x"}]}`, "", true, gzipAnswered},
		{"an error with data", `{"code":400,"msg":"invalid json","data":[{"field":"body"}]}`, "", true, gzipFailed},
		{"responses", "data: {\"type\": \"response.output_item.added\"}", "", false, gzipAnswered},
		{"responses, whole", "{\"object\":\"response\",\"error\":null,\"output\": [\n{\"type\":\"reasoning\"}]}", "", true, gzipAnswered},
		{"a token count", `{"input_tokens": 12}`, "", true, gzipAnswered},
		{"an answer that speaks of errors", `{"type":"message","content":[{"type":"tool_use","input":{"type":"error","error":"event: error"}}]}`, "", true, gzipAnswered},
		{"instructions that speak of errors", `data: {"type":"response.created","instructions":"on event: error stop"}`, "", false, gzipSaysNothing},
		{"not yet", "data: {\"type\":\"response.created\"", "", false, gzipSaysNothing},
		{"an error", `{"type": "error", "error": {"type":"x"}}`, "", false, gzipFailed},
		{"an error over many lines", "{\n  \"error\": {\n    \"message\": \"" + long + "\"", "", true, gzipFailed},
		{"an event of it", ": hello\n\nevent: error\ndata: no", "", false, gzipFailed},
		{"another shape of it", `{"code":400,"msg":"invalid json","detail":"` + long + long, "", true, gzipFailed},
		{"in words", "error: " + long + long, "", true, gzipFailed},
		{"long before its first output", `data: {"type":"response.created","instructions":"` + long + long, "", true, gzipAnswered},
		{"created, and no more", `data: {"type":"response.created"}`, "", true, gzipFailed},
		{"compressed, not yet whole", said, "gzip", false, gzipSaysNothing},
		{"gzip", said, "gzip", true, gzipAnswered},
		{"br", said, "br", true, gzipAnswered},
		{"zstd", said, "zstd", true, gzipAnswered},
		// Its first block does not fit into what is looked at. That costs the saving, not the chat.
		{"zstd, larger than any answer", `{"type":"message","content":"` + noise.String(), "zstd", true, gzipFailed},
		{"gzip, cut off", `{"type":"message","content":"` + noise.String(), "gzip", true, gzipAnswered},
	} {
		seen := packed(t, test.encoding, test.text, true)
		seen = seen[:min(len(seen), customGzipPeek)]
		if got := readAnswer(seen, test.encoding, test.whole); got != test.want {
			t.Errorf("%s: %d, want %d", test.name, got, test.want)
		}
		if test.encoding == "gzip" && test.whole && readAnswer(seen, "", true) != test.want {
			t.Errorf("%s: not read without its name", test.name)
		}
	}
}
