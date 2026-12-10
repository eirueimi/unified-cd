// Package headercmd runs operator-configured commands whose output is sent as
// an HTTP header (for example a Google IAP ID token), with caching and
// single-flight refresh.
package headercmd

import (
	"fmt"
	"net/textproto"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

// Command is one headerCommands entry. The command's stdout, prefixed with
// Prefix, becomes the value of Header.
type Command struct {
	Header  string        `yaml:"header"`
	Command []string      `yaml:"command"`
	Prefix  string        `yaml:"prefix"`
	TTL     time.Duration `yaml:"ttl"`
	Timeout time.Duration `yaml:"timeout"`
}

// Defaults applied by NewSource when TTL or Timeout is zero.
const (
	DefaultTTL     = 5 * time.Minute
	DefaultTimeout = 30 * time.Second
)

var reserved = map[string]bool{
	"Authorization":     true,
	"Host":              true,
	"Content-Length":    true,
	"Transfer-Encoding": true,
	"Connection":        true,
}

// ValidateStaticName rejects header names that must never be set from
// configuration because they carry unified-cd's own credentials or control
// message framing.
func ValidateStaticName(name string) error {
	if reserved[textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(name))] {
		return fmt.Errorf("header %q is reserved and cannot be configured", name)
	}
	return nil
}

// ParseStatic turns "Name: Value" strings into Static headers. The value keeps
// everything after the FIRST colon (so tokens containing ':' survive), with one
// optional leading space trimmed. Blank entries are skipped; a line with no
// colon, or an empty name, is an error. It does not check reserved names; use
// ValidateStaticName for that.
func ParseStatic(raw []string) ([]Static, error) {
	var out []Static
	for _, h := range raw {
		if strings.TrimSpace(h) == "" {
			continue
		}
		i := strings.IndexByte(h, ':')
		if i < 0 {
			return nil, fmt.Errorf("invalid header %q: want \"Key: Value\"", h)
		}
		name := strings.TrimSpace(h[:i])
		if name == "" {
			return nil, fmt.Errorf("invalid header %q: empty key", h)
		}
		out = append(out, Static{Name: name, Value: strings.TrimPrefix(h[i+1:], " ")})
	}
	return out, nil
}

// Validate checks a headerCommands list.
func Validate(cmds []Command) error {
	seen := map[string]bool{}
	for i, c := range cmds {
		if c.Header == "" {
			return fmt.Errorf("headerCommands[%d]: header is required", i)
		}
		if !httpguts.ValidHeaderFieldName(c.Header) {
			return fmt.Errorf("headerCommands[%d]: %q is not a valid HTTP header name", i, c.Header)
		}
		if err := ValidateStaticName(c.Header); err != nil {
			return fmt.Errorf("headerCommands[%d]: %w", i, err)
		}
		canon := textproto.CanonicalMIMEHeaderKey(c.Header)
		if seen[canon] {
			return fmt.Errorf("headerCommands[%d]: duplicate header %q", i, c.Header)
		}
		seen[canon] = true
		if len(c.Command) == 0 || c.Command[0] == "" {
			return fmt.Errorf("headerCommands[%d] (%s): command is required", i, c.Header)
		}
		if strings.ContainsAny(c.Prefix, "\r\n\x00") {
			return fmt.Errorf("headerCommands[%d] (%s): prefix must not contain a line break or NUL byte", i, c.Header)
		}
		if c.TTL < 0 {
			return fmt.Errorf("headerCommands[%d] (%s): ttl must not be negative", i, c.Header)
		}
		if c.Timeout < 0 {
			return fmt.Errorf("headerCommands[%d] (%s): timeout must not be negative", i, c.Header)
		}
	}
	return nil
}
