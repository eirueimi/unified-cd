package headercmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func tokenSource(t *testing.T, clk *fakeClock, header string) (*Source, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	run := func(ctx context.Context, argv []string) ([]byte, error) {
		return []byte("tok" + string(rune('0'+n.Add(1)))), nil
	}
	return NewSource(Command{Header: header, Command: []string{"get-token"}}, Options{Run: run, Now: clk.Now}), &n
}

func TestTransport_ScopedToServer(t *testing.T) {
	var gotA, gotB http.Header
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotA = r.Header.Clone() }))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotB = r.Header.Clone() }))
	defer b.Close()
	src, _ := tokenSource(t, newClock(), "X-Jwt")
	tr := NewTransport(http.DefaultTransport, a.URL, []Static{{"X-Static", "s"}}, []*Source{src})
	c := &http.Client{Transport: tr}
	for _, u := range []string{a.URL, b.URL} {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if gotA.Get("X-Static") != "s" || gotA.Get("X-Jwt") != "tok1" {
		t.Errorf("controller headers = %v", gotA)
	}
	if gotB.Get("X-Static") != "" || gotB.Get("X-Jwt") != "" {
		t.Errorf("other host got headers: %v", gotB)
	}
}

func TestTransport_RedirectToOtherHostDropsHeader(t *testing.T) {
	var gotB http.Header
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotB = r.Header.Clone() }))
	defer b.Close()
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, b.URL, http.StatusFound)
	}))
	defer a.Close()
	src, _ := tokenSource(t, newClock(), "X-Jwt")
	c := &http.Client{Transport: NewTransport(http.DefaultTransport, a.URL, []Static{{"X-Static", "s"}}, []*Source{src})}
	resp, err := c.Get(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotB == nil {
		t.Fatal("redirect target not reached")
	}
	if gotB.Get("X-Jwt") != "" || gotB.Get("X-Static") != "" {
		t.Errorf("redirected request leaked headers: %v", gotB)
	}
}

func TestTransport_401ReplayOnce(t *testing.T) {
	clk := newClock()
	src, runs := tokenSource(t, clk, "X-Jwt")
	var seen []string
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("X-Jwt"))
		if r.Header.Get("X-Jwt") == "tok1" {
			clk.Add(61 * time.Second)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer a.Close()
	c := &http.Client{Transport: NewTransport(http.DefaultTransport, a.URL, nil, []*Source{src})}
	resp, err := c.Get(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if len(seen) != 2 || seen[0] != "tok1" || seen[1] != "tok2" || runs.Load() != 2 {
		t.Errorf("seen=%v runs=%d", seen, runs.Load())
	}
}

func TestTransport_401WithFreshValuePassesThrough(t *testing.T) {
	clk := newClock()
	src, runs := tokenSource(t, clk, "X-Jwt")
	var reqs atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		clk.Add(5 * time.Second)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer a.Close()
	c := &http.Client{Transport: NewTransport(http.DefaultTransport, a.URL, nil, []*Source{src})}
	resp, err := c.Get(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 || reqs.Load() != 1 || runs.Load() != 1 {
		t.Errorf("status=%d reqs=%d runs=%d", resp.StatusCode, reqs.Load(), runs.Load())
	}
}

func TestTransport_401NonReplayableBody(t *testing.T) {
	clk := newClock()
	src, runs := tokenSource(t, clk, "X-Jwt")
	var reqs atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		clk.Add(61 * time.Second)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer a.Close()
	tr := NewTransport(http.DefaultTransport, a.URL, nil, []*Source{src})
	req, _ := http.NewRequest("POST", a.URL, io.NopCloser(strings.NewReader("body")))
	if req.GetBody != nil {
		t.Fatal("test needs a body without GetBody")
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 || reqs.Load() != 1 || runs.Load() != 1 {
		t.Errorf("status=%d reqs=%d runs=%d", resp.StatusCode, reqs.Load(), runs.Load())
	}
}

func TestTransport_401ReplaysBodyWithGetBody(t *testing.T) {
	clk := newClock()
	src, _ := tokenSource(t, clk, "X-Jwt")
	var bodies []string
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if r.Header.Get("X-Jwt") == "tok1" {
			clk.Add(61 * time.Second)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer a.Close()
	c := &http.Client{Transport: NewTransport(http.DefaultTransport, a.URL, nil, []*Source{src})}
	resp, err := c.Post(a.URL, "text/plain", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(bodies) != 2 || bodies[1] != "payload" {
		t.Errorf("bodies = %v", bodies)
	}
}

func TestTransport_NoServerNoCommandHeaders(t *testing.T) {
	var reqs atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reqs.Add(1) }))
	defer a.Close()
	src, runs := tokenSource(t, newClock(), "X-Jwt")
	c := &http.Client{Transport: NewTransport(http.DefaultTransport, "", nil, []*Source{src})}
	_, err := c.Get(a.URL)
	if err == nil || !strings.Contains(err.Error(), "X-Jwt") {
		t.Fatalf("err = %v, want one naming X-Jwt", err)
	}
	if reqs.Load() != 0 || runs.Load() != 0 {
		t.Errorf("reqs=%d runs=%d, want none", reqs.Load(), runs.Load())
	}
}

func TestTransport_NoServerStaticHeadersEveryHost(t *testing.T) {
	var got string
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("X-Static") }))
	defer a.Close()
	c := &http.Client{Transport: NewTransport(http.DefaultTransport, "", []Static{{"X-Static", "s"}}, nil)}
	resp, err := c.Get(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got != "s" {
		t.Errorf("X-Static = %q", got)
	}
}

func TestTransport_CommandFailureError(t *testing.T) {
	run := func(ctx context.Context, argv []string) ([]byte, error) {
		return []byte("SECRET-STDOUT"), io.ErrUnexpectedEOF
	}
	src := NewSource(Command{Header: "X-Jwt", Command: []string{"get-token", "arg"}}, Options{Run: run})
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer a.Close()
	c := &http.Client{Transport: NewTransport(http.DefaultTransport, a.URL, nil, []*Source{src})}
	_, err := c.Get(a.URL)
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "X-Jwt") || !strings.Contains(msg, "get-token") || strings.Contains(msg, "SECRET-STDOUT") {
		t.Errorf("error = %q", msg)
	}
}

func TestScopeHost(t *testing.T) {
	cases := map[string]string{
		"":                        "",
		"https://cd.example":      "cd.example:443",
		"http://cd.example":       "cd.example:80",
		"https://cd.example:8443": "cd.example:8443",
		"https://[::1]":           "[::1]:443",
	}
	for in, want := range cases {
		if got := ScopeHost(in); got != want {
			t.Errorf("ScopeHost(%q) = %q, want %q", in, got, want)
		}
	}
	u, _ := url.Parse("https://cd.example/api")
	if !SameHost(u, "cd.example:443") {
		t.Error("SameHost default port")
	}
}

type closeSpy struct {
	io.Reader
	closed atomic.Bool
}

func (c *closeSpy) Close() error { c.closed.Store(true); return nil }

func TestTransport_ErrorPathsCloseBody(t *testing.T) {
	failing := NewSource(Command{Header: "X-Jwt", Command: []string{"get-token"}}, Options{
		Run: func(ctx context.Context, argv []string) ([]byte, error) { return nil, io.ErrUnexpectedEOF },
	})
	okSrc, _ := tokenSource(t, newClock(), "X-Jwt")
	tests := []struct {
		name      string
		serverURL string
		src       *Source
	}{
		{"no server URL", "", okSrc},
		{"source error", "http://example.test", failing},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := &closeSpy{Reader: strings.NewReader("payload")}
			req, err := http.NewRequest(http.MethodPost, "http://example.test/x", body)
			if err != nil {
				t.Fatal(err)
			}
			tr := NewTransport(http.DefaultTransport, tc.serverURL, nil, []*Source{tc.src})
			if _, err := tr.RoundTrip(req); err == nil {
				t.Fatal("want error")
			}
			if !body.closed.Load() {
				t.Error("request body was not closed")
			}
		})
	}
}
