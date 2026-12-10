package headercmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/textproto"
	"os/exec"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// jwtSkew is how long before a JWT's exp the cached value is dropped.
	jwtSkew = 5 * time.Minute
	// jwtShortSkew is used when exp-jwtSkew has already passed.
	jwtShortSkew = 10 * time.Second
	// minKeep is the minimum time an entry stays cached.
	minKeep = 30 * time.Second
	// maxStderrLog bounds the stderr bytes logged on failure.
	maxStderrLog = 2048
	// waitDelay bounds how long a child holding stdout can delay Run after
	// the timeout kills the process.
	waitDelay = 500 * time.Millisecond
)

// RunFunc runs argv (no shell) and returns its stdout.
type RunFunc func(ctx context.Context, argv []string) (stdout []byte, err error)

// Options customises a Source. The zero value runs commands with os/exec, uses
// time.Now, a closed stdin, discarded stderr and no logger.
type Options struct {
	Run    RunFunc
	Now    func() time.Time
	Stdin  io.Reader
	Stderr io.Writer
	Logger *slog.Logger
}

// Source produces the value of one header from a command, caching it.
type Source struct {
	cmd     Command
	canon   string
	opt     Options
	now     func() time.Time
	run     RunFunc
	timeout time.Duration
	ttl     time.Duration

	mu      sync.Mutex
	val     string
	fetched time.Time
	expires time.Time
	valid   bool

	group singleflight.Group
}

// NewSource builds a Source, applying the TTL and Timeout defaults.
func NewSource(c Command, opt Options) *Source {
	s := &Source{
		cmd:     c,
		canon:   textproto.CanonicalMIMEHeaderKey(c.Header),
		opt:     opt,
		now:     opt.Now,
		run:     opt.Run,
		ttl:     c.TTL,
		timeout: c.Timeout,
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.ttl == 0 {
		s.ttl = DefaultTTL
	}
	if s.timeout == 0 {
		s.timeout = DefaultTimeout
	}
	if s.run == nil {
		s.run = s.execRun
	}
	return s
}

// Header returns the canonical header name.
func (s *Source) Header() string { return s.canon }

// Value returns the cached header value, or runs the command to produce one.
// Concurrent callers share a single run.
func (s *Source) Value(ctx context.Context) (string, error) {
	if v, ok := s.cached(); ok {
		return v, nil
	}
	// The shared run must not die with one caller's context; it is bounded by
	// the command timeout instead.
	ch := s.group.DoChan("run", func() (any, error) {
		if v, ok := s.cached(); ok {
			return v, nil
		}
		return s.fetch(context.WithoutCancel(ctx))
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return "", r.Err
		}
		return r.Val.(string), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// InvalidateIfOlder drops the cached value and returns true only if it was
// fetched more than age ago.
func (s *Source) InvalidateIfOlder(age time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.valid || s.now().Sub(s.fetched) <= age {
		return false
	}
	s.valid = false
	s.val = ""
	return true
}

func (s *Source) cached() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.valid && s.now().Before(s.expires) {
		return s.val, true
	}
	return "", false
}

func (s *Source) fetch(ctx context.Context) (string, error) {
	// The command name is the first word only; arguments may hold secrets.
	name := s.cmd.Command[0]
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	out, err := s.run(ctx, s.cmd.Command)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("header %s: command %q timed out after %s", s.canon, name, s.timeout)
		}
		return "", fmt.Errorf("header %s: command %q failed: %w", s.canon, name, err)
	}
	tok := strings.TrimSpace(string(out))
	switch {
	case tok == "":
		return "", fmt.Errorf("header %s: command %q produced empty output", s.canon, name)
	case strings.ContainsAny(tok, "\r\n\x00"):
		return "", fmt.Errorf("header %s: command %q output contains a line break or NUL byte", s.canon, name)
	}
	now := s.now()
	exp := now.Add(s.ttl)
	if jexp, ok := jwtExpiry(tok); ok {
		exp = jexp.Add(-jwtSkew)
		if !exp.After(now) {
			exp = jexp.Add(-jwtShortSkew)
		}
		if floor := now.Add(minKeep); exp.Before(floor) {
			exp = floor
		}
	}
	v := s.cmd.Prefix + tok
	s.mu.Lock()
	s.val, s.fetched, s.expires, s.valid = v, now, exp, true
	s.mu.Unlock()
	return v, nil
}

// execRun is the default RunFunc.
func (s *Source) execRun(ctx context.Context, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = waitDelay
	cmd.Stdin = s.opt.Stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	if s.opt.Stderr != nil {
		cmd.Stderr = io.MultiWriter(&stderr, s.opt.Stderr)
	} else {
		cmd.Stderr = &stderr
	}
	err := cmd.Run()
	if err != nil && s.opt.Logger != nil && stderr.Len() > 0 {
		msg := stderr.Bytes()
		if len(msg) > maxStderrLog {
			msg = msg[:maxStderrLog]
		}
		s.opt.Logger.Warn("header command failed", "header", s.canon, "command", argv[0], "stderr", string(msg))
	}
	if err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}
