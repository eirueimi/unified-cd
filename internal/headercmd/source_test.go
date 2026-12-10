package headercmd

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }

func makeJWT(exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix()))) + "." + enc([]byte("sig"))
}

// counting returns a RunFunc that yields out() and counts calls.
func counting(out func() string) (RunFunc, *atomic.Int32) {
	var n atomic.Int32
	return func(ctx context.Context, argv []string) ([]byte, error) {
		n.Add(1)
		return []byte(out()), nil
	}, &n
}

func mustValue(t *testing.T, s *Source) string {
	t.Helper()
	v, err := s.Value(context.Background())
	if err != nil {
		t.Fatalf("Value: %v", err)
	}
	return v
}

func TestSource_JWTExpiry(t *testing.T) {
	cases := []struct {
		name      string
		expIn     time.Duration
		keptAt    time.Duration // still cached at this offset
		rerunAt   time.Duration // re-runs at this offset
		keptFresh bool
	}{
		{"1h", time.Hour, 54 * time.Minute, 56 * time.Minute, false},
		{"2m uses exp-10s", 2 * time.Minute, 100 * time.Second, 115 * time.Second, false},
		{"5s floored to 30s", 5 * time.Second, 29 * time.Second, 31 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := newClock()
			tok := makeJWT(clk.Now().Add(tc.expIn))
			run, n := counting(func() string { return tok + "\n" })
			s := NewSource(Command{Header: "X-T", Command: []string{"c"}}, Options{Run: run, Now: clk.Now})
			mustValue(t, s)
			clk.Add(tc.keptAt)
			mustValue(t, s)
			if n.Load() != 1 {
				t.Fatalf("re-ran at +%v: calls=%d", tc.keptAt, n.Load())
			}
			clk.Add(tc.rerunAt - tc.keptAt)
			mustValue(t, s)
			if n.Load() != 2 {
				t.Fatalf("did not re-run at +%v: calls=%d", tc.rerunAt, n.Load())
			}
		})
	}
}

func TestSource_TTL(t *testing.T) {
	clk := newClock()
	run, n := counting(func() string { return "opaque-token" })
	s := NewSource(Command{Header: "X-T", Command: []string{"c"}, TTL: 10 * time.Minute}, Options{Run: run, Now: clk.Now})
	mustValue(t, s)
	clk.Add(10*time.Minute - time.Second)
	mustValue(t, s)
	if n.Load() != 1 {
		t.Fatalf("re-ran before ttl: %d", n.Load())
	}
	clk.Add(2 * time.Second)
	mustValue(t, s)
	if n.Load() != 2 {
		t.Fatalf("did not re-run after ttl: %d", n.Load())
	}
}

func TestSource_Defaults(t *testing.T) {
	clk := newClock()
	run, n := counting(func() string { return "x" })
	s := NewSource(Command{Header: "X-T", Command: []string{"c"}}, Options{Run: run, Now: clk.Now})
	mustValue(t, s)
	clk.Add(4*time.Minute + 59*time.Second)
	mustValue(t, s)
	clk.Add(2 * time.Second)
	mustValue(t, s)
	if n.Load() != 2 {
		t.Fatalf("default ttl should be 5m, calls=%d", n.Load())
	}
}

func TestSource_SingleFlight(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	run := func(ctx context.Context, argv []string) ([]byte, error) {
		calls.Add(1)
		<-release
		return []byte("tok"), nil
	}
	s := NewSource(Command{Header: "X-T", Command: []string{"c"}}, Options{Run: run})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := s.Value(context.Background()); err != nil || v != "tok" {
				t.Errorf("Value = %q, %v", v, err)
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("Run called %d times, want 1", calls.Load())
	}
}

func TestSource_OutputValidation(t *testing.T) {
	val := func(out string) (string, error) {
		run := func(context.Context, []string) ([]byte, error) { return []byte(out), nil }
		s := NewSource(Command{Header: "X-Tok", Command: []string{"c"}, Prefix: "Bearer "}, Options{Run: run})
		return s.Value(context.Background())
	}
	if v, err := val("tok\n"); err != nil || v != "Bearer tok" {
		t.Fatalf("got %q, %v", v, err)
	}
	for _, bad := range []string{"", "  \n", "a\nb", "a\x00", "a\rb"} {
		v, err := val(bad)
		if err == nil {
			t.Fatalf("%q: expected error, got %q", bad, v)
		}
		msg := err.Error()
		if strings.Contains(msg, "a\nb") || (bad != "" && strings.TrimSpace(bad) != "" && strings.Contains(msg, strings.TrimSpace(bad))) {
			t.Errorf("%q: error leaks output: %q", bad, msg)
		}
		if !strings.Contains(msg, "X-Tok") {
			t.Errorf("%q: error lacks header name: %q", bad, msg)
		}
	}
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("HEADERCMD_HELPER") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestSource_Timeout(t *testing.T) {
	t.Setenv("HEADERCMD_HELPER", "1")
	s := NewSource(Command{
		Header:  "X-T",
		Command: []string{os.Args[0], "-test.run=TestHelperProcess"},
		Timeout: 200 * time.Millisecond,
	}, Options{})
	start := time.Now()
	_, err := s.Value(context.Background())
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
	_ = exec.ErrNotFound
}

func TestSource_InvalidateIfOlder(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		want bool
	}{{30 * time.Second, false}, {61 * time.Second, true}} {
		clk := newClock()
		run, n := counting(func() string { return "tok" })
		s := NewSource(Command{Header: "X-T", Command: []string{"c"}, TTL: time.Hour}, Options{Run: run, Now: clk.Now})
		mustValue(t, s)
		clk.Add(tc.age)
		if got := s.InvalidateIfOlder(60 * time.Second); got != tc.want {
			t.Fatalf("age %v: got %v want %v", tc.age, got, tc.want)
		}
		mustValue(t, s)
		wantCalls := int32(1)
		if tc.want {
			wantCalls = 2
		}
		if n.Load() != wantCalls {
			t.Fatalf("age %v: calls=%d want %d", tc.age, n.Load(), wantCalls)
		}
	}
}

func TestSource_Header(t *testing.T) {
	s := NewSource(Command{Header: "proxy-authorization", Command: []string{"c"}}, Options{})
	if s.Header() != "Proxy-Authorization" {
		t.Fatalf("got %q", s.Header())
	}
}

func TestJWTExpiry(t *testing.T) {
	exp := time.Unix(1_900_000_000, 0)
	if got, ok := jwtExpiry(makeJWT(exp)); !ok || !got.Equal(exp) {
		t.Fatalf("got %v %v", got, ok)
	}
	// padded segments are tolerated
	p := base64.URLEncoding.EncodeToString([]byte(`{"exp":1900000000}`))
	if got, ok := jwtExpiry("e30." + p + ".sig"); !ok || !got.Equal(exp) {
		t.Fatalf("padded: got %v %v", got, ok)
	}
	for _, bad := range []string{"", "abc", "a.b.c", "a.!!.c", "e30.e30.sig"} {
		if _, ok := jwtExpiry(bad); ok {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestSource_TTLFloor(t *testing.T) {
	clk := newClock()
	run, n := counting(func() string { return "opaque-token" })
	s := NewSource(Command{Header: "X-T", Command: []string{"c"}, TTL: time.Second}, Options{Run: run, Now: clk.Now})
	mustValue(t, s)
	clk.Add(29 * time.Second)
	mustValue(t, s)
	if n.Load() != 1 {
		t.Fatalf("re-ran before the 30s floor: %d", n.Load())
	}
	clk.Add(2 * time.Second)
	mustValue(t, s)
	if n.Load() != 2 {
		t.Fatalf("did not re-run after the floor: %d", n.Load())
	}
}
